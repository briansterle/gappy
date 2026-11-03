// containerd-seed converts a gappy store into a containerd cache without
// importing it through containerd. It links each blob into the cache's content
// store and registers the blobs and images directly in containerd's meta.db,
// so nothing is rewritten or unpacked.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/metadata/boltutil"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	bolt "go.etcd.io/bbolt"
)

const (
	namespace = "k8s.io"

	refAnnotation   = "org.opencontainers.image.ref.name"
	helmConfigType  = "application/vnd.cncf.helm.config.v1+json"
	pinnedLabel     = "io.cri-containerd.pinned"
	pinnedValue     = "pinned"
	contentDirName  = "io.containerd.content.v1.content"
	metadataDirName = "io.containerd.metadata.v1.bolt"
	metaDBName      = "meta.db"
)

// supportedDBVersions lists the meta.db versions this tool can write to. Version
// 3 is containerd 1.x and version 4 is 2.x. Both store blobs and images the same
// way, and seeding leaves the version as it found it.
var supportedDBVersions = map[int64]bool{3: true, 4: true}

// dbLockTimeout bounds the wait for meta.db, which containerd holds while running.
var dbLockTimeout = 2 * time.Second

const usage = `usage: containerd-seed [-n] [-copy] [-r MB/s] <store> <containerd-dir>

Converts a gappy store into a containerd cache without importing it.

Stop the k3d node first, because containerd must not have meta.db open:

  docker stop k3d-k3s-default-server-0
  sudo containerd-seed ./store ~/.containerd-cache
  docker start k3d-k3s-default-server-0

<containerd-dir> is the host directory mounted at
/var/lib/rancher/k3s/agent/containerd. It needs an existing meta.db, so start
the cluster once before seeding.

Blobs are hardlinked when the store and cache share a filesystem, and copied at
the -r rate otherwise. Short refs become full names (nginx:alpine becomes
docker.io/library/nginx:alpine), and Helm charts are skipped.

`

type options struct {
	dryRun bool
	copy   bool
	rateMB int
}

type report struct {
	added, updated, unchanged int
	charts                    int
	linked, copied, present   int
	copiedBytes, totalBytes   int64
	problems                  []string
}

