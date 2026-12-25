package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// --- workers ---------------------------------------------------------------

// parallel calls fn on every item, at most n at a time, and waits.
func parallel[T any](n int, items []T, fn func(T)) {
	n = min(max(n, 1), len(items))
	next := make(chan T)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for item := range next {
				fn(item)
			}
		})
	}
	for _, item := range items {
		next <- item
	}
	close(next)
	wg.Wait()
}

// ioWorkers picks how many files to read or copy at once across dirs. An
// explicit -j wins. Otherwise a DVD or hard disk gets one, to keep it from
// seeking back and forth.
func ioWorkers(dirs ...string) int {
	if flagSet("j") {
		return jobs
	}
	for _, d := range dirs {
		if seeksSlowly(d) {
			return 1
		}
	}
	return max(jobs, 1)
}

// firstError keeps the first error reported by a set of workers.
type firstError struct {
	mu  sync.Mutex
	err error
}

func (f *firstError) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
	}
}

func (f *firstError) get() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// --- retries ---------------------------------------------------------------

const fetchAttempts = 4

// retryDelay is the pause after the first failed attempt. It doubles after
// each one. A variable so tests don't have to sit through it.
var retryDelay = time.Second

// retry runs fn until it works, up to fetchAttempts times. A refusal such as
// 401 or 404 won't change, so it returns at once, as it does when ctx ends.
func retry(ctx context.Context, fn func() error) error {
	var err error
	for i := range fetchAttempts {
		if i > 0 {
			select {
			case <-time.After(retryDelay << (i - 1)):
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		if err = fn(); err == nil || !worthRetrying(err) {
			return err
		}
	}
	return err
}

// permanentError marks an error that trying again won't fix.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func worthRetrying(err error) bool {
	if perm := (permanentError{}); errors.As(err, &perm) || errors.Is(err, os.ErrPermission) {
		return false
	}
	if terr := (*transport.Error)(nil); errors.As(err, &terr) {
		return retryableStatus(terr.StatusCode)
	}
	return true
}

func retryableStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// stallTimeout is how long a download may go without a single byte.
const stallTimeout = 2 * time.Minute

// stallReader cancels a transfer that stops making progress. A limit on the
// whole transfer would cut off a large file on a slow link.
type stallReader struct {
	r       io.Reader
	timer   *time.Timer
	stalled atomic.Bool
}

func newStallReader(r io.Reader, cancel context.CancelFunc) *stallReader {
	s := &stallReader{r: r}
	s.timer = time.AfterFunc(stallTimeout, func() {
		s.stalled.Store(true)
		cancel()
	})
	return s
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && s.stalled.Load() {
		return n, fmt.Errorf("no data for %s", stallTimeout)
	}
	s.timer.Reset(stallTimeout)
	return n, err
}

func (s *stallReader) stop() { s.timer.Stop() }

// --- atomic writes ---------------------------------------------------------

// tmpPrefix starts the name of every file still being written to a store.
const tmpPrefix = ".gappy-tmp-"

const copyBufSize = 1 << 20

var copyBufs = sync.Pool{New: func() any { b := make([]byte, copyBufSize); return &b }}

// copyBuffered copies with a large pooled buffer. The wrappers hide
// os.File's WriteTo and ReadFrom, which would fall back to a 32 KB one.
func copyBuffered(dst io.Writer, src io.Reader) (int64, error) {
	buf := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(buf)
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, *buf)
}

