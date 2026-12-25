package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func fastRetries(t *testing.T) {
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
}

// layersOf returns the layer digests of an image in a store.
func layersOf(t *testing.T, dir string, manifest v1.Hash) []v1.Descriptor {
	t.Helper()
	doc, err := parseManifest(must[[]byte](t)(readManifestBlob(dir, manifest.Hex)))
	if err != nil {
		t.Fatal(err)
	}
	return doc.Layers
}

// --- upstream registry -----------------------------------------------------

// upstream is a source registry that records requests and can fail them.
type upstream struct {
	host string
	mu   sync.Mutex
	reqs []string
	fail func(r *http.Request) bool
	// before runs ahead of each request, without holding mu.
	before func(r *http.Request)
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u.before != nil {
			u.before(r)
		}
		u.mu.Lock()
		u.reqs = append(u.reqs, r.Method+" "+r.URL.Path)
		fail := u.fail != nil && u.fail(r)
		u.mu.Unlock()
		if fail {
			// Promise more than arrives, as a dropped connection does.
			w.Header().Set("Content-Length", "1000000")
			w.Write([]byte("partial"))
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u.host = strings.TrimPrefix(srv.URL, "http://")
	return u
}

func (u *upstream) push(t *testing.T, ref string, x remote.Taggable) {
	t.Helper()
	r := must[name.Reference](t)(name.ParseReference(u.host + "/" + ref))
	if err := remote.Push(r, x); err != nil {
		t.Fatal(err)
	}
}

func (u *upstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reqs = nil
}

func (u *upstream) count(substr string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, r := range u.reqs {
		if strings.Contains(r, substr) {
			n++
		}
	}
	return n
}

func packRefs(t *testing.T, store string, refs ...string) []string {
	t.Helper()
	var list []ImageRef
	for _, r := range refs {
		list = append(list, ImageRef{Source: r, Rewrite: r})
	}
	f, err := packImages(store, list)
	if err != nil {
		t.Fatal(err)
	}
	return f.list
}

func mustVerify(t *testing.T, store string) *verifyReport {
	t.Helper()
	rep := must[*verifyReport](t)(verifyStore(store))
	if !rep.ok() || len(rep.warnings) > 0 {
		t.Fatalf("store is damaged: %v %v", rep.problems, rep.warnings)
	}
	return rep
}

// --- pack ------------------------------------------------------------------

// Two tags of one image must both end up in the index. The blob being there
// already used to count as the second tag being up to date.
func TestPackTagsSharingADigest(t *testing.T) {
	up := newUpstream(t)
	img := must[v1.Image](t)(random.Image(256, 2))
	up.push(t, "app:v1", img)
	up.push(t, "app:latest", img)

	store := t.TempDir() // exists, but is not a store yet
	if f := packRefs(t, store, up.host+"/app:v1", up.host+"/app:latest"); len(f) > 0 {
		t.Fatal(f)
	}
	refs := storeRefs(t, store)
	for _, r := range []string{"/app:v1", "/app:latest"} {
		if refs[up.host+r] != mustDigest(t, img) {
			t.Errorf("%s is not in the index: %v", r, refs)
		}
	}
	mustVerify(t, store)
}

// A tag that moves away and back finds its old blobs in the store, but the
// index must still follow it.
func TestPackTagMovesBack(t *testing.T) {
	up := newUpstream(t)
	a := must[v1.Image](t)(random.Image(64, 1))
	b := must[v1.Image](t)(random.Image(64, 1))
	store := t.TempDir()
	ref := up.host + "/app:v1"
	for i, img := range []v1.Image{a, b, a} {
		up.push(t, "app:v1", img)
		if f := packRefs(t, store, ref); len(f) > 0 {
			t.Fatal(f)
		}
		if got := storeRefs(t, store)[ref]; got != mustDigest(t, img) {
			t.Fatalf("step %d: index has %s", i, got)
		}
	}
	if n := len(must[ociIndexJSON](t)(readStoreIndex(store)).Manifests); n != 1 {
		t.Errorf("%d index entries, want 1", n)
	}
}

func TestPackRerunOnlyChecksTheTag(t *testing.T) {
	up := newUpstream(t)
	idx := must[v1.ImageIndex](t)(random.Index(256, 2, 3))
	up.push(t, "app:v1", idx)
	store := t.TempDir()
	pinned := up.host + "/app@" + mustDigest(t, idx).String()
	packRefs(t, store, up.host+"/app:v1", pinned)

	up.reset()
	packRefs(t, store, up.host+"/app:v1")
	if up.count("GET /v2/app/") != 0 || up.count("HEAD /v2/app/manifests/v1") != 1 {
		t.Errorf("unchanged tag cost %v", up.reqs)
	}
	up.reset()
	packRefs(t, store, pinned)
	if up.count("") != 0 {
		t.Errorf("pinned digest already in the store cost %v", up.reqs)
	}
}

// Packing again has to notice and refill holes, not trust the manifest alone.
func TestPackHealsDamage(t *testing.T) {
	up := newUpstream(t)
	img := must[v1.Image](t)(random.Image(512, 3))
	up.push(t, "app:v1", img)
	ref := up.host + "/app:v1"
	store := t.TempDir()
	packRefs(t, store, ref)
	layers := layersOf(t, store, mustDigest(t, img))

	if err := os.Remove(blobPath(store, layers[0].Digest.Hex)); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(blobPath(store, layers[1].Digest.Hex), 10); err != nil {
		t.Fatal(err)
	}
	if f := packRefs(t, store, ref); len(f) > 0 {
		t.Fatal(f)
	}
	mustVerify(t, store)

	// A manifest cut short by a crash.
	writeFile(t, blobPath(store, mustDigest(t, img).Hex), `{"schema`)
	if f := packRefs(t, store, ref); len(f) > 0 {
		t.Fatal(f)
	}
	mustVerify(t, store)
}

func TestPackSharedLayerDownloadedOnce(t *testing.T) {
	up := newUpstream(t)
	base := must[v1.Image](t)(random.Image(100_000, 1))
	baseLayer := must[[]v1.Layer](t)(base.Layers())[0]
	var refs []string
	for i := range 6 {
		extra := must[v1.Layer](t)(random.Layer(64, "application/vnd.oci.image.layer.v1.tar+gzip"))
		up.push(t, fmt.Sprintf("app%d:v1", i), must[v1.Image](t)(mutate.AppendLayers(base, extra)))
		refs = append(refs, fmt.Sprintf("%s/app%d:v1", up.host, i))
	}
	up.reset()
	store := t.TempDir()
	if f := packRefs(t, store, refs...); len(f) > 0 {
		t.Fatal(f)
	}
	if n := up.count(must[v1.Hash](t)(baseLayer.Digest()).Hex); n != 1 {
		t.Errorf("shared layer requested %d times", n)
	}
	if n := len(storeRefs(t, store)); n != len(refs) {
		t.Errorf("%d images in the index, want %d", n, len(refs))
	}
	mustVerify(t, store)
}

func TestPackRetriesBrokenTransfer(t *testing.T) {
	fastRetries(t)
	up := newUpstream(t)
	img := must[v1.Image](t)(random.Image(4096, 2))
	up.push(t, "app:v1", img)
	failed := map[string]bool{}
	up.fail = func(r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") || failed[r.URL.Path] {
			return false
		}
		failed[r.URL.Path] = true
		return true
	}
	store := t.TempDir()
	if f := packRefs(t, store, up.host+"/app:v1"); len(f) > 0 {
		t.Fatal(f)
	}
	if len(failed) == 0 {
		t.Fatal("nothing failed, so nothing was tested")
	}
	if rep := mustVerify(t, store); rep.leftovers != 0 {
		t.Errorf("%d temp files left behind", rep.leftovers)
	}
}

