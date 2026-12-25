package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"gopkg.in/yaml.v3"
)

// --- helm chart index ------------------------------------------------------

// ChartMeta holds the fields needed from Chart.yaml inside a .tgz.
type ChartMeta struct {
	APIVersion  string `yaml:"apiVersion"`
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
}

// HelmIndex is the Helm HTTP repo index.yaml structure.
type HelmIndex struct {
	APIVersion string                        `yaml:"apiVersion"`
	Generated  string                        `yaml:"generated"`
	Entries    map[string][]HelmChartVersion `yaml:"entries"`
}

type HelmChartVersion struct {
	APIVersion  string   `yaml:"apiVersion"`
	Name        string   `yaml:"name"`
	Version     string   `yaml:"version"`
	Description string   `yaml:"description,omitempty"`
	Digest      string   `yaml:"digest"`
	URLs        []string `yaml:"urls"`
	Created     string   `yaml:"created"`
}

// readChartYamlFromTgz extracts and parses the Chart.yaml from inside a .tgz file.
func readChartYamlFromTgz(path string) (*ChartMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	meta, _, err := readChartYaml(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return meta, nil
}

// readChartYaml parses the top-level Chart.yaml in a chart .tgz stream and
// returns its raw bytes too. Subcharts carry their own Chart.yaml one level
// deeper, under charts/.
func readChartYaml(r io.Reader) (*ChartMeta, []byte, error) {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, nil, err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		p := path.Clean(hdr.Name)
		if path.Base(p) != "Chart.yaml" || strings.Count(p, "/") != 1 {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return nil, nil, err
		}
		var meta ChartMeta
		if err := yaml.Unmarshal(raw, &meta); err != nil {
			return nil, nil, err
		}
		return &meta, raw, nil
	}
	return nil, nil, errors.New("Chart.yaml not found")
}

func sha256OfFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := copyBuffered(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// --- helm http repo --------------------------------------------------------

// helmRepoHandler serves a Helm HTTP repository from a local directory. Its
// index.yaml always reflects the .tgz files present, but each one is only read
// once.
type helmRepoHandler struct {
	dir string

	mu     sync.Mutex
	charts map[string]indexedChart // by file name
	index  []byte                  // index.yaml for charts, nil when out of date
}

// indexedChart is a chart's index.yaml entry, and the file state it is for.
type indexedChart struct {
	size  int64
	mtime time.Time
	entry *HelmChartVersion // nil if the file isn't a readable chart
}

// indexYAML returns index.yaml and how many charts it lists.
func (h *helmRepoHandler) indexYAML() ([]byte, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	files, err := os.ReadDir(h.dir)
	if err != nil {
		return nil, 0, err
	}
	charts := make(map[string]indexedChart, len(h.charts))
	var changed []string
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".tgz") || strings.HasPrefix(f.Name(), tmpPrefix) {
			continue
		}
		fi, err := os.Stat(filepath.Join(h.dir, f.Name()))
		if err != nil {
			continue // removed since the listing
		}
		c, ok := h.charts[f.Name()]
		if !ok || c.size != fi.Size() || !c.mtime.Equal(fi.ModTime()) {
			c = indexedChart{size: fi.Size(), mtime: fi.ModTime()}
			changed = append(changed, f.Name())
		}
		charts[f.Name()] = c
	}

	if h.index == nil || len(changed) > 0 || len(charts) != len(h.charts) {
		var mu sync.Mutex
		parallel(ioWorkers(h.dir), changed, func(file string) {
			entry, err := indexChart(filepath.Join(h.dir, file))
			if err != nil {
				log.Printf("skipping %s in index: %v", file, err)
			}
			mu.Lock()
			defer mu.Unlock()
			c := charts[file]
			c.entry = entry
			charts[file] = c
		})
		if h.index, err = renderHelmIndex(charts); err != nil {
			return nil, 0, err
		}
		h.charts = charts
	}

	n := 0
	for _, c := range charts {
		if c.entry != nil {
			n++
		}
	}
	return h.index, n, nil
}

// indexChart builds the index.yaml entry for one chart archive.
func indexChart(path string) (*HelmChartVersion, error) {
	meta, err := readChartYamlFromTgz(path)
	if err != nil {
		return nil, err
	}
	digest, err := sha256OfFile(path)
	if err != nil {
		return nil, err
	}
	return &HelmChartVersion{
		APIVersion:  meta.APIVersion,
		Name:        meta.Name,
		Version:     meta.Version,
		Description: meta.Description,
		Digest:      digest,
		URLs:        []string{filepath.Base(path)},
	}, nil
}

