package main

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"gopkg.in/yaml.v3"
)

// --- manifests and refs ----------------------------------------------------

// HaulerImage and HaulerChart are named rather than inlined into the manifest
// structs so a filtered copy of Spec.Images or Spec.Charts can be built without
// restating the field tags — gappy diff rewrites both.
type HaulerImage struct {
	Name    string `yaml:"name"`
	Rewrite string `yaml:"rewrite"`
}

type HaulerChart struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
	RepoURL string `yaml:"repoURL"`
}

type HaulerManifest struct {
	Spec struct {
		Images []HaulerImage `yaml:"images"`
	} `yaml:"spec"`
}

type HaulerChartManifest struct {
	Kind string `yaml:"kind"`
	Spec struct {
		Charts []HaulerChart `yaml:"charts"`
	} `yaml:"spec"`
}

type ImageRef struct {
	Source  string
	Rewrite string
}

// ChartRef is a parsed entry from found-charts.txt.
type ChartRef struct {
	Type     string // "oci", "http", "local"
	RepoName string
	RepoURL  string
	Name     string
	Version  string
	OciRef   string
	FilePath string
}

type HelmRepositoriesFile struct {
	Repositories []HelmRepository `yaml:"repositories"`
}

type HelmRepository struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

func loadHelmRepos() []HelmRepository {
	home, _ := os.UserHomeDir()
	data, err := os.ReadFile(filepath.Join(home, ".config", "helm", "repositories.yaml"))
	if err != nil {
		return nil
	}
	var f HelmRepositoriesFile
	yaml.Unmarshal(data, &f)
	return f.Repositories
}

func resolveHelmAlias(alias string, repos []HelmRepository) *HelmRepository {
	name := strings.TrimPrefix(alias, "@")
	for i := range repos {
		if repos[i].Name == name {
			return &repos[i]
		}
	}
	return nil
}

// loadHauler reads every document in a Hauler YAML file. ok is false when none
// of them lists images or charts. An empty list still counts, since gappy diff
// writes one when the baseline covers everything.
func loadHauler(data []byte) (images []HaulerImage, charts []HaulerChart, ok bool, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err == io.EOF {
			return images, charts, ok, nil
		} else if err != nil {
			return nil, nil, false, err
		}

		var img HaulerManifest
		if err := doc.Decode(&img); err == nil && img.Spec.Images != nil {
			images, ok = append(images, img.Spec.Images...), true
		}
		var ch HaulerChartManifest
		if err := doc.Decode(&ch); err == nil && ch.Kind == "Charts" && ch.Spec.Charts != nil {
			charts, ok = append(charts, ch.Spec.Charts...), true
		}
	}
}

func loadRefs(path string) ([]ImageRef, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var refs []ImageRef
	seen := map[ImageRef]bool{}
	add := func(source, rewrite string) {
		if ref := (ImageRef{Source: source, Rewrite: rewrite}); !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}

	if isYAMLName(path) {
		images, charts, ok, err := loadHauler(data)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if !ok {
			return nil, fmt.Errorf("%s is not a Hauler image manifest (no spec.images)", path)
		}
		if len(images) == 0 && len(charts) > 0 {
			return nil, fmt.Errorf("%s lists charts, not images — use gappy pack-charts", path)
		}
		for _, img := range images {
			if img.Name != "" {
				add(img.Name, cmp.Or(img.Rewrite, img.Name))
			}
		}
		return refs, nil
	}

	lines, err := manifestLines(data)
	for _, line := range lines {
		add(line, line)
	}
	return refs, err
}

// manifestLines returns the entries of a plain-text manifest, without blank
// lines and comments.
func manifestLines(data []byte) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), maxManifestLine)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines, scanner.Err()
}