func main() {
	var opts options
	flag.BoolVar(&opts.dryRun, "n", false, "print what would change and write nothing")
	flag.BoolVar(&opts.copy, "copy", false, "copy blobs instead of hardlinking them")
	flag.IntVar(&opts.rateMB, "r", 5, "copy rate limit in MB/s (hardlinks are not limited)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}

	rep, err := seed(flag.Arg(0), flag.Arg(1), opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	printReport(rep, opts)
	if len(rep.problems) > 0 {
		os.Exit(1)
	}
}

func printReport(r report, opts options) {
	if opts.dryRun {
		fmt.Printf("dry run: %d image(s), %d blob(s), %s\n", r.added, r.linked, humanBytes(r.totalBytes))
	} else {
		fmt.Printf("images  +%d added  ~%d updated  =%d unchanged\n", r.added, r.updated, r.unchanged)
		fmt.Printf("blobs   %d linked  %d copied (%s)  %d already present\n",
			r.linked, r.copied, humanBytes(r.copiedBytes), r.present)
	}
	if r.charts > 0 {
		fmt.Printf("charts  %d skipped\n", r.charts)
	}
	for _, p := range r.problems {
		fmt.Fprintln(os.Stderr, "skipped:", p)
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// --- reading the gappy store ------------------------------------------------

// storeProvider reads blobs straight from the gappy store. Opening the store
// with local.NewStore could write to it, and the store stays read-only here.
type storeProvider struct{ root string }

func (p storeProvider) path(d digest.Digest) string {
	return filepath.Join(p.root, "blobs", d.Algorithm().String(), d.Encoded())
}

func (p storeProvider) ReaderAt(_ context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	return local.OpenReader(p.path(desc.Digest))
}

// children lists a descriptor's blobs. Foreign layers are skipped because they
// are never stored locally.
func children(ctx context.Context, p content.Provider, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	all, err := images.Children(ctx, p, desc)
	if err != nil {
		return nil, err
	}
	kept := all[:0]
	for _, c := range all {
		if !images.IsNonDistributable(c.MediaType) {
			kept = append(kept, c)
		}
	}
	return kept, nil
}

type seedImage struct {
	name   string
	target ocispec.Descriptor
}

type storePlan struct {
	images []seedImage
	blobs  map[digest.Digest]ocispec.Descriptor
}

// planStore reads index.json and walks each image. An image with a missing or
// wrong-sized blob is reported and left out, so the rest can still be seeded.
func planStore(ctx context.Context, p storeProvider, rep *report) (storePlan, error) {
	data, err := os.ReadFile(filepath.Join(p.root, "index.json"))
	if err != nil {
		return storePlan{}, fmt.Errorf("%s is not a gappy store: %w", p.root, err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return storePlan{}, fmt.Errorf("parsing index.json: %w", err)
	}

	plan := storePlan{blobs: map[digest.Digest]ocispec.Descriptor{}}
	names := map[string]digest.Digest{}

	for _, entry := range index.Manifests {
		ref := entry.Annotations[refAnnotation]
		if ref == "" {
			rep.problems = append(rep.problems, fmt.Sprintf("%s has no ref name", entry.Digest))
			continue
		}
		named, err := reference.ParseDockerRef(ref)
		if err != nil {
			rep.problems = append(rep.problems, fmt.Sprintf("%s: %v", ref, err))
			continue
		}
		name := named.String()

		chart, err := isChart(ctx, p, entry)
		if err != nil {
			rep.problems = append(rep.problems, fmt.Sprintf("%s: %v", ref, err))
			continue
		}
		if chart {
			rep.charts++
			continue
		}

		blobs, err := collectBlobs(ctx, p, entry)
		if err != nil {
			rep.problems = append(rep.problems, fmt.Sprintf("%s: %v", ref, err))
			continue
		}

		if prev, ok := names[name]; ok && prev != entry.Digest {
			rep.problems = append(rep.problems, fmt.Sprintf("%s: refs resolve to %s with different digests", ref, name))
			continue
		}
		if _, ok := names[name]; ok {
			continue
		}
		names[name] = entry.Digest

		for d, desc := range blobs {
			plan.blobs[d] = desc
		}
		target := ocispec.Descriptor{MediaType: entry.MediaType, Digest: entry.Digest, Size: entry.Size}
		plan.images = append(plan.images, seedImage{name: name, target: target})
	}
	return plan, nil
}

func isChart(ctx context.Context, p content.Provider, desc ocispec.Descriptor) (bool, error) {
	if !images.IsManifestType(desc.MediaType) {
		return false, nil
	}
	data, err := content.ReadBlob(ctx, p, desc)
	if err != nil {
		return false, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return false, err
	}
	return m.Config.MediaType == helmConfigType, nil
}

// collectBlobs returns every blob an image reaches, checking each one's size.
// Blob contents are not hashed, so run gappy verify to check those.
func collectBlobs(ctx context.Context, p storeProvider, root ocispec.Descriptor) (map[digest.Digest]ocispec.Descriptor, error) {
	blobs := map[digest.Digest]ocispec.Descriptor{}
	walk := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if _, ok := blobs[desc.Digest]; ok {
			return nil, images.ErrSkipDesc
		}
		fi, err := os.Stat(p.path(desc.Digest))
		if err != nil {
			return nil, fmt.Errorf("blob %s: %w", desc.Digest, err)
		}
		if fi.Size() != desc.Size {
			return nil, fmt.Errorf("blob %s is %d bytes, expected %d", desc.Digest, fi.Size(), desc.Size)
		}
		blobs[desc.Digest] = desc
		return children(ctx, p, desc)
	})
	if err := images.Walk(ctx, walk, root); err != nil {
		return nil, err
	}
	return blobs, nil
}

// --- placing blobs ----------------------------------------------------------

func blobDest(contentDir string, d digest.Digest) string {
	return filepath.Join(contentDir, "blobs", d.Algorithm().String(), d.Encoded())
}

// placeBlobs hardlinks each blob into the cache, and falls back to a throttled
// copy when the link fails, such as across filesystems.
func placeBlobs(p storeProvider, contentDir string, blobs map[digest.Digest]ocispec.Descriptor, opts options, rep *report) error {
	digests := make([]digest.Digest, 0, len(blobs))
	for d := range blobs {
		digests = append(digests, d)
	}
	sort.Slice(digests, func(i, j int) bool { return digests[i] < digests[j] })

	warned := false
	for _, d := range digests {
		desc := blobs[d]
		dst := blobDest(contentDir, d)

		fi, err := os.Stat(dst)
		if err == nil {
			if fi.Size() != desc.Size {
				return fmt.Errorf("%s is %d bytes, expected %d", dst, fi.Size(), desc.Size)
			}
			rep.present++
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}

		if !opts.copy {
			linkErr := os.Link(p.path(d), dst)
			if linkErr == nil {
				rep.linked++
				continue
			}
			if !warned {
				fmt.Fprintf(os.Stderr, "cannot hardlink, copying at %d MB/s: %v\n", opts.rateMB, linkErr)
				warned = true
			}
		}

		if err := copyBlob(p.path(d), dst, contentDir, d, opts.rateMB); err != nil {
			return err
		}
		rep.copied++
		rep.copiedBytes += desc.Size
	}
	return nil
}

// copyBlob copies at most rateMB megabytes per second and checks the digest
// before the blob appears in the cache. Blobs end up read-only, as containerd
// leaves them.
func copyBlob(src, dst, contentDir string, d digest.Digest, rateMB int) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(contentDir, ".seed-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	// Sending a tenth of the rate every 100ms keeps the writes smooth.
	chunk := max(rateMB*1024*1024/10, 1)
	buf := make([]byte, chunk)
	hash := sha256.New()
	for {
		start := time.Now()
		n, readErr := io.ReadFull(in, buf)
		if n > 0 {
			hash.Write(buf[:n])
			if _, err := tmp.Write(buf[:n]); err != nil {
				return err
			}
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return readErr
		}
		time.Sleep(100*time.Millisecond - time.Since(start))
	}

	if got := hex.EncodeToString(hash.Sum(nil)); got != d.Encoded() {
		return fmt.Errorf("%s does not match its digest: got sha256:%s", src, got)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// --- registering in meta.db -------------------------------------------------

// openDB opens meta.db and refuses a database this tool doesn't understand. It
// never creates one, because a new file wouldn't match the cluster's state.
func openDB(path string) (*bolt.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no containerd database at %s, so start the cluster once and stop it: %w", path, err)
	}
	bdb, err := bolt.Open(path, 0o644, &bolt.Options{Timeout: dbLockTimeout})
	if errors.Is(err, bolt.ErrTimeout) {
		return nil, fmt.Errorf("%s is locked, so stop the k3d node first", path)
	}
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	err = bdb.View(func(tx *bolt.Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		if v1 == nil {
			return fmt.Errorf("%s has no v1 schema", path)
		}
		version, _ := binary.Varint(v1.Get([]byte("version")))
		if !supportedDBVersions[version] {
			return fmt.Errorf("%s has database version %d, and this tool supports 3 and 4", path, version)
		}
		return nil
	})
	if err != nil {
		bdb.Close()
		return nil, err
	}
	return bdb, nil
}

// register records every blob and image in one transaction, so a failure leaves
// meta.db as it was.
func register(ctx context.Context, bdb *bolt.DB, contentDir string, plan storePlan, rep *report) error {
	backend, err := local.NewStore(contentDir)
	if err != nil {
		return err
	}
	db := metadata.NewDB(bdb, backend, nil)
	cs := db.ContentStore()
	is := metadata.NewImageStore(db)

	ctx = namespaces.WithNamespace(ctx, namespace)

	return db.Update(func(tx *bolt.Tx) error {
		ctx := boltutil.WithTransaction(ctx, tx)

		// The record must exist before SetChildrenLabels updates it. The labels
		// are what keep a blob's children alive through garbage collection.
		record := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			if err := ensureBlobRecord(ctx, cs, desc); err != nil {
				return nil, fmt.Errorf("registering blob %s: %w", desc.Digest, err)
			}
			return children(ctx, backend, desc)
		})
		labeled := images.SetChildrenLabels(cs, record)

		seen := map[digest.Digest]bool{}
		walk := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			if seen[desc.Digest] {
				return nil, images.ErrSkipDesc
			}
			seen[desc.Digest] = true
			return labeled(ctx, desc)
		})

		for _, img := range plan.images {
			if err := images.Walk(ctx, walk, img.target); err != nil {
				return fmt.Errorf("%s: %w", img.name, err)
			}
			if err := putImage(ctx, is, img, rep); err != nil {
				return fmt.Errorf("%s: %w", img.name, err)
			}
		}
		return nil
	})
}

