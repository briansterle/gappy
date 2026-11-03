package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	bolt "go.etcd.io/bbolt"
)

// --- fixtures ---------------------------------------------------------------

type testStore struct {
	t     *testing.T
	dir   string
	index []ocispec.Descriptor
}

func newTestStore(t *testing.T) *testStore {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return &testStore{t: t, dir: dir}
}

func (s *testStore) blob(mediaType string, data []byte) ocispec.Descriptor {
	s.t.Helper()
	d := digest.FromBytes(data)
	if err := os.WriteFile(filepath.Join(s.dir, "blobs", "sha256", d.Encoded()), data, 0o644); err != nil {
		s.t.Fatal(err)
	}
	return ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
}

func (s *testStore) jsonBlob(mediaType string, v any) ocispec.Descriptor {
	s.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.blob(mediaType, data)
}

// image writes a config, the given layers, and a manifest for one platform.
func (s *testStore) image(arch string, manifestType string, layers ...ocispec.Descriptor) ocispec.Descriptor {
	s.t.Helper()
	diffIDs := make([]digest.Digest, len(layers))
	for i, l := range layers {
		diffIDs[i] = l.Digest
	}
	config := s.jsonBlob(ocispec.MediaTypeImageConfig, map[string]any{
		"architecture": arch,
		"os":           "linux",
		"rootfs":       map[string]any{"type": "layers", "diff_ids": diffIDs},
	})
	return s.jsonBlob(manifestType, map[string]any{
		"schemaVersion": 2,
		"mediaType":     manifestType,
		"config":        config,
		"layers":        layers,
	})
}

func (s *testStore) multiArch(amd64, arm64 ocispec.Descriptor) ocispec.Descriptor {
	amd64.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	arm64.Platform = &ocispec.Platform{OS: "linux", Architecture: "arm64"}
	return s.jsonBlob(ocispec.MediaTypeImageIndex, map[string]any{
		"schemaVersion": 2,
		"mediaType":     ocispec.MediaTypeImageIndex,
		"manifests":     []ocispec.Descriptor{amd64, arm64},
	})
}

func (s *testStore) tag(ref string, desc ocispec.Descriptor) {
	s.t.Helper()
	desc.Annotations = map[string]string{refAnnotation: ref}
	desc.Platform = nil
	s.index = append(s.index, desc)
	data, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": s.index})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "index.json"), data, 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *testStore) blobPath(d digest.Digest) string {
	return filepath.Join(s.dir, "blobs", "sha256", d.Encoded())
}