func loadChartRefsFromHaulerWithRepos(manifest HaulerChartManifest, repos []HelmRepository) []ChartRef {
	var refs []ChartRef
	for _, chart := range manifest.Spec.Charts {
		r := resolveHelmAlias(chart.RepoURL, repos)
		if r == nil && strings.Contains(chart.RepoURL, "://") {
			r = &HelmRepository{Name: urlRepoName(chart.RepoURL), URL: chart.RepoURL}
		}
		if r == nil {
			log.Printf("skipping %s — repo %s not found in ~/.config/helm/repositories.yaml", chart.Name, chart.RepoURL)
			continue
		}
		if strings.HasPrefix(r.URL, "oci://") {
			base := strings.TrimSuffix(strings.TrimPrefix(r.URL, "oci://"), "/")
			refs = append(refs, ChartRef{
				Type:   "oci",
				OciRef: fmt.Sprintf("%s/%s:%s", base, chart.Name, chart.Version),
			})
		} else {
			refs = append(refs, ChartRef{
				Type:     "http",
				RepoName: r.Name,
				RepoURL:  r.URL,
				Name:     chart.Name,
				Version:  chart.Version,
			})
		}
	}
	return refs
}

// urlRepoName names a Helm repo known only by URL after its last path segment.
func urlRepoName(repoURL string) string { return path.Base(strings.TrimSuffix(repoURL, "/")) }

// loadChartRefs reads a chart manifest. bad describes entries that can't be
// packed, so the caller can report them once the rest are done.
func loadChartRefs(path string) (refs []ChartRef, bad []string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}

	if isYAMLName(path) {
		images, charts, ok, err := loadHauler(data)
		if err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if !ok {
			return nil, nil, fmt.Errorf("%s is not a Hauler chart manifest (no kind: Charts with spec.charts)", path)
		}
		if len(charts) == 0 && len(images) > 0 {
			return nil, nil, fmt.Errorf("%s lists images, not charts — use gappy pack", path)
		}
		repos := loadHelmRepos()
		for _, c := range charts {
			one := HaulerChartManifest{}
			one.Spec.Charts = []HaulerChart{c}
			got := loadChartRefsFromHaulerWithRepos(one, repos)
			if len(got) == 0 {
				bad = append(bad, fmt.Sprintf("%s: unknown repo %s", c.Name, c.RepoURL))
			}
			refs = append(refs, got...)
		}
		return refs, bad, nil
	}

	lines, err := manifestLines(data)
	for _, line := range lines {
		parts := strings.Split(line, "::")
		switch {
		case parts[0] == "oci" && len(parts) >= 2:
			refs = append(refs, ChartRef{Type: "oci", OciRef: parts[1]})
		case parts[0] == "http" && len(parts) >= 5:
			refs = append(refs, ChartRef{
				Type:     "http",
				RepoName: parts[1],
				RepoURL:  parts[2],
				Name:     parts[3],
				Version:  parts[4],
			})
		case parts[0] == "local" && len(parts) >= 3:
			refs = append(refs, ChartRef{Type: "local", RepoName: parts[1], FilePath: parts[2]})
		default:
			bad = append(bad, line+": not a chart ref")
		}
	}
	return refs, bad, err
}

// --- discover --------------------------------------------------------------

var imageRef = regexp.MustCompile(
	`(?i)image["']?\s*[:=]\s*["']?([a-zA-Z0-9][a-zA-Z0-9._/:@-]+)["']?`,
)

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true,
}

var scanExts = map[string]bool{
	".yaml": true, ".yml": true, ".json": true,
	".toml": true, ".hcl": true, ".tf": true,
	".env": true, ".txt": true,
	"": true,
}

type ChartFile struct {
	Dependencies []struct {
		Name       string `yaml:"name"`
		Repository string `yaml:"repository"`
		Version    string `yaml:"version"`
	} `yaml:"dependencies"`
}