// ensureBlobRecord commits a record for a blob already on disk. The writer sees
// the existing blob and records it without rewriting the data.
func ensureBlobRecord(ctx context.Context, cs content.Store, desc ocispec.Descriptor) error {
	w, err := cs.Writer(ctx, content.WithRef("containerd-seed-"+desc.Digest.String()), content.WithDescriptor(desc))
	if errdefs.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer w.Close()

	if err := w.Commit(ctx, desc.Size, desc.Digest); err != nil && !errdefs.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// putImage creates an image pinned against kubelet garbage collection. A tag
// that moved gets the new target and keeps its other labels.
func putImage(ctx context.Context, is images.Store, img seedImage, rep *report) error {
	_, err := is.Create(ctx, images.Image{
		Name:   img.name,
		Target: img.target,
		Labels: map[string]string{pinnedLabel: pinnedValue},
	})
	if err == nil {
		rep.added++
		return nil
	}
	if !errdefs.IsAlreadyExists(err) {
		return err
	}

	existing, err := is.Get(ctx, img.name)
	if err != nil {
		return err
	}
	if existing.Target.Digest == img.target.Digest {
		rep.unchanged++
		return nil
	}
	existing.Target = img.target
	if _, err := is.Update(ctx, existing, "target"); err != nil {
		return err
	}
	rep.updated++
	return nil
}

// --- seed -------------------------------------------------------------------

func seed(storeDir, cacheDir string, opts options) (report, error) {
	var rep report
	if opts.rateMB < 1 {
		return rep, fmt.Errorf("rate must be at least 1 MB/s: %d", opts.rateMB)
	}

	ctx := context.Background()
	provider := storeProvider{root: storeDir}

	plan, err := planStore(ctx, provider, &rep)
	if err != nil {
		return rep, err
	}
	for _, desc := range plan.blobs {
		rep.totalBytes += desc.Size
	}

	if opts.dryRun {
		rep.added = len(plan.images)
		rep.linked = len(plan.blobs)
		return rep, nil
	}

	contentDir := filepath.Join(cacheDir, contentDirName)
	dbPath := filepath.Join(cacheDir, metadataDirName, metaDBName)

	// Holding the database lock throughout keeps a running node from racing us.
	// The lock also fails early, before any blob lands in the cache.
	bdb, err := openDB(dbPath)
	if err != nil {
		return rep, err
	}
	defer bdb.Close()

	backup := fmt.Sprintf("%s.bak-%s", dbPath, time.Now().Format("20060102-150405"))
	if err := bdb.View(func(tx *bolt.Tx) error { return tx.CopyFile(backup, 0o600) }); err != nil {
		return rep, fmt.Errorf("backing up meta.db: %w", err)
	}
	fmt.Println("backed up meta.db to", backup)

	if err := os.MkdirAll(contentDir, 0o755); err != nil {
		return rep, err
	}
	if err := placeBlobs(provider, contentDir, plan.blobs, opts, &rep); err != nil {
		return rep, err
	}
	if err := register(ctx, bdb, contentDir, plan, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}