func renderHelmIndex(charts map[string]indexedChart) ([]byte, error) {
	entries := map[string][]HelmChartVersion{}
	for _, file := range slices.Sorted(maps.Keys(charts)) {
		c := charts[file]
		if c.entry == nil {
			continue
		}
		cv := *c.entry
		cv.Created = c.mtime.UTC().Format(time.RFC3339)
		entries[cv.Name] = append(entries[cv.Name], cv)
	}
	return yaml.Marshal(HelmIndex{
		APIVersion: "v1",
		Generated:  time.Now().UTC().Format(time.RFC3339),
		Entries:    entries,
	})
}

func (h *helmRepoHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	repo := filepath.Base(h.dir)
	p := strings.TrimPrefix(r.URL.Path, "/")
	if !isRead(r) {
		http.Error(w, "read only", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case p == "index.yaml":
		idx, count, err := h.indexYAML()
		if err != nil {
			log.Printf("helm index error %s: %v", h.dir, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("helm 200 GET index.yaml (%s, %d charts)", repo, count)
		w.Header().Set("Content-Type", "application/x-yaml")
		w.Write(idx)

	case strings.HasSuffix(p, ".tgz"):
		name := filepath.Base(p)
		f, err := os.Open(filepath.Join(h.dir, name))
		if err != nil {
			log.Printf("helm 404 GET %s/%s", repo, name)
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		log.Printf("helm 200 GET %s/%s", repo, name)
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, f)

	default:
		log.Printf("helm 404 GET %s", r.URL.Path)
		http.NotFound(w, r)
	}
}

// helmRepos serves each subdirectory of a store's helm/ at /<name>/, so
// clients can point a Helm repo at http://localhost:5000/<name>. Repos are
// looked up per request, so one added by pack-charts or merge works at once.
type helmRepos struct {
	base string

	mu    sync.Mutex
	repos map[string]*helmRepoHandler
}

func (h *helmRepos) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	repo, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	handler := h.repo(repo)
	if handler == nil {
		log.Printf("404 %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	http.StripPrefix("/"+repo, handler).ServeHTTP(w, r)
}

func (h *helmRepos) repo(name string) *helmRepoHandler {
	if name == "" || !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
		return nil
	}
	dir := filepath.Join(h.base, name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.repos == nil {
		h.repos = map[string]*helmRepoHandler{}
	}
	if h.repos[name] == nil {
		h.repos[name] = &helmRepoHandler{dir: dir}
	}
	return h.repos[name]
}

// --- serve -----------------------------------------------------------------

// serveAddr is localhost only. The registry has no authentication.
const serveAddr = "127.0.0.1:5000"

func cmdServe(storePath string) {
	useStore(storePath)
	reg := newStoreRegistry(storePath)
	if _, err := reg.load(); err != nil {
		log.Fatalf("failed to load store: %v", err)
	}

	helm := &helmRepos{base: filepath.Join(storePath, "helm")}
	if entries, err := os.ReadDir(helm.base); err == nil {
		for _, e := range entries {
			switch {
			case helm.repo(e.Name()) == nil:
			case e.Name() == "v2":
				log.Printf("warning: can't serve Helm repo v2 — /v2/ is the image registry")
			default:
				log.Printf("serving Helm repo %s at /%s/", e.Name(), e.Name())
			}
		}
	}

	mux := http.NewServeMux()
	mux.Handle("/v2/", reg)
	mux.Handle("/", helm)

	ln, err := net.Listen("tcp", serveAddr)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go warnIncomplete(storePath)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop() // a second signal kills it outright
		log.Printf("shutting down")
		grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if server.Shutdown(grace) != nil {
			server.Close() // cut off whoever is still transferring
		}
		reg.close()
	}()

	log.Printf("registry ready on %s — accepting docker push", serveAddr)
	if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
}

// warnIncomplete names images that clients won't be able to pull.
func warnIncomplete(storePath string) {
	idx, err := readStoreIndex(storePath)
	if err != nil {
		return
	}
	for _, t := range readTrees(storePath, idx.Manifests) {
		if err := t.problem(); err != nil {
			log.Printf("warning: %s is incomplete: %v", splitRef(t.desc), err)
		}
	}
}

// --- push to a registry ----------------------------------------------------

// pushStore writes every ref-named entry of idx to prefix/<ref>, jobs at a
// time. It returns how many landed and which refs failed. Multi-arch indexes
// go over whole, and blobs the registry already holds are skipped. With
// skipCharts, OCI charts stay behind for a Helm repo.
func pushStore(idx v1.ImageIndex, prefix string, skipCharts bool, nameOpts []name.Option, opts ...remote.Option) (int, []string, error) {
	im, err := idx.IndexManifest()
	if err != nil {
		return 0, nil, err
	}

	// One pusher shares logins and connections, and sends a layer that several
	// images of a repository have in common once.
	pusher, err := remote.NewPusher(opts...)
	if err != nil {
		return 0, nil, err
	}
	opts = append(slices.Clone(opts), remote.Reuse(pusher))

	var (
		mu     sync.Mutex
		pushed int
		failed []string
		todo   []v1.Descriptor
	)
	for _, d := range im.Manifests {
		ref := d.Annotations[refAnnotationKey]
		if ref == "" {
			log.Printf("skipping manifest with no ref annotation: %s", d.Digest)
			continue
		}
		if skipCharts && isChart(idx, d) {
			continue
		}

		todo = append(todo, d)
	}

	parallel(jobs, todo, func(d v1.Descriptor) {
		ref := d.Annotations[refAnnotationKey]
		dest := prefix + "/" + ref
		err := pushDescriptor(idx, d, dest, nameOpts, opts)

		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			log.Printf("push failed %s: %v", ref, err)
			failed = append(failed, ref)
			return
		}
		log.Printf("pushed %s → %s", ref, dest)
		pushed++
	})
	slices.Sort(failed)
	return pushed, failed, nil
}

// pushDescriptor writes the image or index d points at to dest.
func pushDescriptor(idx v1.ImageIndex, d v1.Descriptor, dest string, nameOpts []name.Option, opts []remote.Option) error {
	destRef, err := name.ParseReference(dest, nameOpts...)
	if err != nil {
		return err
	}
	switch d.MediaType {
	case types.OCIImageIndex, types.DockerManifestList:
		child, err := idx.ImageIndex(d.Digest)
		if err != nil {
			return err
		}
		return remote.WriteIndex(destRef, child, opts...)
	default:
		img, err := idx.Image(d.Digest)
		if err != nil {
			return err
		}
		return remote.Write(destRef, img, opts...)
	}
}

// cmdPush copies every image in the store to a remote registry. A ref that
// serve exposes as localhost:5000/<ref> lands at <prefix>/<ref>, so
// artifactory.company.org/dev-docker turns nginx:alpine into
// artifactory.company.org/dev-docker/nginx:alpine.
//
// With helmRepo set, every chart goes there too, and OCI charts stay out of
// the image push.
func cmdPush(prefix, helmRepo, storePath string, dryRun bool) {
	var nameOpts []name.Option
	if strings.HasPrefix(prefix, "http://") {
		nameOpts = append(nameOpts, name.Insecure)
	}
	prefix = strings.TrimPrefix(prefix, "http://")
	prefix = strings.TrimPrefix(prefix, "https://")
	prefix = strings.TrimSuffix(prefix, "/")
	if _, err := name.NewRepository(prefix, nameOpts...); err != nil {
		log.Fatalf("bad registry prefix %q: %v", prefix, err)
	}

	var target *chartTarget
	if helmRepo != "" {
		var err error
		if target, err = parseChartTarget(helmRepo); err != nil {
			log.Fatal(err)
		}
	}

	idx, err := layout.ImageIndexFromPath(storePath)
	if err != nil {
		log.Fatalf("failed to load store: %v", err)
	}

	var charts []storeChart
	var problems []string
	if target != nil {
		charts, problems = collectCharts(storePath, idx)
	}

	if dryRun {
		im, err := idx.IndexManifest()
		if err != nil {
			log.Fatal(err)
		}
		for _, d := range im.Manifests {
			ref := d.Annotations[refAnnotationKey]
			if ref == "" || target != nil && isChart(idx, d) {
				continue
			}
			fmt.Printf("  %s → %s/%s\n", ref, prefix, ref)
		}
		for _, c := range charts {
			fmt.Printf("  %s → %s\n", c.source, target.dest(c))
		}
		for _, p := range problems {
			fmt.Printf("  ! %s\n", p)
		}
		return
	}

	pushed, failed, err := pushStore(idx, prefix, target != nil, nameOpts, makeRemoteAuthOption())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\npushed %d image(s) to %s\n", pushed, prefix)

	if target != nil {
		pushed, existed, chartFailed := pushCharts(charts, target)
		fmt.Printf("pushed %d chart(s) to %s, %d already there\n", pushed, target, existed)
		failed = append(failed, problems...)
		failed = append(failed, chartFailed...)
	}

	if len(failed) > 0 {
		fmt.Printf("failed %d:\n", len(failed))
		for _, f := range failed {
			fmt.Printf("  %s\n", f)
		}
		os.Exit(1)
	}
}

// --- push charts -----------------------------------------------------------

// Media types of a Helm chart stored as an OCI artifact, as `helm push`
// writes one.
const (
	helmConfigMediaType types.MediaType = "application/vnd.cncf.helm.config.v1+json"
	helmChartMediaType  types.MediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
)

// storeChart is one chart in the store, from a .tgz under helm/ or an OCI
// chart in index.json.
type storeChart struct {
	name, version string
	source        string // store path or ref, for messages
	tgz           []byte
	chartYAML     []byte
	img           v1.Image // the OCI artifact as packed; nil for a helm/ chart
}

func (c storeChart) file() string { return c.name + "-" + c.version + ".tgz" }

func (c storeChart) sha256() string {
	sum := sha256.Sum256(c.tgz)
	return hex.EncodeToString(sum[:])
}

func newStoreChart(source string, tgz []byte) (storeChart, error) {
	meta, raw, err := readChartYaml(bytes.NewReader(tgz))
	if err != nil {
		return storeChart{}, err
	}
	if meta.Name == "" || meta.Version == "" {
		return storeChart{}, errors.New("Chart.yaml has no name or version")
	}
	return storeChart{name: meta.Name, version: meta.Version, source: source, tgz: tgz, chartYAML: raw}, nil
}

// isChart reports whether d is a Helm chart stored as an OCI artifact.
func isChart(idx v1.ImageIndex, d v1.Descriptor) bool {
	if d.MediaType == types.OCIImageIndex || d.MediaType == types.DockerManifestList {
		return false
	}
	img, err := idx.Image(d.Digest)
	if err != nil {
		return false
	}
	m, err := img.Manifest()
	return err == nil && m.Config.MediaType == helmConfigMediaType
}

// chartLayer returns the chart .tgz layer of a Helm OCI artifact.
func chartLayer(img v1.Image) (v1.Layer, error) {
	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}
	for _, l := range m.Layers {
		if l.MediaType == helmChartMediaType {
			return img.LayerByDigest(l.Digest)
		}
	}
	return nil, errors.New("no chart layer")
}

func ociStoreChart(idx v1.ImageIndex, d v1.Descriptor, ref string) (storeChart, error) {
	img, err := idx.Image(d.Digest)
	if err != nil {
		return storeChart{}, err
	}
	layer, err := chartLayer(img)
	if err != nil {
		return storeChart{}, err
	}
	rc, err := layer.Compressed()
	if err != nil {
		return storeChart{}, err
	}
	defer rc.Close()
	tgz, err := io.ReadAll(rc)
	if err != nil {
		return storeChart{}, err
	}
	c, err := newStoreChart(ref, tgz)
	c.img = img
	return c, err
}

// collectCharts gathers every chart in the store, one per name and version.
// Charts it can't read come back as problems. So does a name and version that
// two sources carry with different content, since one Helm repo can only hold
// one of them. Problem charts aren't pushed.
func collectCharts(storePath string, idx v1.ImageIndex) ([]storeChart, []string) {
	var all []storeChart
	var problems []string

	files, _ := filepath.Glob(filepath.Join(storePath, "helm", "*", "*.tgz"))
	for _, f := range files {
		source, _ := filepath.Rel(storePath, f)
		tgz, err := os.ReadFile(f)
		if err == nil {
			var c storeChart
			if c, err = newStoreChart(source, tgz); err == nil {
				all = append(all, c)
				continue
			}
		}
		problems = append(problems, fmt.Sprintf("%s: %v", source, err))
	}

	im, err := idx.IndexManifest()
	if err != nil {
		return nil, append(problems, fmt.Sprintf("index.json: %v", err))
	}
	for _, d := range im.Manifests {
		ref := d.Annotations[refAnnotationKey]
		if ref == "" || !isChart(idx, d) {
			continue
		}
		c, err := ociStoreChart(idx, d, ref)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", ref, err))
			continue
		}
		all = append(all, c)
	}

	byFile := map[string][]storeChart{}
	for _, c := range all {
		byFile[c.file()] = append(byFile[c.file()], c)
	}
	var charts []storeChart
	for file, cs := range byFile {
		var sources []string
		same := true
		for _, c := range cs {
			sources = append(sources, c.source)
			same = same && bytes.Equal(c.tgz, cs[0].tgz)
		}
		if !same {
			problems = append(problems, fmt.Sprintf("%s differs between %s", file, strings.Join(sources, " and ")))
			continue
		}
		charts = append(charts, cs[0])
	}

	slices.SortFunc(charts, func(a, b storeChart) int { return strings.Compare(a.file(), b.file()) })
	slices.Sort(problems)
	return charts, problems
}