func cmdDiscover(root string) {
	if root == "" {
		root = "."
	}

	helmRepos := loadHelmRepos()
	seenCharts := map[string]bool{}
	var scan []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			log.Printf("skipping %s: %v", path, err)
			return nil
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || isOCILayout(path)) {
				return filepath.SkipDir
			}
			return nil
		}

		if d.Name() == "Chart.yaml" {
			charts, err := findChartsInFile(path, helmRepos)
			if err != nil {
				log.Printf("skipping %s: %v", path, err)
			} else {
				for _, ref := range charts {
					seenCharts[ref] = true
				}
			}
		}

		// Collect pre-downloaded .tgz chart files sitting in any charts/ subdirectory.
		// These are the result of a prior `helm dep update` and are ready to copy directly.
		if filepath.Ext(d.Name()) == ".tgz" && filepath.Base(filepath.Dir(path)) == "charts" {
			repoName := tgzRepoName(path, helmRepos)
			seenCharts[fmt.Sprintf("local::%s::%s", repoName, path)] = true
		}

		if d.Type()&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice) == 0 &&
			scanExts[strings.ToLower(filepath.Ext(d.Name()))] {
			scan = append(scan, path)
		}
		return nil
	})
	if err != nil {
		log.Fatalf("discover %s: %v", root, err)
	}

	seen := map[string]bool{}
	var mu sync.Mutex
	parallel(ioWorkers(root), scan, func(path string) {
		refs, err := findRefsInFile(path)
		if err != nil {
			log.Printf("skipping rest of %s: %v", path, err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, ref := range refs {
			if seen[ref] {
				continue
			}
			// "nginx:${TAG}" matches as "nginx:". Nothing can pull that.
			if _, err := name.ParseReference(ref); err != nil {
				log.Printf("ignoring %q in %s: not a complete image ref", ref, path)
				continue
			}
			seen[ref] = true
		}
	})

	writeFound("found-images.txt", seen, "image refs", "no image references found")
	writeFound("found-charts.txt", seenCharts, "chart refs", "no chart references found")
}

// isOCILayout reports whether dir is an image store. Its blobs have no
// extension, so discover would otherwise read every layer looking for refs.
func isOCILayout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "oci-layout"))
	return err == nil
}

func writeFound(path string, set map[string]bool, label, emptyMsg string) {
	items := make([]string, 0, len(set))
	for item := range set {
		items = append(items, item)
	}
	sort.Strings(items)

	if len(items) == 0 {
		log.Println(emptyMsg)
		return
	}

	if err := writeStoreFile(path, []byte(strings.Join(items, "\n")+"\n")); err != nil {
		log.Fatal(err)
	}
	log.Printf("discovered %d unique %s → %s", len(items), label, path)
}

// binarySniffBytes is how much of a file is checked for NUL bytes, the same
// test git uses to tell binaries from text.
const binarySniffBytes = 8000

func findRefsInFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64<<10)
	if head, _ := r.Peek(binarySniffBytes); bytes.IndexByte(head, 0) >= 0 {
		return nil, nil
	}

	var refs []string
	var long []byte // start of a line that didn't fit the buffer
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			if long = append(long, line...); len(long) > maxScanLine {
				return refs, fmt.Errorf("line longer than %s", humanBytes(maxScanLine))
			}
			continue
		}
		if len(long) > 0 {
			line = append(long, line...)
			long = long[:0]
		}
		if containsImage(line) {
			for _, m := range imageRef.FindAllSubmatch(line, -1) {
				refs = append(refs, string(m[1]))
			}
		}
		if err == io.EOF {
			return refs, nil
		}
		if err != nil {
			return refs, err
		}
	}
}

// maxScanLine bounds one line of a scanned file. Minified JSON runs to
// megabytes.
const maxScanLine = 64 << 20

// containsImage is a cheap test for "image" in any case, to spare most lines
// the regexp.
func containsImage(line []byte) bool {
	for i := 0; i+5 <= len(line); i++ {
		if line[i]|0x20 == 'i' && line[i+1]|0x20 == 'm' && line[i+2]|0x20 == 'a' &&
			line[i+3]|0x20 == 'g' && line[i+4]|0x20 == 'e' {
			return true
		}
	}
	return false
}