// An image that can't be completed must stay out of the index and be reported.
func TestPackReportsFailure(t *testing.T) {
	fastRetries(t)
	up := newUpstream(t)
	good := must[v1.Image](t)(random.Image(64, 1))
	bad := must[v1.Image](t)(random.Image(64, 2))
	up.push(t, "good:v1", good)
	up.push(t, "bad:v1", bad)
	layer := must[v1.Hash](t)(must[[]v1.Layer](t)(bad.Layers())[1].Digest())
	up.fail = func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, layer.String())
	}
	store := t.TempDir()
	f := packRefs(t, store, up.host+"/good:v1", up.host+"/bad:v1", up.host+"/nope:v1")
	if len(f) != 2 {
		t.Fatalf("failures: %v", f)
	}
	refs := storeRefs(t, store)
	if len(refs) != 1 || refs[up.host+"/good:v1"].Hex == "" {
		t.Errorf("index: %v", refs)
	}
	mustVerify(t, store)
}

func TestPackCharts(t *testing.T) {
	fastRetries(t)
	good := chartTgz(t, "app", "1.0.0", "x")
	var tries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app-1.0.0.tgz":
			if tries.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write(good)
		case "/cut-1.0.0.tgz":
			w.Write(good[:len(good)-6])
		case "/login-1.0.0.tgz":
			io.WriteString(w, "<html>please sign in</html>")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	var refs []ChartRef
	for _, n := range []string{"app", "cut", "login", "gone"} {
		refs = append(refs, ChartRef{Type: "http", RepoName: "r", RepoURL: srv.URL, Name: n, Version: "1.0.0"})
	}
	f, err := packCharts(store, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.list) != 3 {
		t.Errorf("failures: %v", f.list)
	}
	files := must[[]os.DirEntry](t)(os.ReadDir(filepath.Join(store, "helm", "r")))
	if len(files) != 1 || files[0].Name() != "app-1.0.0.tgz" {
		t.Errorf("stored %v", files)
	}
}