// writeAtomic streams r into path through a temp file in the same directory.
// path either keeps its old content or gets all of the new, even if gappy is
// killed. check, if set, can reject the finished temp file.
func writeAtomic(path string, r io.Reader, check func(tmp string) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed

	if _, err := copyBuffered(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if check != nil {
		if err := check(tmp.Name()); err != nil {
			return err
		}
	}
	perm.chmodFile(tmp.Name()) // os.CreateTemp is always 0600
	return os.Rename(tmp.Name(), path)
}

// digestReader fails at EOF unless everything read hashes to want.
type digestReader struct {
	r    io.Reader
	h    interface{ Sum([]byte) []byte }
	want string
}

func newDigestReader(r io.Reader, wantHex string) io.Reader {
	h := sha256.New()
	return &digestReader{r: io.TeeReader(r, h), h: h, want: wantHex}
}

func (d *digestReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err == io.EOF {
		if got := hex.EncodeToString(d.h.Sum(nil)); got != d.want {
			return n, fmt.Errorf("content is sha256:%s, want sha256:%s", got, d.want)
		}
	}
	return n, err
}

// --- blob paths ------------------------------------------------------------

func blobPath(storeDir, hexDigest string) string {
	return filepath.Join(storeDir, "blobs", "sha256", hexDigest)
}

// isBlobName reports whether name is a sha256 digest. Anything else in the
// blobs directory is a leftover from an interrupted write.
func isBlobName(name string) bool {
	if len(name) != sha256.Size*2 {
		return false
	}
	for _, c := range []byte(name) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// hasBlob reports whether storeDir holds d in full. Only the size is checked;
// gappy verify is what reads the content.
func hasBlob(storeDir string, d v1.Descriptor) bool {
	fi, err := os.Stat(blobPath(storeDir, d.Digest.Hex))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == d.Size
}

// --- manifests -------------------------------------------------------------

// maxManifestBytes caps a manifest read. Registries refuse anything over 4 MB.
const maxManifestBytes = 32 << 20

// manifestDoc is the part of an image manifest or index that names other blobs.
type manifestDoc struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     types.MediaType `json:"mediaType"`
	Manifests     []v1.Descriptor `json:"manifests"`
	Config        *v1.Descriptor  `json:"config"`
	Layers        []v1.Descriptor `json:"layers"`
}

func parseManifest(raw []byte) (manifestDoc, error) {
	var doc manifestDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return doc, fmt.Errorf("parse manifest: %w", err)
	}
	for _, d := range append(doc.blobs(), doc.Manifests...) {
		if d.Digest.Algorithm != "sha256" || !isBlobName(d.Digest.Hex) {
			return doc, fmt.Errorf("parse manifest: unsupported digest %q", d.Digest)
		}
	}
	return doc, nil
}

// blobs lists the config and layers.
func (m manifestDoc) blobs() []v1.Descriptor {
	var out []v1.Descriptor
	if m.Config != nil {
		out = append(out, *m.Config)
	}
	return append(out, m.Layers...)
}

// mediaType is the document's own type, or the OCI default for its shape. The
// field is optional in OCI manifests.
func (m manifestDoc) mediaType() types.MediaType {
	switch {
	case m.MediaType != "":
		return m.MediaType
	case m.Manifests != nil:
		return types.OCIImageIndex
	}
	return types.OCIManifestSchema1
}

func isManifestType(mt types.MediaType) bool { return mt.IsIndex() || mt.IsImage() }

// manifestType settles a manifest's media type from its content and the
// Content-Type it came with. Clients do send that with parameters, or as plain
// application/json.
func manifestType(doc manifestDoc, contentType string) types.MediaType {
	if isManifestType(doc.MediaType) {
		return doc.MediaType
	}
	if mt, _, err := mime.ParseMediaType(contentType); err == nil && isManifestType(types.MediaType(mt)) {
		return types.MediaType(mt)
	}
	return doc.mediaType()
}

// isForeign reports whether d is a layer registries aren't expected to hold,
// such as a Windows base layer. Its absence isn't damage.
func isForeign(d v1.Descriptor) bool { return len(d.URLs) > 0 || !d.MediaType.IsDistributable() }

// readManifestBlob reads a manifest from the store and checks its digest.
func readManifestBlob(storeDir, hexDigest string) ([]byte, error) {
	f, err := os.Open(blobPath(storeDir, hexDigest))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("sha256:%s is too large to be a manifest", hexDigest[:12])
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != hexDigest {
		return nil, fmt.Errorf("manifest sha256:%s is corrupt", hexDigest[:12])
	}
	return raw, nil
}