// findChartsInFile parses a Chart.yaml and emits tagged lines for found-charts.txt:
//
//	oci::{full-oci-ref}
//	http::{repoName}::{repoURL}::{chartName}::{version}
//
// It resolves @alias repos via ~/.config/helm/repositories.yaml and handles
// bare oci:// and https:// URLs directly. file:// local deps are skipped.
func findChartsInFile(path string, repos []HelmRepository) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var chart ChartFile
	if err := yaml.Unmarshal(data, &chart); err != nil {
		return nil, err
	}

	var refs []string
	for _, dep := range chart.Dependencies {
		repo := dep.Repository

		switch {
		case strings.HasPrefix(repo, "oci://"):
			base := strings.TrimPrefix(repo, "oci://")
			refs = append(refs, fmt.Sprintf("oci::%s/%s:%s", base, dep.Name, dep.Version))

		case strings.HasPrefix(repo, "@"):
			r := resolveHelmAlias(repo, repos)
			if r == nil {
				log.Printf("skipping %s — alias %s not in ~/.config/helm/repositories.yaml", dep.Name, repo)
				continue
			}
			if strings.HasPrefix(r.URL, "oci://") {
				base := strings.TrimPrefix(r.URL, "oci://")
				refs = append(refs, fmt.Sprintf("oci::%s/%s:%s", base, dep.Name, dep.Version))
			} else {
				refs = append(refs, fmt.Sprintf("http::%s::%s::%s::%s", r.Name, r.URL, dep.Name, dep.Version))
			}

		case strings.HasPrefix(repo, "https://") || strings.HasPrefix(repo, "http://"):
			repoName := urlRepoName(repo)
			refs = append(refs, fmt.Sprintf("http::%s::%s::%s::%s", repoName, repo, dep.Name, dep.Version))

		case strings.HasPrefix(repo, "file://"):
			// local sub-chart reference — not a remote artifact to pack
		}
	}
	return refs, nil
}

// tgzRepoName traces a pre-downloaded .tgz back to its Helm alias by reading
// the parent Chart.yaml and matching the filename to a dependency entry.
func tgzRepoName(tgzPath string, repos []HelmRepository) string {
	// e.g. charts/myapp/charts/my-chart-1.2.3.tgz → charts/myapp/Chart.yaml
	chartYaml := filepath.Join(filepath.Dir(filepath.Dir(tgzPath)), "Chart.yaml")
	data, err := os.ReadFile(chartYaml)
	if err != nil {
		return "local"
	}
	var chart ChartFile
	yaml.Unmarshal(data, &chart)

	base := filepath.Base(tgzPath)
	for _, dep := range chart.Dependencies {
		if base == fmt.Sprintf("%s-%s.tgz", dep.Name, dep.Version) {
			if strings.HasPrefix(dep.Repository, "@") {
				if r := resolveHelmAlias(dep.Repository, repos); r != nil {
					return r.Name
				}
			}
		}
	}
	return "local"
}

// --- registry credentials --------------------------------------------------

// envAuth returns GAPPY_USER/GAPPY_PASS as an authenticator, or nil when both
// are unset. Either half may be empty because an Artifactory identity token is
// commonly sent as the password with no username.
//
// The pre-encoded Auth field carries the half-empty case. go-containerregistry
// only builds a Basic header from Username and Password when both are set.
func envAuth() authn.Authenticator {
	user := os.Getenv("GAPPY_USER")
	pass := os.Getenv("GAPPY_PASS")
	if user == "" && pass == "" {
		return nil
	}
	return authn.FromConfig(authn.AuthConfig{
		Username: user,
		Password: pass,
		Auth:     base64.StdEncoding.EncodeToString([]byte(user + ":" + pass)),
	})
}

func makeRemoteAuthOption() remote.Option {
	if a := envAuth(); a != nil {
		return remote.WithAuth(a)
	}
	return remote.WithAuthFromKeychain(authn.DefaultKeychain)
}

func makeHTTPClient() *http.Client {
	return stallClient()
}

// --- pack images -----------------------------------------------------------

// requestsPerJob scales -j to concurrent requests. Most of them are small and
// spend their time waiting on the network rather than the CPU.
const requestsPerJob = 4

