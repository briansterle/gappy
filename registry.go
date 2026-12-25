package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// --- registry --------------------------------------------------------------

// storeRegistry serves an OCI layout as a container registry, and writes
// pushes into it. The store on disk is the only state: nothing is loaded up
// front, and images that pack, merge or rmi change show up without a restart.
//
// Blobs and digests are looked up store-wide rather than per repository. The
// layout doesn't record which repository a blob came from.
type storeRegistry struct {
	dir string

	mu    sync.Mutex
	index os.FileInfo // index.json as last read
	repos map[string]map[string]v1.Descriptor

	upMu    sync.Mutex
	uploads map[string]*upload
}

func newStoreRegistry(storeDir string) *storeRegistry {
	return &storeRegistry{dir: storeDir, uploads: map[string]*upload{}}
}

// refHost stands in for the registry host when a store ref is parsed the way
// a client would type it.
const refHost = "localhost:5000/"

// splitStoreRef resolves an index.json ref name to the repository and tag it
// is served under. nginx is nginx:latest. A ref with a digest has no tag.
func splitStoreRef(ref string) (repo, tag string, err error) {
	parsed, err := name.ParseReference(refHost + ref)
	if err != nil {
		return "", "", err
	}
	if t, ok := parsed.(name.Tag); ok {
		tag = t.TagStr()
	}
	return parsed.Context().RepositoryStr(), tag, nil
}

// load returns every repository and its tags, re-reading index.json if it has
// changed. If that fails it keeps serving what it had.
func (s *storeRegistry) load() (map[string]map[string]v1.Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fi, err := os.Stat(filepath.Join(s.dir, "index.json"))
	if err == nil && s.index != nil && os.SameFile(fi, s.index) &&
		fi.ModTime().Equal(s.index.ModTime()) && fi.Size() == s.index.Size() {
		return s.repos, nil
	}
	var idx ociIndexJSON
	if err == nil {
		idx, err = readStoreIndex(s.dir)
	}
	if err != nil {
		if s.repos != nil {
			log.Printf("warning: still serving the previous index: %v", err)
			return s.repos, nil
		}
		return nil, err
	}

	repos := map[string]map[string]v1.Descriptor{}
	for _, d := range idx.Manifests {
		ref := d.Annotations[refAnnotationKey]
		if ref == "" {
			log.Printf("no ref name on %s — served by digest only", d.Digest)
			continue
		}
		repo, tag, err := splitStoreRef(ref)
		if err != nil {
			log.Printf("can't serve %s: %v", ref, err)
			continue
		}
		if repos[repo] == nil {
			repos[repo] = map[string]v1.Descriptor{}
		}
		if tag != "" {
			repos[repo][tag] = d
		}
	}
	s.repos, s.index = repos, fi
	return repos, nil
}

// regError is an error in the form registry clients expect.
type regError struct {
	status        int
	code, message string
}

func (e *regError) Error() string { return e.message }

func internalError(err error) *regError {
	return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
}