// chartTarget is where push --helm sends charts. A classic Helm repo takes
// each .tgz over HTTP at <deploy>/<name>-<version>.tgz. A Helm OCI repo takes
// each chart as an artifact at <oci>/<name>:<version>. Both are flat.
type chartTarget struct {
	deploy     *url.URL
	user, pass string
	client     *http.Client

	oci        string
	nameOpts   []name.Option
	remoteOpts []remote.Option
}

// parseChartTarget reads a --helm URL. oci:// means a Helm OCI repo and
// http(s):// a classic one. Artifactory serves a classic repo to clients at
// /api/helm/<repo> but takes deploys at /<repo>, so either form works.
func parseChartTarget(raw string) (*chartTarget, error) {
	if rest, ok := strings.CutPrefix(raw, "oci://"); ok {
		prefix := strings.TrimSuffix(rest, "/")
		if _, err := name.NewRepository(prefix); err != nil {
			return nil, fmt.Errorf("bad Helm OCI repo %q: %v", raw, err)
		}
		return &chartTarget{oci: prefix, remoteOpts: []remote.Option{makeRemoteAuthOption()}}, nil
	}

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("bad Helm repo URL: want https://... for a classic repo or oci://... for an OCI one")
	}
	u.Path = strings.Replace(strings.TrimSuffix(u.Path, "/"), "/api/helm/", "/", 1)
	u.RawPath = ""
	user, pass := credsFor(u)
	u.User = nil
	return &chartTarget{deploy: u, user: user, pass: pass, client: makeHTTPClient()}, nil
}