// --- manifests -------------------------------------------------------------

func TestLoadRefsMultiDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.yaml")
	writeFile(t, path, "kind: Images\nspec:\n  images:\n  - name: a:1\n---\nkind: Images\nspec:\n  images:\n  - name: b:1\n    rewrite: c:1\n---\nkind: Charts\nspec:\n  charts: []\n")
	got := must[[]ImageRef](t)(loadRefs(path))
	want := []ImageRef{{"a:1", "a:1"}, {"b:1", "c:1"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	writeFile(t, path, "kind: Images\nspec:\n  images: []\n")
	if got, err := loadRefs(path); err != nil || len(got) != 0 {
		t.Errorf("empty manifest: %v, %v", got, err)
	}
	writeFile(t, path, "replicas: 2\n")
	if got, err := loadRefs(path); err == nil {
		t.Errorf("a YAML that isn't a manifest was read as refs: %v", got)
	}
}

func TestFindRefsInFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	digest := "sha256:" + strings.Repeat("a", 64)
	writeFile(t, path, "image: nginx@"+digest+"\n"+
		`{"image": "redis:7", "x": {"image":"busybox:1"}}`+"\n"+
		strings.Repeat(" ", 200_000)+"IMAGE=alpine:3\n"+
		"image: last:1")
	got := must[[]string](t)(findRefsInFile(path))
	want := []string{"nginx@" + digest, "redis:7", "busybox:1", "alpine:3", "last:1"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	writeFile(t, path, "\x7fELF\x00\x00 image: nope:1\n")
	if got := must[[]string](t)(findRefsInFile(path)); len(got) != 0 {
		t.Errorf("binary file yielded %v", got)
	}
}

// --- verify, rmi -----------------------------------------------------------

func TestVerifyFindsDamage(t *testing.T) {
	store := newTestStore(t)
	layers := layersOf(t, store, addTestImage(t, store, "a:1"))
	mustVerify(t, store)

	if err := os.Remove(blobPath(store, layers[0].Digest.Hex)); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, blobPath(store, layers[1].Digest.Hex))
	data[0] ^= 1
	if err := os.WriteFile(blobPath(store, layers[1].Digest.Hex), data, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(store, "blobs", "sha256", tmpPrefix+"123"), "x")
	if err := os.MkdirAll(filepath.Join(store, "helm", "r"), 0o755); err != nil {
		t.Fatal(err)
	}
	tgz := chartTgz(t, "c", "1.0.0", "")
	writeFile(t, filepath.Join(store, "helm", "r", "c-1.0.0.tgz"), string(tgz[:len(tgz)-6]))

	rep := must[*verifyReport](t)(verifyStore(store))
	if rep.missing != 1 || rep.corrupt != 1 || rep.badCharts != 1 || rep.leftovers != 1 {
		t.Errorf("got %+v", rep)
	}
}