// --- image trees -----------------------------------------------------------

// imageTree is everything one index.json entry reaches.
type imageTree struct {
	desc v1.Descriptor
	// blobs holds what is on disk, by digest and size.
	blobs blobMap
	// missing lists what the image needs and the store lacks, or holds at the
	// wrong size.
	missing []v1.Descriptor
	// absent lists platforms of a multi-arch index whose manifest isn't in the
	// store. Other tools make such stores on purpose, to carry one platform.
	absent []v1.Descriptor
	// err is set when a manifest is there but can't be read, so the lists
	// above are incomplete.
	err error
}

func (t imageTree) size() int64 {
	total := int64(0)
	for _, n := range t.blobs {
		total += n
	}
	return total
}

// problem says why the image can't be used, or returns nil.
func (t imageTree) problem() error {
	switch {
	case t.err != nil:
		return t.err
	case len(t.missing) > 0:
		return fmt.Errorf("%d blob(s) missing, such as %s", len(t.missing), shortDigest(t.missing[0].Digest))
	}
	return nil
}

func (t imageTree) complete() bool { return t.problem() == nil && len(t.absent) == 0 }

// readTree walks everything desc reaches in storeDir.
func readTree(storeDir string, desc v1.Descriptor) imageTree {
	t := imageTree{desc: desc, blobs: make(blobMap)}
	t.err = t.walk(storeDir, desc, true)
	if t.err != nil && desc.MediaType != "" && !isManifestType(desc.MediaType) {
		// The layout spec allows an entry for a bare blob. Only one that
		// doesn't read as a manifest is taken for that, since older versions
		// recorded whatever type a client sent.
		t = imageTree{desc: desc, blobs: make(blobMap)}
		t.leaf(storeDir, desc)
	}
	return t
}

// readTrees walks several entries at once, in the order given.
func readTrees(storeDir string, descs []v1.Descriptor) []imageTree {
	trees := make([]imageTree, len(descs))
	idx := make([]int, len(descs))
	for i := range idx {
		idx[i] = i
	}
	parallel(ioWorkers(storeDir), idx, func(i int) { trees[i] = readTree(storeDir, descs[i]) })
	return trees
}

func (t *imageTree) walk(storeDir string, d v1.Descriptor, top bool) error {
	hexDigest := d.Digest.Hex
	if d.Digest.Algorithm != "sha256" || !isBlobName(hexDigest) {
		return fmt.Errorf("unsupported digest %q", d.Digest)
	}
	if _, seen := t.blobs[hexDigest]; seen {
		return nil
	}
	raw, err := readManifestBlob(storeDir, hexDigest)
	if errors.Is(err, os.ErrNotExist) {
		if top {
			t.missing = append(t.missing, d)
		} else {
			t.absent = append(t.absent, d)
		}
		return nil
	}
	if err != nil {
		return err
	}
	t.blobs[hexDigest] = int64(len(raw))

	doc, err := parseManifest(raw)
	if err != nil {
		return fmt.Errorf("sha256:%s: %w", hexDigest[:12], err)
	}
	for _, c := range doc.Manifests {
		if !isManifestType(c.MediaType) {
			t.leaf(storeDir, c)
		} else if err := t.walk(storeDir, c, false); err != nil {
			return err
		}
	}
	for _, b := range doc.blobs() {
		t.leaf(storeDir, b)
	}
	return nil
}

func (t *imageTree) leaf(storeDir string, d v1.Descriptor) {
	if _, seen := t.blobs[d.Digest.Hex]; seen {
		return
	}
	fi, err := os.Stat(blobPath(storeDir, d.Digest.Hex))
	if err != nil {
		if !isForeign(d) {
			t.missing = append(t.missing, d)
		}
		return
	}
	t.blobs[d.Digest.Hex] = fi.Size()
	if fi.Size() != d.Size {
		t.missing = append(t.missing, d)
	}
}