func (t *chartTarget) String() string {
	if t.deploy != nil {
		return redactURL(t.deploy)
	}
	return "oci://" + t.oci
}

func (t *chartTarget) dest(c storeChart) string {
	if t.deploy != nil {
		return redactURL(t.deploy.JoinPath(c.file()))
	}
	return t.oci + "/" + c.name + ":" + ociTag(c.version)
}

// ociTag turns a chart version into a tag. Tags can't hold "+", so Helm
// writes semver build metadata with "_" instead.
func ociTag(version string) string { return strings.ReplaceAll(version, "+", "_") }

// push sends c to the target. It reports existed when the target already
// holds the same chart, and fails rather than overwrite a different one.
func (t *chartTarget) push(c storeChart) (existed bool, err error) {
	if t.deploy != nil {
		return t.pushHTTP(c)
	}
	return t.pushOCI(c)
}

func (t *chartTarget) pushHTTP(c storeChart) (bool, error) {
	u := t.deploy.JoinPath(c.file())
	sum256 := c.sha256()
	sha1Sum := sha1.Sum(c.tgz)
	sum1 := hex.EncodeToString(sha1Sum[:])

	head, err := http.NewRequest(http.MethodHead, u.String(), nil)
	if err != nil {
		return false, err
	}
	setAuth(head, t.user, t.pass)
	resp, err := t.client.Do(head)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		same, known := sameChecksum(resp.Header, sum256, sum1)
		if !known {
			if same, err = t.sameContent(u, sum256); err != nil {
				return false, err
			}
		}
		if same {
			return true, nil
		}
		return false, errors.New("the repo already holds a different archive under this name")
	case http.StatusNotFound:
	default:
		return false, httpStatusError("HEAD", u, resp)
	}

	put, err := http.NewRequest(http.MethodPut, u.String(), bytes.NewReader(c.tgz))
	if err != nil {
		return false, err
	}
	setAuth(put, t.user, t.pass)

	// Artifactory checks the upload against these and rejects a mismatch.
	put.Header.Set("X-Checksum-Sha256", sum256)
	put.Header.Set("X-Checksum-Sha1", sum1)

	resp, err = t.client.Do(put)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return false, httpStatusError("PUT", u, resp)
	}
	return false, nil
}