func (s *storeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	err := s.route(w, r)
	if err == nil {
		log.Printf("%s %s", r.Method, r.URL.Path)
		return
	}
	var re *regError
	if !errors.As(err, &re) {
		re = internalError(err)
	}
	log.Printf("%s %s %d %s %s", r.Method, r.URL.Path, re.status, re.code, re.message)
	body, _ := json.Marshal(map[string]any{
		"errors": []map[string]string{{"code": re.code, "message": re.message}},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(re.status)
	w.Write(body)
}

// route dispatches on the path. Repository names contain slashes, so the
// fixed parts are matched from the right.
func (s *storeRegistry) route(w http.ResponseWriter, r *http.Request) error {
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v2"), "/")
	switch p {
	case "":
		return writeJSON(w, struct{}{})
	case "_catalog":
		return s.serveCatalog(w, r)
	}
	if repo, ok := strings.CutSuffix(p, "/tags/list"); ok {
		return s.serveTags(w, r, repo)
	}

	elem := strings.Split(strings.TrimSuffix(p, "/"), "/")
	n := len(elem)
	join := func(e []string) string { return strings.Join(e, "/") }
	switch {
	case n >= 3 && elem[n-2] == "uploads" && elem[n-3] == "blobs":
		return s.serveUpload(w, r, join(elem[:n-3]), elem[n-1])
	case n >= 3 && elem[n-1] == "uploads" && elem[n-2] == "blobs":
		return s.startUpload(w, r, join(elem[:n-2]))
	case n >= 3 && elem[n-2] == "blobs":
		return s.serveBlob(w, r, elem[n-1])
	case n >= 3 && elem[n-2] == "manifests":
		return s.serveManifest(w, r, join(elem[:n-2]), elem[n-1])
	}
	return &regError{http.StatusNotFound, "UNSUPPORTED", "no such endpoint"}
}

func writeJSON(w http.ResponseWriter, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
	return nil
}

func methodNotAllowed(r *http.Request) error {
	return &regError{http.StatusMethodNotAllowed, "UNSUPPORTED", r.Method + " is not supported here"}
}

func isRead(r *http.Request) bool { return r.Method == http.MethodGet || r.Method == http.MethodHead }

// --- listings --------------------------------------------------------------

// page applies the n and last query parameters to a sorted list, and links to
// the next page when there is more.
func page(w http.ResponseWriter, r *http.Request, items []string) ([]string, error) {
	q := r.URL.Query()
	if last := q.Get("last"); last != "" {
		i, found := slices.BinarySearch(items, last)
		if found {
			i++
		}
		items = items[i:]
	}
	if ns := q.Get("n"); ns != "" {
		n, err := strconv.Atoi(ns)
		if err != nil || n < 0 {
			return nil, &regError{http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "bad n"}
		}
		if n < len(items) {
			items = items[:n]
			if n > 0 {
				next := url.Values{"n": {ns}, "last": {items[n-1]}}
				w.Header().Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, r.URL.Path, next.Encode()))
			}
		}
	}
	return items, nil
}

func (s *storeRegistry) serveCatalog(w http.ResponseWriter, r *http.Request) error {
	if !isRead(r) {
		return methodNotAllowed(r)
	}
	repos, err := s.load()
	if err != nil {
		return err
	}
	list, err := page(w, r, slices.Sorted(maps.Keys(repos)))
	if err != nil {
		return err
	}
	return writeJSON(w, map[string]any{"repositories": append([]string{}, list...)})
}

func (s *storeRegistry) serveTags(w http.ResponseWriter, r *http.Request, repo string) error {
	if !isRead(r) {
		return methodNotAllowed(r)
	}
	repos, err := s.load()
	if err != nil {
		return err
	}
	tags, ok := repos[repo]
	if !ok {
		return &regError{http.StatusNotFound, "NAME_UNKNOWN", "unknown repository " + repo}
	}
	list, err := page(w, r, slices.Sorted(maps.Keys(tags)))
	if err != nil {
		return err
	}
	return writeJSON(w, map[string]any{"name": repo, "tags": append([]string{}, list...)})
}

// --- manifests -------------------------------------------------------------

func (s *storeRegistry) serveManifest(w http.ResponseWriter, r *http.Request, repo, ref string) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return s.getManifest(w, r, repo, ref)
	case http.MethodPut:
		return s.putManifest(w, r, repo, ref)
	case http.MethodDelete:
		return &regError{http.StatusMethodNotAllowed, "UNSUPPORTED", "use gappy rmi to remove an image from the store"}
	}
	return methodNotAllowed(r)
}