// packer pulls images into one store.
type packer struct {
	store  string
	puller *remote.Puller
	// slots bounds concurrent downloads across all images.
	slots chan struct{}
	// flight joins downloads of a layer that several images share.
	flight singleflight.Group

	// refs is index.json as of the last commit, by ref name.
	mu      sync.Mutex
	refs    map[string]v1.Hash
	pending []*commitItem

	commitMu sync.Mutex
}

func newPacker(storeDir string) (*packer, error) {
	if err := ensureStore(storeDir); err != nil {
		return nil, err
	}
	idx, err := readStoreIndex(storeDir)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]v1.Hash, len(idx.Manifests))
	for _, d := range idx.Manifests {
		refs[d.Annotations[refAnnotationKey]] = d.Digest
	}

	slots := jobs * requestsPerJob
	// Generous, because a caching proxy may fetch a whole layer before it
	// answers.
	tr := remote.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 10 * time.Minute
	puller, err := remote.NewPuller(makeRemoteAuthOption(), remote.WithJobs(slots), remote.WithTransport(tr))
	if err != nil {
		return nil, err
	}
	return &packer{store: storeDir, puller: puller, slots: make(chan struct{}, slots), refs: refs}, nil
}

// limited runs fn in one of the download slots.
func (p *packer) limited(fn func() error) error {
	p.slots <- struct{}{}
	defer func() { <-p.slots }()
	return fn()
}

// pack brings source into the store under the name rewrite. The image only
// enters index.json once every blob it needs is on disk.
func (p *packer) pack(ctx context.Context, source, rewrite string) error {
	ref, err := name.ParseReference(source)
	if err != nil {
		return err
	}
	d, raw, err := p.resolve(ctx, ref, rewrite)
	if err != nil {
		return err
	}

	p.mu.Lock()
	indexed := p.refs[rewrite] == d.Digest
	p.mu.Unlock()

	complete := readTree(p.store, d).complete()
	if complete && indexed {
		log.Printf("up-to-date, skipping %s (%s)", rewrite, d.Digest)
		return nil
	}
	if !complete {
		log.Printf("pulling %s", source)
	}

	tagged := d
	tagged.Annotations = map[string]string{refAnnotationKey: rewrite}
	for range commitTries {
		if !complete {
			if err := p.pullManifest(ctx, ref.Context(), d, raw); err != nil {
				return err
			}
		}
		if err = p.commit(tagged); !errors.Is(err, errBlobsGone) {
			break
		}
		complete = false
	}
	if err != nil {
		return fmt.Errorf("update index.json: %w", err)
	}
	log.Printf("saved %s", rewrite)
	return nil
}

// resolve finds the manifest ref points at now. raw is its content when that
// had to be fetched.
func (p *packer) resolve(ctx context.Context, ref name.Reference, rewrite string) (d v1.Descriptor, raw []byte, err error) {
	// A digest can't move, so a stored one needs no network at all.
	if dig, ok := ref.(name.Digest); ok {
		h, err := v1.NewHash(dig.DigestStr())
		if err != nil {
			return d, nil, err
		}
		if raw, err := readManifestBlob(p.store, h.Hex); err == nil {
			if d, err := describeManifest(raw, ""); err == nil && readTree(p.store, d).complete() {
				return d, raw, nil
			}
		}
	}

	// A HEAD is enough to see that a known tag hasn't moved, and Docker Hub
	// doesn't count it against the pull limit.
	p.mu.Lock()
	_, known := p.refs[rewrite]
	p.mu.Unlock()
	if known {
		var head *v1.Descriptor
		err := p.limited(func() (err error) { head, err = p.puller.Head(ctx, ref); return err })
		if err == nil {
			if raw, err := readManifestBlob(p.store, head.Digest.Hex); err == nil {
				if d, err := describeManifest(raw, head.MediaType); err == nil {
					return d, raw, nil
				}
			}
		}
	}

	raw, mt, err := p.getManifest(ctx, ref)
	if err != nil {
		return d, nil, err
	}
	d, err = describeManifest(raw, mt)
	return d, raw, err
}