func TestRmiKeepsBlobsWhenAManifestIsUnreadable(t *testing.T) {
	store := newTestStore(t)
	addTestImage(t, store, "a:1")
	b := addTestImage(t, store, "b:1")
	layers := layersOf(t, store, b)
	writeFile(t, blobPath(store, b.Hex), "{bad")

	if _, err := removeImage(store, "a:1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gcOrphanedBlobs(store); err == nil {
		t.Error("gc ran without knowing what b:1 needs")
	}
	for _, l := range layers {
		if !hasBlob(store, l) {
			t.Errorf("deleted layer %s of b:1", l.Digest)
		}
	}
	if _, err := removeImage(store, "nope"); err == nil {
		t.Error("removing an unknown image must fail")
	}
}

func TestRmiSparesFreshTempFiles(t *testing.T) {
	store := newTestStore(t)
	dir := filepath.Join(store, "blobs", "sha256")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fresh, stale := filepath.Join(dir, tmpPrefix+"1"), filepath.Join(dir, tmpPrefix+"2")
	writeFile(t, fresh, "x")
	writeFile(t, stale, "x")
	old := time.Now().Add(-2 * leftoverAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if _, n, err := gcOrphanedBlobs(store); err != nil || n != 1 {
		t.Fatalf("removed %d, %v", n, err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("removed a file that may still be being written")
	}
}

// --- split, join, merge ----------------------------------------------------

func TestSplitJoinRoundTrip(t *testing.T) {
	store := newTestStore(t)
	for i := range 6 {
		addTestImage(t, store, fmt.Sprintf("app%d:1", i))
	}
	// A second tag on one of them.
	if err := updateIndex(store, func(ds []v1.Descriptor) ([]v1.Descriptor, error) {
		d := ds[0]
		d.Annotations = map[string]string{refAnnotationKey: "app0:latest"}
		return append(ds, d), nil
	}); err != nil {
		t.Fatal(err)
	}
	chartDir := filepath.Join(store, "helm", "repo")
	if err := os.MkdirAll(chartDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		makeTestChart(t, chartDir, fmt.Sprintf("chart%d", i), "1.0.0")
	}

	out := t.TempDir()
	cmdSplit("4000", store, out)
	discs := must[[]string](t)(filepath.Glob(filepath.Join(out, "disc-*")))
	if len(discs) < 2 {
		t.Fatalf("want several discs, got %v", discs)
	}

	// One at a time, as with a single drive, and one of them twice.
	joined := filepath.Join(t.TempDir(), "joined")
	for _, d := range append(discs, discs[0]) {
		if err := joinDiscs(joined, []string{d}); err != nil {
			t.Fatal(err)
		}
	}
	want, got := storeRefs(t, store), storeRefs(t, joined)
	if len(got) != 7 {
		t.Errorf("joined store has %d refs, want 7", len(got))
	}
	for ref, h := range want {
		if got[ref] != h {
			t.Errorf("%s: got %s, want %s", ref, got[ref], h)
		}
	}
	if rep := mustVerify(t, joined); rep.charts != 3 {
		t.Errorf("%d charts made it across, want 3", rep.charts)
	}
}

func TestSplitRefusesIncompleteImage(t *testing.T) {
	store := newTestStore(t)
	layers := layersOf(t, store, addTestImage(t, store, "a:1"))
	if err := os.Remove(blobPath(store, layers[0].Digest.Hex)); err != nil {
		t.Fatal(err)
	}
	if _, err := splitItems(store); err == nil {
		t.Error("an image missing a layer would have gone onto a disc")
	}
}

func TestBlobCopyRejectsDamage(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	h := strings.Repeat("a", 64)
	writeFile(t, filepath.Join(src, h), "not what the name says")
	if err := blobCopy(filepath.Join(src, h), filepath.Join(dst, h)); err == nil {
		t.Error("copied a blob that doesn't match its digest")
	}
	if left := must[[]os.DirEntry](t)(os.ReadDir(dst)); len(left) != 0 {
		t.Errorf("left %v behind", left)
	}
}

// An incoming image with a hole must not replace a good one.
func TestMergeSkipsIncompleteImage(t *testing.T) {
	base, inc := newTestStore(t), newTestStore(t)
	good := addTestImage(t, base, "a:1")
	bad := addTestImage(t, inc, "a:1")
	addTestImage(t, inc, "b:1")
	if err := os.Remove(blobPath(inc, layersOf(t, inc, bad)[0].Digest.Hex)); err != nil {
		t.Fatal(err)
	}

	st := mergeStats{planned: map[string]bool{}}
	baseIdx := must[ociIndexJSON](t)(readStoreIndex(base))
	if _, err := mergeStore(base, inc, baseIdx.Manifests, false, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.broken) != 1 {
		t.Errorf("broken: %v", st.broken)
	}
	refs := storeRefs(t, base)
	if refs["a:1"] != good || refs["b:1"].Hex == "" {
		t.Errorf("index: %v", refs)
	}
	mustVerify(t, base)
}

func TestConcurrentIndexUpdates(t *testing.T) {
	store := newTestStore(t)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			sum := sha256.Sum256([]byte{byte(i)})
			d := v1.Descriptor{Digest: v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(sum[:])},
				Annotations: map[string]string{refAnnotationKey: fmt.Sprintf("a:%d", i)}}
			if err := updateIndex(store, func(ds []v1.Descriptor) ([]v1.Descriptor, error) { return append(ds, d), nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(storeRefs(t, store)); n != 40 {
		t.Errorf("%d of 40 updates survived", n)
	}
}

// --- serve -----------------------------------------------------------------

func serveStore(t *testing.T, store string) string {
	t.Helper()
	srv := httptest.NewServer(newStoreRegistry(store))
	t.Cleanup(srv.Close)
	return srv.URL
}

func do(t *testing.T, method, url string, body []byte, header ...string) (*http.Response, []byte) {
	t.Helper()
	req := must[*http.Request](t)(http.NewRequest(method, url, bytes.NewReader(body)))
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp := must[*http.Response](t)(http.DefaultClient.Do(req))
	defer resp.Body.Close()
	return resp, must[[]byte](t)(io.ReadAll(resp.Body))
}

func TestServeReadsTheLiveStore(t *testing.T) {
	store := newTestStore(t)
	first := addTestImage(t, store, "team/app")
	url := serveStore(t, store)

	resp, body := do(t, "GET", url+"/v2/team/app/manifests/latest", nil)
	if resp.StatusCode != 200 || resp.Header.Get("Docker-Content-Digest") != first.String() {
		t.Fatalf("untagged ref: %s %s", resp.Status, body)
	}
	if resp, _ := do(t, "GET", url+"/v2/team/app/manifests/"+first.String(), nil); resp.StatusCode != 200 {
		t.Errorf("by digest: %s", resp.Status)
	}

	// Another process adds an image while this one serves.
	addTestImage(t, store, "registry.k8s.io/pause:3.9")
	if resp, _ := do(t, "HEAD", url+"/v2/registry.k8s.io/pause/manifests/3.9", nil); resp.StatusCode != 200 {
		t.Errorf("image added while serving: %s", resp.Status)
	}
	if _, body := do(t, "GET", url+"/v2/_catalog?n=1", nil); string(body) != `{"repositories":["registry.k8s.io/pause"]}` {
		t.Errorf("catalog: %s", body)
	}
	if _, body := do(t, "GET", url+"/v2/team/app/tags/list", nil); string(body) != `{"name":"team/app","tags":["latest"]}` {
		t.Errorf("tags: %s", body)
	}
	if _, err := removeImage(store, "team/app"); err != nil {
		t.Fatal(err)
	}
	if resp, _ := do(t, "GET", url+"/v2/team/app/manifests/latest", nil); resp.StatusCode != 404 {
		t.Errorf("removed image: %s", resp.Status)
	}

	// A layer is not a manifest.
	pause := storeRefs(t, store)["registry.k8s.io/pause:3.9"]
	l := layersOf(t, store, pause)[0]
	if resp, _ := do(t, "GET", url+"/v2/x/manifests/"+l.Digest.String(), nil); resp.StatusCode != 404 {
		t.Errorf("layer served as a manifest: %s", resp.Status)
	}
	// Clients resume with an open-ended range.
	resp, body = do(t, "GET", url+"/v2/x/blobs/"+l.Digest.String(), nil, "Range", "bytes=100-")
	if want := readFile(t, blobPath(store, l.Digest.Hex))[100:]; resp.StatusCode != 206 || !bytes.Equal(body, want) {
		t.Errorf("resume: %s, %d bytes", resp.Status, len(body))
	}
}

func TestServeUploads(t *testing.T) {
	store := newTestStore(t)
	url := serveStore(t, store)
	data := bytes.Repeat([]byte("0123456789"), 1000)
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	start := func() string {
		resp, _ := do(t, "POST", url+"/v2/a/b/blobs/uploads/", nil)
		if resp.StatusCode != 202 {
			t.Fatal(resp.Status)
		}
		return url + resp.Header.Get("Location")
	}
	want := func(what string, resp *http.Response, code int) {
		t.Helper()
		if resp.StatusCode != code {
			t.Errorf("%s: %s, want %d", what, resp.Status, code)
		}
	}

	loc := start()
	resp, _ := do(t, "PATCH", loc, data[:4000], "Content-Range", "0-3999")
	want("first chunk", resp, 202)
	resp, _ = do(t, "PATCH", loc, data[5000:], "Content-Range", "5000-9999")
	want("chunk out of order", resp, 416)
	resp, _ = do(t, "GET", loc, nil)
	if want("status", resp, 204); resp.Header.Get("Range") != "0-3999" {
		t.Errorf("range %s", resp.Header.Get("Range"))
	}
	resp, _ = do(t, "PUT", loc+"?digest="+digest, data[4000:])
	want("finish", resp, 201)
	if !bytes.Equal(readFile(t, blobPath(store, digest[7:])), data) {
		t.Error("stored blob differs")
	}
	resp, _ = do(t, "PUT", loc+"?digest="+digest, nil)
	want("finish twice", resp, 404)

	loc = start()
	resp, _ = do(t, "PUT", loc+"?digest="+digest, []byte("something else"))
	want("wrong content", resp, 400)
	resp, _ = do(t, "POST", url+"/v2/other/blobs/uploads/?mount="+digest+"&from=a/b", nil)
	want("mount", resp, 201)
	resp, _ = do(t, "POST", url+"/v2/other/blobs/uploads/?digest="+digest, data)
	want("single request", resp, 201)
	loc = start()
	resp, _ = do(t, "DELETE", loc, nil)
	want("cancel", resp, 204)

	resp, _ = do(t, "POST", url+"/v2/other/blobs/uploads/?digest=junk", data)
	want("bad digest in a single request", resp, 400)

	ghost := "sha256:" + strings.Repeat("b", 64)
	m := fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q,"size":%d},"layers":[{"digest":%q,"size":1}]}`, digest, len(data), ghost)
	resp, _ = do(t, "PUT", url+"/v2/a/b/manifests/v1", []byte(m))
	want("manifest with an unpushed layer", resp, 404)
	resp, _ = do(t, "PUT", url+"/v2/a/b/manifests/"+ghost, []byte(`{"schemaVersion":2}`))
	want("manifest under the wrong digest", resp, 400)
	resp, _ = do(t, "PUT", url+"/v2/a/b/manifests/bad%20tag", []byte(`{"schemaVersion":2}`))
	want("bad tag", resp, 400)

	if n := blobCount(t, store); n != 1 {
		t.Errorf("%d files in the store, want just the blob", n)
	}
	if n := len(storeRefs(t, store)); n != 0 {
		t.Errorf("%d index entries for refused manifests", n)
	}
}

// Two big layers of one push go up side by side.
func TestServeParallelUploads(t *testing.T) {
	store := newTestStore(t)
	url := serveStore(t, store)
	resp, _ := do(t, "POST", url+"/v2/big/blobs/uploads/", nil)
	if resp.StatusCode != 202 {
		t.Fatal(resp.Status)
	}
	slow := url + resp.Header.Get("Location")
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		req, _ := http.NewRequest("PATCH", slow, pr)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	pw.Write([]byte("still going"))

	img := must[v1.Image](t)(random.Image(1024, 2))
	ref := must[name.Reference](t)(name.ParseReference(strings.TrimPrefix(url, "http://") + "/other:v1"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := remote.Write(ref, img, remote.WithContext(ctx)); err != nil {
		t.Fatalf("a push waited for another client's upload: %v", err)
	}
}

func TestHelmRepos(t *testing.T) {
	base := t.TempDir()
	srv := httptest.NewServer(&helmRepos{base: base})
	defer srv.Close()
	if resp, _ := do(t, "GET", srv.URL+"/repo/index.yaml", nil); resp.StatusCode != 404 {
		t.Errorf("missing repo: %s", resp.Status)
	}
	dir := filepath.Join(base, "repo")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	makeTestChart(t, dir, "one", "1.0.0")
	_, first := do(t, "GET", srv.URL+"/repo/index.yaml", nil)
	_, again := do(t, "GET", srv.URL+"/repo/index.yaml", nil)
	if !bytes.Contains(first, []byte("one-1.0.0.tgz")) || !bytes.Equal(first, again) {
		t.Errorf("index: %s\nthen: %s", first, again)
	}
	makeTestChart(t, dir, "two", "1.0.0")
	if err := os.Remove(filepath.Join(dir, "one-1.0.0.tgz")); err != nil {
		t.Fatal(err)
	}
	_, idx := do(t, "GET", srv.URL+"/repo/index.yaml", nil)
	if !bytes.Contains(idx, []byte("two-1.0.0.tgz")) || bytes.Contains(idx, []byte("one-1.0.0.tgz")) {
		t.Errorf("index is out of date: %s", idx)
	}
}

// --- diff ------------------------------------------------------------------

func TestDiffChartIsNotAnImage(t *testing.T) {
	keys := map[string]bool{}
	collectFromContent([]byte("nginx:1.25\n"), keys, true)
	if coveredBy(keys, "http::r::https://example.com::nginx::1.25") {
		t.Error("the image nginx:1.25 hid the chart nginx 1.25")
	}
}

func TestFilterHaulerKeepsTheRest(t *testing.T) {
	in := `apiVersion: content.hauler.cattle.io/v1
kind: Images
metadata:
  name: mine
spec:
  images:
    # web
    - name: nginx:1
    - name: redis:7
      platform: linux/amd64
---
kind: Charts
spec:
  charts:
    - name: app
      version: 1.0.0
      repoURL: r
`
	out, total, kept, err := filterHauler([]byte(in), map[string]bool{"nginx:1": true, "app-1.0.0.tgz": true})
	if err != nil || total != 3 || kept != 1 {
		t.Fatalf("total %d, kept %d, %v", total, kept, err)
	}
	for _, want := range []string{"apiVersion: content", "name: mine", "platform: linux/amd64", "kind: Charts", "charts: []"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("lost %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "nginx") {
		t.Errorf("nginx is still there:\n%s", out)
	}
}

func TestRemoteZipNeedsFewRequests(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for i := range 3000 {
		w := must[io.Writer](t)(z.Create(fmt.Sprintf("store/blobs/sha256/%064d", i)))
		io.WriteString(w, "blob")
	}
	w := must[io.Writer](t)(z.Create("store/found-images.txt"))
	io.WriteString(w, "nginx:1\n")
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(buf.Bytes()))
	}))
	defer srv.Close()
	keys := must[map[string]bool](t)(collectBaselineKeys(srv.URL + "/b.zip"))
	if !keys["nginx:1"] {
		t.Errorf("keys: %v", keys)
	}
	if n.Load() > 4 {
		t.Errorf("%d requests for a %d byte zip", n.Load(), buf.Len())
	}
}

// --- rmi against other writers ---------------------------------------------

// A gc in another process deletes a layer after pack has fetched it and before
// the image is in the index. Pack has to notice and fetch it again.
func TestPackSurvivesConcurrentGC(t *testing.T) {
	up := newUpstream(t)
	img := must[v1.Image](t)(random.Image(256, 2))
	up.push(t, "app:v1", img)
	store := t.TempDir()
	layers := must[[]v1.Layer](t)(img.Layers())
	first := must[v1.Hash](t)(layers[0].Digest())
	second := must[v1.Hash](t)(layers[1].Digest())

	var freed atomic.Int32
	up.before = func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, second.String()) && freed.Load() == 0 {
			for range 200 { // until the first layer has landed
				if _, err := os.Stat(blobPath(store, first.Hex)); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			_, n, err := gcOrphanedBlobs(store)
			if err != nil {
				t.Error(err)
			}
			freed.Add(int32(n))
		}
	}
	if f := packRefs(t, store, up.host+"/app:v1"); len(f) > 0 {
		t.Fatal(f)
	}
	if freed.Load() == 0 {
		t.Fatal("gc removed nothing, so nothing was tested")
	}
	mustVerify(t, store)
}

func TestConcurrentMergesAndRmi(t *testing.T) {
	base := newTestStore(t)
	var wg sync.WaitGroup
	for i := range 8 {
		inc := newTestStore(t)
		addTestImage(t, inc, fmt.Sprintf("keep%d:1", i))
		addTestImage(t, base, fmt.Sprintf("drop%d:1", i))
		wg.Go(func() {
			st := mergeStats{planned: map[string]bool{}}
			if _, err := mergeStore(base, inc, nil, false, &st); err != nil {
				t.Error(err)
			}
		})
	}
	for i := range 8 {
		wg.Go(func() {
			if _, err := removeImage(base, fmt.Sprintf("drop%d:1", i)); err != nil {
				t.Error(err)
			}
			if _, _, err := gcOrphanedBlobs(base); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(storeRefs(t, base)); n != 8 {
		t.Errorf("%d images, want 8", n)
	}
	mustVerify(t, base)
}

func TestPushedContentTypeIsNormalized(t *testing.T) {
	store := newTestStore(t)
	h := addTestImage(t, store, "app:v1")
	raw := readFile(t, blobPath(store, h.Hex))
	url := serveStore(t, store)
	for _, ct := range []string{"application/vnd.docker.distribution.manifest.v2+json; charset=utf-8", "application/json", ""} {
		if resp, body := do(t, "PUT", url+"/v2/app/manifests/v2", raw, "Content-Type", ct); resp.StatusCode != 201 {
			t.Fatalf("%s %s", resp.Status, body)
		}
		for _, d := range must[ociIndexJSON](t)(readStoreIndex(store)).Manifests {
			if !isManifestType(d.MediaType) || strings.Contains(string(d.MediaType), ";") {
				t.Errorf("%q was stored as %q", ct, d.MediaType)
			}
		}
	}
}

func TestSplitReadOnlyStore(t *testing.T) {
	oldPerm := perm
	t.Cleanup(func() { perm = oldPerm })
	withHostileUmask(t)
	store := newTestStore(t)
	addTestImage(t, store, "a:1")
	if err := os.Chmod(store, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(store, 0o755) })
	out := filepath.Join(t.TempDir(), "out")
	cmdSplit("dvd", store, out)
	mustVerify(t, filepath.Join(out, "disc-001"))
}

func TestRmiDuplicateUntagged(t *testing.T) {
	store := newTestStore(t)
	h := addTestImage(t, store, "")
	if err := updateIndex(store, func(ds []v1.Descriptor) ([]v1.Descriptor, error) {
		return append(ds, ds[0]), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := removeImage(store, h.String()); err != nil {
		t.Fatal(err)
	}
	if n := len(must[ociIndexJSON](t)(readStoreIndex(store)).Manifests); n != 0 {
		t.Errorf("%d entries left", n)
	}
}