func (s *storeRegistry) getManifest(w http.ResponseWriter, r *http.Request, repo, ref string) error {
	unknown := &regError{http.StatusNotFound, "MANIFEST_UNKNOWN", "unknown manifest " + repo + ":" + ref}

	var d v1.Descriptor
	if h, err := v1.NewHash(ref); err == nil {
		d.Digest = h
	} else {
		repos, err := s.load()
		if err != nil {
			return err
		}
		var ok bool
		if d, ok = repos[repo][ref]; !ok {
			return unknown
		}
	}
	if d.Digest.Algorithm != "sha256" {
		return unknown
	}

	raw, err := readManifestBlob(s.dir, d.Digest.Hex)
	if errors.Is(err, os.ErrNotExist) {
		return unknown
	}
	if err != nil {
		return err
	}
	doc, err := parseManifest(raw)
	if err != nil || doc.SchemaVersion == 0 {
		return unknown // a config or layer, not a manifest
	}
	mt := d.MediaType
	if !isManifestType(mt) {
		mt = manifestType(doc, string(mt))
	}

	w.Header().Set("Content-Type", string(mt))
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.Header().Set("Docker-Content-Digest", d.Digest.String())
	w.Header().Set("ETag", `"`+d.Digest.String()+`"`)
	if r.Method == http.MethodGet {
		w.Write(raw)
	}
	return nil
}

// putManifest stores a pushed manifest. A tag also gets an index.json entry. A
// manifest pushed by digest is a child of an index still to come, which will
// refer to it.
func (s *storeRegistry) putManifest(w http.ResponseWriter, r *http.Request, repo, ref string) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxManifestBytes))
	if err != nil {
		return &regError{http.StatusBadRequest, "MANIFEST_INVALID", "read manifest: " + err.Error()}
	}
	doc, err := parseManifest(raw)
	if err != nil {
		return &regError{http.StatusBadRequest, "MANIFEST_INVALID", err.Error()}
	}
	digest, size, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		return err
	}

	byDigest := false
	if h, err := v1.NewHash(ref); err == nil {
		byDigest = true
		if h != digest {
			return &regError{http.StatusBadRequest, "DIGEST_INVALID", "manifest content is " + digest.String()}
		}
	} else if _, err := name.NewTag(refHost + repo + ":" + ref); err != nil {
		return &regError{http.StatusBadRequest, "NAME_INVALID", err.Error()}
	}
	if _, err := name.NewRepository(refHost + repo); err != nil {
		return &regError{http.StatusBadRequest, "NAME_INVALID", err.Error()}
	}

	// Refuse an image that would be incomplete, while the client can still act.
	for _, d := range append(doc.blobs(), doc.Manifests...) {
		if !hasBlob(s.dir, d) && !isForeign(d) {
			return &regError{http.StatusNotFound, "MANIFEST_BLOB_UNKNOWN", d.Digest.String() + " has not been pushed"}
		}
	}

	if _, err := readManifestBlob(s.dir, digest.Hex); err != nil {
		if err := writeAtomic(blobPath(s.dir, digest.Hex), bytes.NewReader(raw), nil); err != nil {
			return err
		}
	}
	if !byDigest {
		mt := manifestType(doc, r.Header.Get("Content-Type"))
		if err := s.tag(repo, ref, v1.Descriptor{MediaType: mt, Size: size, Digest: digest}); err != nil {
			if errors.Is(err, errBlobsGone) {
				return &regError{http.StatusNotFound, "MANIFEST_BLOB_UNKNOWN", err.Error()} // push again
			}
			return fmt.Errorf("save %s:%s: %w", repo, ref, err)
		}
		log.Printf("persisted pushed %s:%s into store", repo, ref)
	}

	w.Header().Set("Location", "/v2/"+repo+"/manifests/"+digest.String())
	w.Header().Set("Docker-Content-Digest", digest.String())
	w.WriteHeader(http.StatusCreated)
	return nil
}

// tag points repo:tag at d in index.json. Any entry served under that name is
// replaced, however its ref is spelled.
func (s *storeRegistry) tag(repo, tag string, d v1.Descriptor) error {
	d.Annotations = map[string]string{refAnnotationKey: repo + ":" + tag}
	return updateIndex(s.dir, func(descs []v1.Descriptor) ([]v1.Descriptor, error) {
		if !readTree(s.dir, d).complete() {
			return nil, errBlobsGone
		}
		descs = slices.DeleteFunc(descs, func(old v1.Descriptor) bool {
			r, t, err := splitStoreRef(old.Annotations[refAnnotationKey])
			return err == nil && r == repo && t == tag
		})
		return append(descs, d), nil
	})
}