// sameChecksum compares Artifactory's checksum headers with ours, using the
// strongest one it sent. known is false when it sent none.
func sameChecksum(h http.Header, sum256, sum1 string) (same, known bool) {
	if got := h.Get("X-Checksum-Sha256"); got != "" {
		return strings.EqualFold(got, sum256), true
	}
	if got := h.Get("X-Checksum-Sha1"); got != "" {
		return strings.EqualFold(got, sum1), true
	}
	return false, false
}

// sameContent downloads u to compare it, for repos other than Artifactory,
// which don't send checksums.
func (t *chartTarget) sameContent(u *url.URL, sum256 string) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	setAuth(req, t.user, t.pass)
	resp, err := t.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, httpStatusError("GET", u, resp)
	}
	h := sha256.New()
	if _, err := copyBuffered(h, resp.Body); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sum256, nil
}

func httpStatusError(method string, u *url.URL, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := fmt.Sprintf("%s %s: %s", method, redactURL(u), resp.Status)
	if b := strings.TrimSpace(string(body)); b != "" {
		msg += ": " + b
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		msg += " (set GAPPY_USER and GAPPY_PASS)"
	}
	return errors.New(msg)
}

func (t *chartTarget) pushOCI(c storeChart) (bool, error) {
	ref, err := name.ParseReference(t.dest(c), t.nameOpts...)
	if err != nil {
		return false, err
	}

	var terr *transport.Error
	existing, err := remote.Image(ref, t.remoteOpts...)
	switch {
	case err == nil:
		layer, err := chartLayer(existing)
		if err != nil {
			return false, err
		}
		d, err := layer.Digest()
		if err != nil {
			return false, err
		}
		if d.Hex == c.sha256() {
			return true, nil
		}
		return false, errors.New("the repo already holds a different chart under this tag")
	case errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound:
	default:
		return false, err
	}

	img := c.img
	if img == nil {
		if img, err = chartArtifact(c); err != nil {
			return false, err
		}
	}
	return false, remote.Write(ref, img, t.remoteOpts...)
}