// newCache creates a cache whose meta.db was initialized by containerd's own code.
func newCache(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dbDir := filepath.Join(dir, metadataDirName)
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bdb, err := bolt.Open(filepath.Join(dbDir, metaDBName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bdb.Close()
	backend, err := local.NewStore(filepath.Join(dir, contentDirName))
	if err != nil {
		t.Fatal(err)
	}
	if err := metadata.NewDB(bdb, backend, nil).Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// containerdView reopens the cache with containerd's code, as the node would.
type containerdView struct {
	ctx context.Context
	bdb *bolt.DB
	db  *metadata.DB
	cs  content.Store
	is  images.Store
}

func openView(t *testing.T, cache string) containerdView {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(cache, metadataDirName, metaDBName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bdb.Close() })
	backend, err := local.NewStore(filepath.Join(cache, contentDirName))
	if err != nil {
		t.Fatal(err)
	}
	db := metadata.NewDB(bdb, backend, nil)
	if err := db.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return containerdView{
		ctx: namespaces.WithNamespace(context.Background(), namespace),
		bdb: bdb,
		db:  db,
		cs:  db.ContentStore(),
		is:  metadata.NewImageStore(db),
	}
}

func imageNames(t *testing.T, v containerdView) map[string]images.Image {
	t.Helper()
	list, err := v.is.List(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]images.Image{}
	for _, img := range list {
		out[img.Name] = img
	}
	return out
}

// checkLikeCRI runs the same checks Kubernetes' side of containerd runs on an
// image at startup, for one platform.
func checkLikeCRI(t *testing.T, v containerdView, img images.Image, platform string) {
	t.Helper()
	matcher := platforms.Only(platforms.MustParse(platform))
	ok, _, _, missing, err := images.Check(v.ctx, v.cs, img.Target, matcher)
	if err != nil {
		t.Fatalf("%s %s: check: %v", img.Name, platform, err)
	}
	if !ok || len(missing) != 0 {
		t.Fatalf("%s %s: ok=%v missing=%v", img.Name, platform, ok, missing)
	}
	diffIDs, err := img.RootFS(v.ctx, v.cs, matcher)
	if err != nil {
		t.Fatalf("%s %s: rootfs: %v", img.Name, platform, err)
	}
	if len(diffIDs) == 0 {
		t.Fatalf("%s %s: empty rootfs", img.Name, platform)
	}
	config, err := img.Config(v.ctx, v.cs, matcher)
	if err != nil {
		t.Fatalf("%s %s: config: %v", img.Name, platform, err)
	}
	if _, err := content.ReadBlob(v.ctx, v.cs, config); err != nil {
		t.Fatalf("%s %s: reading config: %v", img.Name, platform, err)
	}
}

func hasBlob(cache string, d digest.Digest) bool {
	_, err := os.Stat(blobDest(filepath.Join(cache, contentDirName), d))
	return err == nil
}

func mustSeed(t *testing.T, store, cache string, opts options) report {
	t.Helper()
	if opts.rateMB == 0 {
		opts.rateMB = 1000
	}
	rep, err := seed(store, cache, opts)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// fullStore holds a multi-arch image, a single-arch one, and a Helm chart, with
// a layer shared between images.
func fullStore(t *testing.T) (*testStore, []ocispec.Descriptor) {
	s := newTestStore(t)
	shared := s.blob(ocispec.MediaTypeImageLayerGzip, []byte("shared layer"))
	amd := s.blob(ocispec.MediaTypeImageLayerGzip, []byte("amd64 layer"))
	arm := s.blob(ocispec.MediaTypeImageLayerGzip, []byte("arm64 layer"))
	pauseLayer := s.blob(images.MediaTypeDockerSchema2LayerGzip, []byte("pause layer"))

	nginx := s.multiArch(
		s.image("amd64", ocispec.MediaTypeImageManifest, shared, amd),
		s.image("arm64", ocispec.MediaTypeImageManifest, shared, arm),
	)
	s.tag("nginx:alpine", nginx)
	s.tag("registry.k8s.io/pause:3.9", s.image("amd64", images.MediaTypeDockerSchema2Manifest, shared, pauseLayer))

	chartConfig := s.jsonBlob(helmConfigType, map[string]string{"name": "c"})
	chartLayer := s.blob("application/vnd.cncf.helm.chart.content.v1.tar+gzip", []byte("chart"))
	s.tag("ghcr.io/o/chart:1.0", s.jsonBlob(ocispec.MediaTypeImageManifest, map[string]any{
		"schemaVersion": 2, "config": chartConfig, "layers": []ocispec.Descriptor{chartLayer},
	}))
	return s, []ocispec.Descriptor{shared, amd, arm, pauseLayer, nginx, chartConfig, chartLayer}
}

// --- what containerd sees ---------------------------------------------------

func TestContainerdSeesImagesAndGCKeepsThem(t *testing.T) {
	s, blobs := fullStore(t)
	cache := newCache(t)

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.added != 2 || rep.charts != 1 || len(rep.problems) != 0 {
		t.Fatalf("report: %+v", rep)
	}

	v := openView(t, cache)
	names := imageNames(t, v)
	nginx, ok := names["docker.io/library/nginx:alpine"]
	if !ok {
		t.Fatalf("short ref was not qualified: %v", names)
	}
	pause, ok := names["registry.k8s.io/pause:3.9"]
	if !ok {
		t.Fatalf("full ref changed: %v", names)
	}
	if _, ok := names["ghcr.io/o/chart:1.0"]; ok {
		t.Fatal("chart was registered as an image")
	}
	if nginx.Labels[pinnedLabel] != pinnedValue {
		t.Fatalf("not pinned: %v", nginx.Labels)
	}

	check := func() {
		t.Helper()
		checkLikeCRI(t, v, nginx, "linux/amd64")
		checkLikeCRI(t, v, nginx, "linux/arm64")
		checkLikeCRI(t, v, pause, "linux/amd64")
	}
	check()

	// An unregistered blob proves garbage collection really deletes things.
	orphan := digest.FromString("orphan")
	orphanPath := blobDest(filepath.Join(cache, contentDirName), orphan)
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o444); err != nil {
		t.Fatal(err)
	}

	// Containerd only sweeps the blob directory after a deletion, so delete a
	// throwaway blob the way an image removal would.
	throwaway := []byte("throwaway")
	if err := content.WriteBlob(v.ctx, v.cs, "throwaway", strings.NewReader(string(throwaway)),
		ocispec.Descriptor{Digest: digest.FromBytes(throwaway), Size: int64(len(throwaway))}); err != nil {
		t.Fatal(err)
	}
	if err := v.cs.Delete(v.ctx, digest.FromBytes(throwaway)); err != nil {
		t.Fatal(err)
	}

	if _, err := v.db.GarbageCollect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hasBlob(cache, orphan) {
		t.Fatal("garbage collection did not sweep: orphan survived")
	}
	check()

	for _, b := range blobs[:5] {
		if !hasBlob(cache, b.Digest) {
			t.Fatalf("garbage collection deleted %s", b.Digest)
		}
	}
	for _, b := range blobs[5:] {
		if hasBlob(cache, b.Digest) {
			t.Fatalf("chart blob %s was placed", b.Digest)
		}
	}
}

// --- blob placement ---------------------------------------------------------

func TestHardlinksSharedFilesystem(t *testing.T) {
	s, blobs := fullStore(t)
	cache := filepath.Join(filepath.Dir(s.dir), "cache")
	if err := os.CopyFS(cache, os.DirFS(newCache(t))); err != nil {
		t.Fatal(err)
	}

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.copied != 0 || rep.linked == 0 {
		t.Fatalf("report: %+v", rep)
	}
	src, _ := os.Stat(s.blobPath(blobs[0].Digest))
	dst, err := os.Stat(blobDest(filepath.Join(cache, contentDirName), blobs[0].Digest))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(src, dst) {
		t.Fatal("blob was not hardlinked")
	}
	if src.Mode().Perm() != 0o644 {
		t.Fatalf("seeding changed the store blob's mode: %v", src.Mode())
	}
}

func TestCopyVerifiesAndLeavesBlobsReadOnly(t *testing.T) {
	s, blobs := fullStore(t)
	cache := newCache(t)

	rep := mustSeed(t, s.dir, cache, options{copy: true})
	if rep.linked != 0 || rep.copied == 0 {
		t.Fatalf("report: %+v", rep)
	}
	src, _ := os.Stat(s.blobPath(blobs[0].Digest))
	dst, err := os.Stat(blobDest(filepath.Join(cache, contentDirName), blobs[0].Digest))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(src, dst) {
		t.Fatal("-copy hardlinked the blob")
	}
	if dst.Mode().Perm() != 0o444 {
		t.Fatalf("mode: %v", dst.Mode())
	}

	entries, _ := os.ReadDir(filepath.Join(cache, contentDirName))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".seed-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestCopyRejectsCorruptBlob(t *testing.T) {
	s, blobs := fullStore(t)
	path := s.blobPath(blobs[0].Digest)
	if err := os.WriteFile(path, []byte("sharedXlayer"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := newCache(t)

	_, err := seed(s.dir, cache, options{copy: true, rateMB: 1000})
	if err == nil || !strings.Contains(err.Error(), "does not match its digest") {
		t.Fatalf("err = %v", err)
	}
	if hasBlob(cache, blobs[0].Digest) {
		t.Fatal("corrupt blob reached the cache")
	}
}

func TestCopyHonorsRate(t *testing.T) {
	src := filepath.Join(t.TempDir(), "blob")
	data := make([]byte, 3*1024*1024)
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	start := time.Now()
	if err := copyBlob(src, filepath.Join(dir, "out"), dir, digest.FromBytes(data), 2); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("3 MB at 2 MB/s took only %v", elapsed)
	}
}

// --- reruns and moved tags --------------------------------------------------

func TestRerunChangesNothing(t *testing.T) {
	s, _ := fullStore(t)
	cache := newCache(t)
	mustSeed(t, s.dir, cache, options{})

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.added != 0 || rep.updated != 0 || rep.unchanged != 2 || rep.linked != 0 || rep.copied != 0 {
		t.Fatalf("report: %+v", rep)
	}
	v := openView(t, cache)
	for _, img := range imageNames(t, v) {
		if img.Name == "docker.io/library/nginx:alpine" {
			checkLikeCRI(t, v, img, "linux/arm64")
		}
	}
}

func TestMovedTagKeepsOtherLabels(t *testing.T) {
	s := newTestStore(t)
	first := s.image("amd64", ocispec.MediaTypeImageManifest, s.blob(ocispec.MediaTypeImageLayerGzip, []byte("v1")))
	s.tag("docker.io/library/app:latest", first)
	cache := newCache(t)
	mustSeed(t, s.dir, cache, options{})

	before := openView(t, cache)
	img := imageNames(t, before)["docker.io/library/app:latest"]
	img.Labels["io.cri-containerd.image"] = "managed"
	if _, err := before.is.Update(before.ctx, img, "labels"); err != nil {
		t.Fatal(err)
	}
	if err := before.bdb.Close(); err != nil {
		t.Fatal(err)
	}

	s.index = nil
	second := s.image("amd64", ocispec.MediaTypeImageManifest, s.blob(ocispec.MediaTypeImageLayerGzip, []byte("v2")))
	s.tag("docker.io/library/app:latest", second)

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.updated != 1 {
		t.Fatalf("report: %+v", rep)
	}
	v := openView(t, cache)
	img = imageNames(t, v)["docker.io/library/app:latest"]
	if img.Target.Digest != second.Digest {
		t.Fatalf("target: %s", img.Target.Digest)
	}
	if img.Labels["io.cri-containerd.image"] != "managed" || img.Labels[pinnedLabel] != pinnedValue {
		t.Fatalf("labels: %v", img.Labels)
	}
	checkLikeCRI(t, v, img, "linux/amd64")
}

// --- bad input --------------------------------------------------------------

func TestMissingBlobSkipsOnlyThatImage(t *testing.T) {
	s := newTestStore(t)
	layer := s.blob(ocispec.MediaTypeImageLayerGzip, []byte("gone"))
	s.tag("docker.io/library/broken:1", s.image("amd64", ocispec.MediaTypeImageManifest, layer))
	s.tag("docker.io/library/good:1", s.image("amd64", ocispec.MediaTypeImageManifest,
		s.blob(ocispec.MediaTypeImageLayerGzip, []byte("here"))))
	if err := os.Remove(s.blobPath(layer.Digest)); err != nil {
		t.Fatal(err)
	}
	cache := newCache(t)

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.added != 1 || len(rep.problems) != 1 || !strings.Contains(rep.problems[0], "broken") {
		t.Fatalf("report: %+v", rep)
	}
	v := openView(t, cache)
	names := imageNames(t, v)
	if _, ok := names["docker.io/library/broken:1"]; ok {
		t.Fatal("broken image was registered")
	}
	checkLikeCRI(t, v, names["docker.io/library/good:1"], "linux/amd64")
}

func TestRefsThatCollideAreReported(t *testing.T) {
	s := newTestStore(t)
	s.tag("nginx:1", s.image("amd64", ocispec.MediaTypeImageManifest, s.blob(ocispec.MediaTypeImageLayerGzip, []byte("a"))))
	s.tag("docker.io/library/nginx:1", s.image("amd64", ocispec.MediaTypeImageManifest, s.blob(ocispec.MediaTypeImageLayerGzip, []byte("b"))))

	rep := mustSeed(t, s.dir, newCache(t), options{})
	if rep.added != 1 || len(rep.problems) != 1 {
		t.Fatalf("report: %+v", rep)
	}
}

func TestRefusesLockedDatabase(t *testing.T) {
	old := dbLockTimeout
	dbLockTimeout = 100 * time.Millisecond
	t.Cleanup(func() { dbLockTimeout = old })

	s, blobs := fullStore(t)
	cache := newCache(t)
	bdb, err := bolt.Open(filepath.Join(cache, metadataDirName, metaDBName), 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bdb.Close()

	_, err = seed(s.dir, cache, options{rateMB: 1})
	if err == nil || !strings.Contains(err.Error(), "stop the k3d node") {
		t.Fatalf("err = %v", err)
	}
	if hasBlob(cache, blobs[0].Digest) {
		t.Fatal("blobs were placed despite the lock")
	}
}

func TestRefusesUnknownDatabaseVersion(t *testing.T) {
	s, _ := fullStore(t)
	cache := newCache(t)
	path := filepath.Join(cache, metadataDirName, metaDBName)
	bdb, err := bolt.Open(path, 0o644, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bdb.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("v1")).Put([]byte("version"), []byte{10}) // varint 5
	}); err != nil {
		t.Fatal(err)
	}
	bdb.Close()

	_, err = seed(s.dir, cache, options{rateMB: 1})
	if err == nil || !strings.Contains(err.Error(), "database version 5") {
		t.Fatalf("err = %v", err)
	}
}

func TestSeedsVersion3DatabaseWithoutMigrating(t *testing.T) {
	s, _ := fullStore(t)
	cache := newCache(t)
	path := filepath.Join(cache, metadataDirName, metaDBName)

	setVersion := func(varint byte) {
		t.Helper()
		bdb, err := bolt.Open(path, 0o644, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer bdb.Close()
		if err := bdb.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("v1")).Put([]byte("version"), []byte{varint})
		}); err != nil {
			t.Fatal(err)
		}
	}
	setVersion(6) // varint 3

	rep := mustSeed(t, s.dir, cache, options{})
	if rep.added != 2 {
		t.Fatalf("report: %+v", rep)
	}

	bdb, err := bolt.Open(path, 0o644, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var version []byte
	if err := bdb.View(func(tx *bolt.Tx) error {
		version = append(version, tx.Bucket([]byte("v1")).Get([]byte("version"))...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bdb.Close()
	if len(version) != 1 || version[0] != 6 {
		t.Fatalf("seeding changed the database version: %v", version)
	}
}

func TestRefusesMissingDatabase(t *testing.T) {
	s, _ := fullStore(t)
	cache := t.TempDir()

	_, err := seed(s.dir, cache, options{rateMB: 1})
	if err == nil || !strings.Contains(err.Error(), "start the cluster once") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, metadataDirName, metaDBName)); !os.IsNotExist(err) {
		t.Fatal("a meta.db was created")
	}
}

// --- safety -----------------------------------------------------------------

func TestDryRunWritesNothing(t *testing.T) {
	s, _ := fullStore(t)
	cache := t.TempDir()

	rep := mustSeed(t, s.dir, cache, options{dryRun: true})
	if rep.added != 2 || rep.charts != 1 || rep.linked == 0 {
		t.Fatalf("report: %+v", rep)
	}
	entries, _ := os.ReadDir(cache)
	if len(entries) != 0 {
		t.Fatalf("dry run wrote %v", entries)
	}
}

func TestBacksUpDatabaseAndLeavesStoreAlone(t *testing.T) {
	s, _ := fullStore(t)
	before := listTree(t, s.dir)
	cache := newCache(t)

	mustSeed(t, s.dir, cache, options{})

	if after := listTree(t, s.dir); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("store changed:\nbefore %v\nafter %v", before, after)
	}
	backups, _ := filepath.Glob(filepath.Join(cache, metadataDirName, metaDBName+".bak-*"))
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	bak, err := bolt.Open(backups[0], 0o600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer bak.Close()
	if err := bak.View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("v1")) == nil {
			return errdefs.ErrNotFound
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out = append(out, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