// --- index updates ---------------------------------------------------------

// indexMu serializes store updates within this process, for filesystems that
// have no locks.
var indexMu sync.Mutex

// lockFile is what gappy processes lock to take turns. It is a file of its own
// because NFS can't lock a directory, and index.json is replaced on each write.
const lockFile = ".gappy-lock"

var lockWarning sync.Once

// lockStore keeps other gappy processes from changing index.json or removing
// blobs until unlock is called. If the filesystem has no locks, it says so and
// goes ahead.
func lockStore(storeDir string) (unlock func()) {
	indexMu.Lock()
	path := filepath.Join(storeDir, lockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, perm.file)
	if err == nil {
		perm.chmodFile(path)
		err = flockFile(f)
	}
	if err != nil {
		lockWarning.Do(func() {
			log.Printf("warning: can't lock %s, so don't run two gappy commands on it at once: %v", storeDir, err)
		})
	}
	return func() {
		if f != nil {
			f.Close()
		}
		indexMu.Unlock()
	}
}

// updateIndex rewrites index.json as fn(current entries). It re-reads the file
// under a lock, so concurrent writers don't drop each other's entries. If fn
// fails, the index stays as it is.
//
// gc holds the same lock. Blobs that fn sees in the store are safe from it once
// the entry that needs them is written.
func updateIndex(storeDir string, fn func([]v1.Descriptor) ([]v1.Descriptor, error)) error {
	defer lockStore(storeDir)()

	idx, err := readStoreIndex(storeDir)
	if err != nil {
		return err
	}
	descs, err := fn(idx.Manifests)
	if err != nil {
		return err
	}
	return writeStoreIndex(storeDir, descs)
}

// errBlobsGone means blobs vanished before their image was in index.json,
// which is what a gappy rmi in another process does to ones it sees no use for.
var errBlobsGone = errors.New("another process removed blobs of this image")

// commitTries is how often pack fetches blobs lost that way again.
const commitTries = 3

// addToStore brings blobs from srcDir into dstDir and then applies fn to its
// index.
func addToStore(srcDir, dstDir string, blobs blobMap, fn func([]v1.Descriptor) []v1.Descriptor) error {
	copyLacking := func() error {
		var todo []copyJob
		for h, size := range blobs {
			dst := blobPath(dstDir, h)
			if fi, err := os.Stat(dst); err != nil || fi.Size() != size {
				todo = append(todo, copyJob{blobPath(srcDir, h), dst})
			}
		}
		return copyAll(srcDir, dstDir, todo)
	}
	if err := copyLacking(); err != nil {
		return err
	}
	return updateIndex(dstDir, func(descs []v1.Descriptor) ([]v1.Descriptor, error) {
		// Usually there is nothing left to do. If a gc took some of the blobs in
		// the meantime, they go back while the lock keeps the next one out.
		if err := copyLacking(); err != nil {
			return nil, err
		}
		return fn(descs), nil
	})
}

const ociLayoutJSON = "{\"imageLayoutVersion\":\"1.0.0\"}\n"

// ensureStore creates whatever parts of an empty OCI layout storeDir lacks.
// The directory may already exist, set up with the mode a shared store needs.
func ensureStore(storeDir string) error {
	if err := perm.mkdirAll(filepath.Join(storeDir, "blobs", "sha256")); err != nil {
		return err
	}
	defer lockStore(storeDir)()

	if _, err := os.Stat(filepath.Join(storeDir, "oci-layout")); errors.Is(err, os.ErrNotExist) {
		if err := writeStoreFile(filepath.Join(storeDir, "oci-layout"), []byte(ociLayoutJSON)); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(storeDir, "index.json")); errors.Is(err, os.ErrNotExist) {
		return writeStoreIndex(storeDir, []v1.Descriptor{})
	}
	return nil
}

// writeStoreFile writes a small store file at the policy's mode.
func writeStoreFile(path string, data []byte) error {
	return writeAtomic(path, bytes.NewReader(data), nil)
}