// chartArtifact wraps a chart .tgz as a Helm OCI artifact, laid out the way
// `helm push` writes one. The config is Chart.yaml as JSON.
func chartArtifact(c storeChart) (v1.Image, error) {
	var meta map[string]any
	if err := yaml.Unmarshal(c.chartYAML, &meta); err != nil {
		return nil, err
	}
	config, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	configDigest, configSize, err := v1.SHA256(bytes.NewReader(config))
	if err != nil {
		return nil, err
	}
	layer := static.NewLayer(c.tgz, helmChartMediaType)
	layerDigest, err := layer.Digest()
	if err != nil {
		return nil, err
	}
	manifest, err := json.Marshal(v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Config:        v1.Descriptor{MediaType: helmConfigMediaType, Size: configSize, Digest: configDigest},
		Layers:        []v1.Descriptor{{MediaType: helmChartMediaType, Size: int64(len(c.tgz)), Digest: layerDigest}},
	})
	if err != nil {
		return nil, err
	}
	return partial.CompressedToImage(&chartImage{config: config, manifest: manifest, layer: layer})
}

// chartImage is the minimal image core partial needs to make a v1.Image.
type chartImage struct {
	config, manifest []byte
	layer            v1.Layer
}

func (i *chartImage) MediaType() (types.MediaType, error) { return types.OCIManifestSchema1, nil }
func (i *chartImage) RawConfigFile() ([]byte, error)      { return i.config, nil }
func (i *chartImage) RawManifest() ([]byte, error)        { return i.manifest, nil }

func (i *chartImage) LayerByDigest(h v1.Hash) (partial.CompressedLayer, error) {
	if d, err := i.layer.Digest(); err == nil && d == h {
		return i.layer, nil
	}
	return nil, fmt.Errorf("chart artifact has no layer %s", h)
}

// pushCharts sends each chart to t, jobs at a time. It returns how many went
// up, how many t already held, and which charts failed and why.
func pushCharts(charts []storeChart, t *chartTarget) (int, int, []string) {
	var (
		mu              sync.Mutex
		pushed, existed int
		failed          []string
	)
	parallel(jobs, charts, func(c storeChart) {
		had, err := t.push(c)

		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil:
			log.Printf("push failed %s: %v", c.file(), err)
			failed = append(failed, fmt.Sprintf("%s: %v", c.file(), err))
		case had:
			log.Printf("up-to-date, skipping %s", c.file())
			existed++
		default:
			log.Printf("pushed %s → %s", c.source, t.dest(c))
			pushed++
		}
	})
	slices.Sort(failed)
	return pushed, existed, failed
}