// --- blobs -----------------------------------------------------------------

func (s *storeRegistry) serveBlob(w http.ResponseWriter, r *http.Request, digest string) error {
	if !isRead(r) {
		return methodNotAllowed(r)
	}
	h, err := v1.NewHash(digest)
	if err != nil {
		return &regError{http.StatusBadRequest, "DIGEST_INVALID", err.Error()}
	}
	unknown := &regError{http.StatusNotFound, "BLOB_UNKNOWN", "unknown blob " + digest}
	if h.Algorithm != "sha256" {
		return unknown
	}
	f, err := os.Open(blobPath(s.dir, h.Hex))
	if errors.Is(err, os.ErrNotExist) {
		return unknown
	}
	if err != nil {
		return err
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", h.String())
	w.Header().Set("ETag", `"`+h.String()+`"`)
	// ServeContent handles ranges, so clients can resume, and uses sendfile.
	http.ServeContent(w, r, "", time.Time{}, f)
	return nil
}

// --- uploads ---------------------------------------------------------------

// uploadIdle is how long an upload may sit untouched before it is dropped.
const uploadIdle = time.Hour

// upload is one blob on its way in. It streams to a temp file in the store and
// is hashed as it goes, so its size doesn't matter.
type upload struct {
	mu   sync.Mutex
	f    *os.File
	h    hash.Hash
	size int64
	used time.Time
	done bool
}

func (s *storeRegistry) startUpload(w http.ResponseWriter, r *http.Request, repo string) error {
	if r.Method != http.MethodPost {
		return methodNotAllowed(r)
	}
	if _, err := name.NewRepository(refHost + repo); err != nil {
		return &regError{http.StatusBadRequest, "NAME_INVALID", err.Error()}
	}
	s.dropIdle()

	// The store is shared by all repositories, so any blob in it can be mounted.
	if h, err := v1.NewHash(r.URL.Query().Get("mount")); err == nil && h.Algorithm == "sha256" {
		if _, err := os.Stat(blobPath(s.dir, h.Hex)); err == nil {
			return blobCreated(w, repo, h)
		}
	}

	whole := r.URL.Query().Get("digest") != ""
	if whole {
		if _, err := uploadDigest(r); err != nil {
			return err
		}
	}

	dir := filepath.Join(s.dir, "blobs", "sha256")
	if err := perm.mkdirAll(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	u := &upload{f: f, h: sha256.New(), used: time.Now()}
	id := fmt.Sprintf("%016x%016x", rand.Uint64(), rand.Uint64())
	s.upMu.Lock()
	s.uploads[id] = u
	s.upMu.Unlock()

	if whole {
		// The client never learns the id, so it can't pick this up again.
		defer s.drop(id, u)
		return s.finishUpload(w, r, repo, id, u)
	}
	uploadStatus(w, repo, id, 0)
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (s *storeRegistry) serveUpload(w http.ResponseWriter, r *http.Request, repo, id string) error {
	s.upMu.Lock()
	u := s.uploads[id]
	s.upMu.Unlock()
	if u == nil {
		return &regError{http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "unknown upload"}
	}

	switch r.Method {
	case http.MethodPatch:
		u.mu.Lock()
		defer u.mu.Unlock()
		if err := u.append(w, r, repo, id); err != nil {
			return err
		}
		uploadStatus(w, repo, id, u.size)
		w.WriteHeader(http.StatusAccepted)
		return nil
	case http.MethodPut:
		return s.finishUpload(w, r, repo, id, u)
	case http.MethodGet:
		u.mu.Lock()
		defer u.mu.Unlock()
		uploadStatus(w, repo, id, u.size)
		w.WriteHeader(http.StatusNoContent)
		return nil
	case http.MethodDelete:
		s.drop(id, u)
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed(r)
}

// append adds the request body to the upload. When the connection breaks, what
// arrived is kept and the client can carry on from there.
func (u *upload) append(w http.ResponseWriter, r *http.Request, repo, id string) error {
	if u.done {
		return &regError{http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "unknown upload"}
	}
	if cr := r.Header.Get("Content-Range"); cr != "" {
		start, _, _ := strings.Cut(strings.TrimPrefix(cr, "bytes "), "-")
		if n, err := strconv.ParseInt(start, 10, 64); err != nil || n != u.size {
			uploadStatus(w, repo, id, u.size)
			return &regError{http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID",
				fmt.Sprintf("chunk %s doesn't follow the %d bytes received", cr, u.size)}
		}
	}
	u.used = time.Now()
	_, err := copyBuffered(u, r.Body)
	u.used = time.Now()
	return err
}

// Write keeps the file, the hash and the size in step, even if the disk fills.
func (u *upload) Write(p []byte) (int, error) {
	n, err := u.f.Write(p)
	u.h.Write(p[:n])
	u.size += int64(n)
	return n, err
}

// uploadDigest reads the digest that ends an upload.
func uploadDigest(r *http.Request) (v1.Hash, error) {
	h, err := v1.NewHash(r.URL.Query().Get("digest"))
	if err != nil || h.Algorithm != "sha256" {
		return h, &regError{http.StatusBadRequest, "DIGEST_INVALID", "need a sha256 digest"}
	}
	return h, nil
}

func (s *storeRegistry) finishUpload(w http.ResponseWriter, r *http.Request, repo, id string, u *upload) error {
	want, err := uploadDigest(r)
	if err != nil {
		return err
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.append(w, r, repo, id); err != nil {
		return err
	}
	// From here the upload is over, whether or not the blob is good.
	defer s.forget(id, u)

	if got := hex.EncodeToString(u.h.Sum(nil)); got != want.Hex {
		return &regError{http.StatusBadRequest, "DIGEST_INVALID", "content is sha256:" + got}
	}
	if err := u.f.Close(); err != nil {
		return err
	}
	perm.chmodFile(u.f.Name())
	if err := os.Rename(u.f.Name(), blobPath(s.dir, want.Hex)); err != nil {
		return err
	}
	return blobCreated(w, repo, want)
}

// forget ends an upload and removes its temp file, if that is still there.
// The caller holds u.mu.
func (s *storeRegistry) forget(id string, u *upload) {
	u.done = true
	u.f.Close()
	os.Remove(u.f.Name())
	s.upMu.Lock()
	delete(s.uploads, id)
	s.upMu.Unlock()
}

func (s *storeRegistry) drop(id string, u *upload) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.done {
		s.forget(id, u)
	}
}

// dropIdle clears uploads whose client went away.
func (s *storeRegistry) dropIdle() {
	s.upMu.Lock()
	all := maps.Clone(s.uploads)
	s.upMu.Unlock()
	for id, u := range all {
		if !u.mu.TryLock() {
			continue // in use
		}
		if !u.done && time.Since(u.used) > uploadIdle {
			s.forget(id, u)
		}
		u.mu.Unlock()
	}
}

// close removes the temp files of unfinished uploads at shutdown.
func (s *storeRegistry) close() {
	s.upMu.Lock()
	defer s.upMu.Unlock()
	for _, u := range s.uploads {
		u.f.Close()
		os.Remove(u.f.Name())
	}
}

func uploadStatus(w http.ResponseWriter, repo, id string, size int64) {
	w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
	w.Header().Set("Docker-Upload-UUID", id)
	w.Header().Set("Range", fmt.Sprintf("0-%d", max(size-1, 0)))
}

func blobCreated(w http.ResponseWriter, repo string, h v1.Hash) error {
	w.Header().Set("Location", "/v2/"+repo+"/blobs/"+h.String())
	w.Header().Set("Docker-Content-Digest", h.String())
	w.WriteHeader(http.StatusCreated)
	return nil
}