// describeManifest builds the descriptor for a manifest. fallback is the media
// type to use when the manifest doesn't state its own.
func describeManifest(raw []byte, fallback types.MediaType) (v1.Descriptor, error) {
	doc, err := parseManifest(raw)
	if err != nil {
		return v1.Descriptor{}, err
	}
	if doc.SchemaVersion == 1 {
		return v1.Descriptor{}, errors.New("schema 1 images are not supported")
	}
	h, n, err := v1.SHA256(bytes.NewReader(raw))
	return v1.Descriptor{MediaType: manifestType(doc, string(fallback)), Size: n, Digest: h}, err
}

func (p *packer) getManifest(ctx context.Context, ref name.Reference) (raw []byte, mt types.MediaType, err error) {
	err = retry(ctx, func() error {
		return p.limited(func() error {
			desc, err := p.puller.Get(ctx, ref) // checks the digest
			if err != nil {
				return err
			}
			raw, mt = desc.Manifest, desc.MediaType
			return nil
		})
	})
	return raw, mt, err
}

// pullManifest fetches a manifest and everything under it. The manifest is
// written last, so one on disk means its blobs got there too.
func (p *packer) pullManifest(ctx context.Context, repo name.Repository, d v1.Descriptor, raw []byte) error {
	if raw == nil {
		var err error
		if raw, err = readManifestBlob(p.store, d.Digest.Hex); err != nil {
			if raw, _, err = p.getManifest(ctx, repo.Digest(d.Digest.String())); err != nil {
				return err
			}
		}
	}
	doc, err := parseManifest(raw)
	if err != nil {
		return err
	}
	if doc.SchemaVersion == 1 {
		return errors.New("schema 1 images are not supported")
	}

	g, ctx := errgroup.WithContext(ctx)
	for _, c := range doc.Manifests {
		g.Go(func() error {
			if isManifestType(c.MediaType) {
				return p.pullManifest(ctx, repo, c, nil)
			}
			return p.pullBlob(ctx, repo, c)
		})
	}
	for _, b := range doc.blobs() {
		g.Go(func() error { return p.pullBlob(ctx, repo, b) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if _, err := readManifestBlob(p.store, d.Digest.Hex); err == nil {
		return nil
	}
	return writeAtomic(blobPath(p.store, d.Digest.Hex), bytes.NewReader(raw), nil)
}

// pullBlob fetches one config or layer unless the store has it. Images that
// need the same one share a download.
func (p *packer) pullBlob(ctx context.Context, repo name.Repository, d v1.Descriptor) error {
	fetch := func() error {
		if hasBlob(p.store, d) {
			return nil
		}
		return retry(ctx, func() error {
			return p.limited(func() error { return p.downloadBlob(ctx, repo, d) })
		})
	}
	for range 2 {
		mine := false
		from, err, _ := p.flight.Do(d.Digest.Hex, func() (any, error) {
			mine = true
			return repo, fetch()
		})
		if err == nil || mine {
			return err
		}
		// The download we joined failed. That goes for us too, unless it was
		// from another repository or its image had been given up on.
		if from == any(repo) && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return fetch()
}

func (p *packer) downloadBlob(ctx context.Context, repo name.Repository, d v1.Descriptor) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	layer, err := p.puller.Layer(ctx, repo.Digest(d.Digest.String()))
	if err != nil {
		return err
	}
	rc, err := layer.Compressed() // checks the digest as it is read
	if err != nil {
		if len(d.URLs) == 0 {
			return err
		}
		return p.downloadForeign(ctx, cancel, d)
	}
	defer rc.Close()
	return p.saveBlob(rc, cancel, d)
}

// downloadForeign fetches a layer from the URLs in its descriptor, which is
// how Windows base layers are distributed.
func (p *packer) downloadForeign(ctx context.Context, cancel context.CancelFunc, d v1.Descriptor) error {
	var errs []error
	for _, u := range d.URLs {
		err := func() error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return err
			}
			resp, err := makeHTTPClient().Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("GET %s: %s", u, resp.Status)
			}
			return p.saveBlob(newDigestReader(resp.Body, d.Digest.Hex), cancel, d)
		}()
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (p *packer) saveBlob(r io.Reader, cancel context.CancelFunc, d v1.Descriptor) error {
	sr := newStallReader(r, cancel)
	defer sr.stop()
	return writeAtomic(blobPath(p.store, d.Digest.Hex), sr, func(tmp string) error {
		fi, err := os.Stat(tmp)
		if err == nil && fi.Size() != d.Size {
			err = fmt.Errorf("blob %s is %d bytes, its manifest says %d", shortDigest(d.Digest), fi.Size(), d.Size)
		}
		return err
	})
}

// commitItem is one image waiting to go into index.json.
type commitItem struct {
	desc v1.Descriptor
	done bool
	err  error
}

// commit records d in index.json, replacing any entry with the same ref name.
// Images that finish while another commit is writing are written together by
// the next one. It returns errBlobsGone if the image is no longer complete.
func (p *packer) commit(d v1.Descriptor) error {
	item := &commitItem{desc: d}
	p.mu.Lock()
	p.pending = append(p.pending, item)
	p.mu.Unlock()

	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if item.done {
		return item.err // another commit took ours along
	}

	p.mu.Lock()
	batch := p.pending
	p.pending = nil
	p.mu.Unlock()

	err := updateIndex(p.store, func(descs []v1.Descriptor) ([]v1.Descriptor, error) {
		var add []v1.Descriptor
		for _, it := range batch {
			if readTree(p.store, it.desc).complete() {
				add = append(add, it.desc)
			} else {
				it.err = errBlobsGone
			}
		}
		return putRefs(descs, add), nil
	})

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, it := range batch {
		it.done = true
		if err != nil {
			it.err = err
		}
		if it.err == nil {
			p.refs[it.desc.Annotations[refAnnotationKey]] = it.desc.Digest
		}
	}
	return item.err
}

// putRefs adds each of add to descs, dropping entries they replace.
func putRefs(descs, add []v1.Descriptor) []v1.Descriptor {
	last := make(map[string]int, len(add))
	for i, d := range add {
		last[d.Annotations[refAnnotationKey]] = i
	}
	out := make([]v1.Descriptor, 0, len(descs)+len(add))
	for _, d := range descs {
		if _, replaced := last[d.Annotations[refAnnotationKey]]; !replaced {
			out = append(out, d)
		}
	}
	for i, d := range add {
		if last[d.Annotations[refAnnotationKey]] == i {
			out = append(out, d)
		}
	}
	return out
}

// packFailures collects what couldn't be packed.
type packFailures struct {
	mu   sync.Mutex
	list []string
}

func (f *packFailures) add(what string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	log.Printf("failed %s: %v", what, err)
	f.list = append(f.list, fmt.Sprintf("%s: %v", what, err))
}

// exitIfAny ends the command with an error when something failed. A store with
// a hole in it must not look like success before it crosses the gap.
func (f *packFailures) exitIfAny() {
	if len(f.list) == 0 {
		return
	}
	sort.Strings(f.list)
	fmt.Fprintf(os.Stderr, "\nfailed %d:\n", len(f.list))
	for _, l := range f.list {
		fmt.Fprintf(os.Stderr, "  %s\n", l)
	}
	os.Exit(1)
}

func packImages(storeDir string, refs []ImageRef) (*packFailures, error) {
	p, err := newPacker(storeDir)
	if err != nil {
		return nil, err
	}
	failures := &packFailures{}
	// The slots bound the network load, however many images are in progress.
	parallel(cap(p.slots), refs, func(ref ImageRef) {
		if err := p.pack(context.Background(), ref.Source, ref.Rewrite); err != nil {
			failures.add(ref.Source, err)
		}
	})
	normalizeStoreFiles(storeDir)
	return failures, nil
}

func cmdPack(manifestPath string) {
	refs, err := loadRefs(manifestPath)
	if err != nil {
		log.Fatal(err)
	}
	useStore("./store")
	log.Printf("loaded %d image refs", len(refs))

	failures, err := packImages("./store", refs)
	if err != nil {
		log.Fatal(err)
	}
	failures.exitIfAny()
	log.Println("store ready at ./store")
}

// --- pack charts -----------------------------------------------------------

func packCharts(storeDir string, refs []ChartRef) (*packFailures, error) {
	// OCI charts share the same OCI layout as images.
	p, err := newPacker(storeDir)
	if err != nil {
		return nil, err
	}
	client := makeHTTPClient()
	failures := &packFailures{}

	parallel(jobs, refs, func(ref ChartRef) {
		switch ref.Type {
		case "oci":
			if err := p.pack(context.Background(), ref.OciRef, ref.OciRef); err != nil {
				failures.add(ref.OciRef, err)
			}
		case "http":
			file := ref.Name + "-" + ref.Version + ".tgz"
			src := strings.TrimSuffix(ref.RepoURL, "/") + "/" + file
			err := addChart(storeDir, ref.RepoName, file, func(dst string) error {
				return retry(context.Background(), func() error { return downloadChart(client, src, dst) })
			})
			if err != nil {
				failures.add(ref.RepoName+"/"+file, err)
			}
		case "local":
			err := addChart(storeDir, ref.RepoName, filepath.Base(ref.FilePath), func(dst string) error {
				in, err := os.Open(ref.FilePath)
				if err != nil {
					return err
				}
				defer in.Close()
				return writeAtomic(dst, in, checkChart)
			})
			if err != nil {
				failures.add(ref.FilePath, err)
			}
		}
	})
	normalizeStoreFiles(storeDir)
	return failures, nil
}

func cmdPackCharts(chartsFile string) {
	refs, bad, err := loadChartRefs(chartsFile)
	if err != nil {
		log.Fatal(err)
	}
	useStore("./store")
	log.Printf("loaded %d chart refs", len(refs))

	failures, err := packCharts("./store", refs)
	if err != nil {
		log.Fatal(err)
	}
	failures.list = append(failures.list, bad...)
	failures.exitIfAny()
	log.Println("chart store ready")
}

// addChart puts a chart at helm/<repo>/<file> with fetch, unless it is there.
func addChart(storeDir, repo, file string, fetch func(dst string) error) error {
	if !filepath.IsLocal(repo) || !filepath.IsLocal(file) || strings.ContainsAny(file, `/\`) {
		return fmt.Errorf("bad chart repo or file name")
	}
	dir := filepath.Join(storeDir, "helm", repo)
	dst := filepath.Join(dir, file)
	if _, err := os.Stat(dst); err == nil {
		log.Printf("up-to-date, skipping %s/%s", repo, file)
		return nil
	}
	if err := perm.mkdirAll(dir); err != nil {
		return err
	}
	if err := fetch(dst); err != nil {
		return err
	}
	log.Printf("saved %s/%s", repo, file)
	return nil
}

// checkChart reads a chart archive to the end, so a truncated download or a
// login page saved as .tgz is caught.
func checkChart(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, _, err := readChartYaml(f); err != nil {
		return fmt.Errorf("not a chart archive: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if _, err := copyBuffered(io.Discard, gr); err != nil {
		return fmt.Errorf("damaged chart archive: %w", err)
	}
	return nil
}

func downloadChart(client *http.Client, src, dst string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return permanentError{err}
	}
	setAuth(req, os.Getenv("GAPPY_USER"), os.Getenv("GAPPY_PASS"))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("GET %s: %s", redactURL(req.URL), resp.Status)
		if !retryableStatus(resp.StatusCode) {
			return permanentError{err}
		}
		return err
	}

	sr := newStallReader(resp.Body, cancel)
	defer sr.stop()
	return writeAtomic(dst, sr, checkChart)
}
