package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// --- index and blobs -------------------------------------------------------

const refAnnotationKey = "org.opencontainers.image.ref.name"

// blobMap maps sha256 hex digest → byte size.
type blobMap map[string]int64

// ociIndexJSON is a minimal OCI image index for JSON marshalling.
type ociIndexJSON struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Manifests     []v1.Descriptor `json:"manifests"`
}

// readStoreIndex loads and parses storeDir/index.json.
func readStoreIndex(storeDir string) (ociIndexJSON, error) {
	var idx ociIndexJSON
	path := filepath.Join(storeDir, "index.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return idx, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		return idx, fmt.Errorf("parse %s: %w", path, err)
	}
	return idx, nil
}

// writeStoreIndex writes descs as storeDir/index.json.
func writeStoreIndex(storeDir string, descs []v1.Descriptor) error {
	data, err := json.MarshalIndent(ociIndexJSON{
		SchemaVersion: 2,
		MediaType:     string(types.OCIImageIndex),
		Manifests:     descs,
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeStoreFile(filepath.Join(storeDir, "index.json"), data)
}

// loadReferencedBlobs reads storeDir's index.json and walks every entry to
// build the set of blobs the store still needs. warn, if non-nil, is called
// for each entry whose manifest is there but can't be read.
func loadReferencedBlobs(storeDir string, warn func(desc v1.Descriptor, err error)) (blobMap, error) {
	storeIdx, err := readStoreIndex(storeDir)
	if err != nil {
		return nil, err
	}

	referenced := make(blobMap)
	for _, t := range readTrees(storeDir, storeIdx.Manifests) {
		maps.Copy(referenced, t.blobs)
		if t.err != nil && warn != nil {
			warn(t.desc, t.err)
		}
	}
	return referenced, nil
}

func splitRef(desc v1.Descriptor) string {
	if desc.Annotations != nil {
		if r := desc.Annotations[refAnnotationKey]; r != "" {
			return r
		}
	}
	return shortDigest(desc.Digest)
}

// shortDigest renders a digest as sha256:<first 12 hex chars>.
func shortDigest(h v1.Hash) string {
	s := h.String()
	if len(s) > 19 {
		return s[:19]
	}
	return s
}

// linkOrCopy hardlinks src to dst, falling back to a byte copy when the two
// live on different filesystems — or when the link would carry the wrong mode
// and we can't fix it. A hardlink shares the source's inode, so a blob written
// 0600 by another user stays 0600 in this store too, and only its owner can
// chmod it; copying instead yields a file this user owns at the right mode.
func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		fi, err := os.Stat(dst)
		if err == nil && fi.Mode().Perm() == perm.file.Perm() {
			return nil
		}
		if err == nil && os.Chmod(dst, perm.file) == nil {
			return nil
		}
		os.Remove(dst)
	}
	return blobCopy(src, dst)
}

// blobCopy copies src to dst through a temp file. When src is named by its
// digest the content is checked on the way, so a scratched disc can't put a
// bad blob in the store.
func blobCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	var r io.Reader = in
	if base := filepath.Base(src); isBlobName(base) {
		r = newDigestReader(in, base)
	}
	return writeAtomic(dst, r, nil)
}

// copyJob is one file to link or copy into a store.
type copyJob struct{ src, dst string }

// copyAll links or copies every job, several at a time. srcDir and dstDir say
// which disks are involved.
func copyAll(srcDir, dstDir string, todo []copyJob) error {
	var first firstError
	parallel(ioWorkers(srcDir, dstDir), todo, func(j copyJob) {
		if first.get() != nil {
			return
		}
		if err := linkOrCopy(j.src, j.dst); err != nil {
			first.set(fmt.Errorf("copy %s: %w", j.src, err))
		}
	})
	return first.get()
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

// --- permissions -----------------------------------------------------------

// storePerm is one store's permission policy, read from the store directory
// itself. An admin runs `chmod 2775 /projects/foobar/store` once and every
// writer matches it, whatever their personal umask — which matters because a
// single `pack` run by someone with umask 077 otherwise leaves a store nobody
// else can read, and on root-squashed NFS nobody can chown their way out.
type storePerm struct {
	dir  os.FileMode // e.g. 0755, or 2775 for a group-writable shared store
	file os.FileMode // dir without the execute and setgid/setuid/sticky bits
}

// defaultStorePerm applies when the store directory doesn't exist yet.
var defaultStorePerm = storePerm{dir: 0o755, file: 0o644}

// perm is the active policy, set once per command by useStore. One gappy
// invocation writes one store, so this is a global rather than a parameter
// threaded through every blob write.
var perm = defaultStorePerm

// permFromDir derives a policy from a directory's mode. Files drop the execute
// bits, and the setgid/setuid/sticky bits along with them — those mean
// something else entirely on a regular file: 2775 → 0664, 0755 → 0644.
func permFromDir(m os.FileMode) storePerm {
	return storePerm{
		dir:  m & (os.ModePerm | os.ModeSetgid | os.ModeSetuid | os.ModeSticky),
		file: m.Perm() & 0o666,
	}
}

// octal renders a mode the way chmod states it, setgid/setuid/sticky included —
// os.FileMode keeps those outside the low 9 bits, and for a shared store the
// setgid bit is the whole point, so printing 0775 for a 2775 dir hides it.
func octal(m os.FileMode) string {
	o := uint32(m.Perm())
	for _, b := range []struct {
		flag os.FileMode
		bit  uint32
	}{{os.ModeSetuid, 0o4000}, {os.ModeSetgid, 0o2000}, {os.ModeSticky, 0o1000}} {
		if m&b.flag != 0 {
			o |= b.bit
		}
	}
	return fmt.Sprintf("%04o", o)
}

// umask is the process mask that lands third-party writes on this policy:
// 0755 → 022, 2775 → 002.
func (p storePerm) umask() int { return int(^p.dir.Perm()) & 0o777 }

// shutsOthersOut reports whether the policy denies both group and other read —
// the 0700 case that strands everyone but the owner.
func (p storePerm) shutsOthersOut() bool { return p.dir.Perm()&0o044 == 0 }

// chmodBestEffort sets path to mode when it isn't there already. A failed
// chmod only logs a warning. On a shared store the path may belong to another
// user, and only its owner can chmod it. fix-perms reports those.
func chmodBestEffort(path string, mode os.FileMode) {
	if fi, err := os.Stat(path); err == nil && fi.Mode()&(os.ModePerm|os.ModeSetgid|os.ModeSetuid|os.ModeSticky) == mode {
		return
	}
	if err := os.Chmod(path, mode); err != nil {
		log.Printf("warning: %v", err) // "chmod <path>: operation not permitted"
	}
}

// chmodFile moves path to the policy's file mode. os.Chmod ignores the umask,
// so this also corrects files made by os.CreateTemp, which is always 0600.
func (p storePerm) chmodFile(path string) { chmodBestEffort(path, p.file) }

// mkdirAll creates dir and moves the leaf to the policy mode, so a setgid bit
// survives the umask.
func (p storePerm) mkdirAll(dir string) error {
	if err := os.MkdirAll(dir, p.dir); err != nil {
		return err
	}
	chmodBestEffort(dir, p.dir)
	return nil
}

// normalizeStoreFiles fixes the modes of the store files gappy doesn't write
// itself. go-containerregistry passes os.ModePerm to os.WriteFile for
// index.json and oci-layout, so they land executable and umask-dependent.
func normalizeStoreFiles(storeDir string) {
	for _, name := range []string{"index.json", "oci-layout"} {
		path := filepath.Join(storeDir, name)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		perm.chmodFile(path)
	}
	if err := perm.mkdirAll(filepath.Join(storeDir, "blobs", "sha256")); err != nil {
		log.Printf("warning: mkdir blobs dir: %v", err)
	}
}

// useStore adopts storeDir's permission policy for the rest of the command.
// Every write path — gappy's own and go-containerregistry's — follows from it.
func useStore(storeDir string) storePerm {
	if fi, err := os.Stat(storeDir); err == nil && fi.IsDir() {
		perm = permFromDir(fi.Mode())
	} else {
		perm = defaultStorePerm
	}
	setUmask(perm.umask())
	if perm.shutsOthersOut() {
		log.Printf("warning: %s is mode %s — no other user can read this store; see gappy fix-perms",
			storeDir, octal(perm.dir))
	}
	return perm
}

// --- fix-perms -------------------------------------------------------------

// permReport tallies a fix-perms walk.
type permReport struct {
	fixed, alreadyOK, failed int
	byOwner                  map[string][]string // "name (uid N)" → offending paths
}

// ownerOf labels the user owning fi, for naming exactly whose files block a
// repair.
func ownerOf(fi os.FileInfo) string {
	uid, name := fileOwner(fi)
	switch {
	case name != "" && uid != "":
		return fmt.Sprintf("%s (uid %s)", name, uid)
	case uid != "":
		return "uid " + uid
	}
	return "unknown owner"
}

// cmdFixPerms brings an existing store in line with its directory's policy.
// It can only chmod what the running user owns, so whatever is left over is
// reported grouped by owner — the people who have to run it themselves.
func cmdFixPerms(storeDir string, dryRun bool) {
	fi, err := os.Stat(storeDir)
	if err != nil {
		log.Fatalf("stat %s: %v", storeDir, err)
	}
	if !fi.IsDir() {
		log.Fatalf("%s is not a directory", storeDir)
	}
	p := permFromDir(fi.Mode())

	fmt.Printf("%s  (dirs %s, files %s — taken from the store directory)\n\n",
		storeDir, octal(p.dir), octal(p.file))
	if p.shutsOthersOut() {
		fmt.Printf("  the store directory is itself %s, so this policy keeps everyone else out.\n", octal(p.dir))
		fmt.Printf("  for a shared store run: chmod 2775 %s   (then re-run this)\n\n", storeDir)
	}

	rep := permReport{byOwner: map[string][]string{}}
	walkErr := filepath.WalkDir(storeDir, func(path string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(storeDir, path)
		if err != nil {
			// An unreadable directory is itself the problem being diagnosed —
			// name it and keep walking rather than aborting the whole store.
			fmt.Printf("  UNREADABLE  %s: %v\n", rel, err)
			rep.failed++
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		want := p.file
		if d.IsDir() {
			want = p.dir
		}
		if info.Mode()&(os.ModePerm|os.ModeSetgid|os.ModeSetuid|os.ModeSticky) == want {
			rep.alreadyOK++
			return nil
		}
		if dryRun {
			rep.fixed++
			return nil
		}
		if err := os.Chmod(path, want); err != nil {
			rep.failed++
			owner := ownerOf(info)
			rep.byOwner[owner] = append(rep.byOwner[owner], rel)
			return nil
		}
		rep.fixed++
		return nil
	})
	if walkErr != nil {
		log.Fatalf("walk %s: %v", storeDir, walkErr)
	}

	verb := "fixed"
	if dryRun {
		verb = "would fix"
	}
	fmt.Printf("  %-9s %d path(s)\n", verb, rep.fixed)
	fmt.Printf("  %-9s %d path(s) already correct\n", "ok", rep.alreadyOK)
	if rep.failed == 0 {
		if dryRun {
			fmt.Println("\ndry run — nothing changed")
		}
		return
	}

	fmt.Printf("  %-9s %d path(s) owned by someone else\n\n", "blocked", rep.failed)
	owners := make([]string, 0, len(rep.byOwner))
	for o := range rep.byOwner {
		owners = append(owners, o)
	}
	sort.Strings(owners)
	for _, o := range owners {
		paths := rep.byOwner[o]
		fmt.Printf("    %-26s %d path(s)   e.g. %s\n", o, len(paths), paths[0])
	}
	fmt.Println("\n  only the owner can chmod their own files. ask each of them to run:")
	fmt.Printf("    gappy fix-perms %s\n", storeDir)
	os.Exit(1)
}

// --- verify ----------------------------------------------------------------

// verifyReport is what a verify run found. problems and warnings are ready to
// print.
type verifyReport struct {
	blobs, corrupt, missing, orphaned, unreadable int
	charts, badCharts                             int
	leftovers                                     int
	problems, warnings                            []string
}

func (r *verifyReport) ok() bool {
	return r.corrupt+r.missing+r.unreadable+r.badCharts == 0
}

// verifyStore reads every blob and chart in the store, and checks that each
// image has all of its blobs.
func verifyStore(storeDir string) (*verifyReport, error) {
	entries, err := os.ReadDir(filepath.Join(storeDir, "blobs", "sha256"))
	if err != nil {
		return nil, fmt.Errorf("read blobs dir: %w", err)
	}
	idx, err := readStoreIndex(storeDir)
	if err != nil {
		return nil, err
	}

	rep := &verifyReport{}
	type file struct {
		name  string
		chart bool
		size  int64
	}
	var files []file
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		switch {
		case e.IsDir():
		case !isBlobName(e.Name()):
			rep.leftovers++
		default:
			f := file{name: e.Name()}
			if fi, err := e.Info(); err == nil {
				f.size = fi.Size()
			}
			present[e.Name()] = true
			files = append(files, f)
		}
	}
	rep.blobs = len(files)
	charts, _ := filepath.Glob(filepath.Join(storeDir, "helm", "*", "*.tgz"))
	for _, c := range charts {
		files = append(files, file{name: c, chart: true})
	}
	rep.charts = len(charts)

	// Largest first, so a big layer isn't left running alone at the end. A
	// disc is read one file at a time, where order doesn't matter.
	sort.Slice(files, func(i, j int) bool { return files[i].size > files[j].size })

	var mu sync.Mutex
	done := 0
	problem := func(format string, args ...any) {
		rep.problems = append(rep.problems, fmt.Sprintf(format, args...))
	}
	parallel(ioWorkers(storeDir), files, func(f file) {
		if f.chart {
			err := checkChart(f.name)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				rep.badCharts++
				rel, _ := filepath.Rel(storeDir, f.name)
				problem("CORRUPT  %s  (%v)", rel, err)
			}
			return
		}

		path := blobPath(storeDir, f.name)
		actual, err := sha256OfFile(path)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case os.IsPermission(err):
			// A blob we can't open is a permissions problem, not corruption —
			// saying "corrupt" here sends people looking for a bad transfer.
			owner := ""
			if fi, serr := os.Stat(path); serr == nil {
				owner = "  owned by " + ownerOf(fi)
			}
			rep.unreadable++
			problem("UNREADABLE  %s%s", f.name, owner)
		case err != nil:
			rep.corrupt++
			problem("ERROR    %s: %v", f.name, err)
		case actual != f.name:
			rep.corrupt++
			problem("CORRUPT  %s  (computed %s)", f.name, actual)
		}
		if done++; done%500 == 0 {
			fmt.Printf("  checked %d of %d blobs...\n", done, rep.blobs)
		}
	})

	referenced := map[string]bool{}
	reported := map[string]bool{}
	for _, t := range readTrees(storeDir, idx.Manifests) {
		for h := range t.blobs {
			referenced[h] = true
		}
		for _, d := range append(t.missing, t.absent...) {
			h := d.Digest.Hex
			// One that is there at the wrong size was reported as corrupt.
			if !present[h] && !reported[h] {
				reported[h] = true
				rep.missing++
				problem("MISSING  %s  needed by %s", d.Digest, splitRef(t.desc))
			}
		}
		if t.err != nil {
			rep.warnings = append(rep.warnings,
				fmt.Sprintf("WARNING  cannot check all of %s: %v", splitRef(t.desc), t.err))
		}
	}
	for h := range present {
		if !referenced[h] {
			rep.orphaned++
		}
	}
	sort.Strings(rep.problems)
	return rep, nil
}

func cmdVerify(storeDir string) {
	fmt.Printf("verifying %s\n", storeDir)
	rep, err := verifyStore(storeDir)
	if err != nil {
		log.Fatal(err)
	}
	for _, l := range append(rep.problems, rep.warnings...) {
		fmt.Printf("  %s\n", l)
	}

	fmt.Printf("\n  %d blobs  %d corrupt  %d missing  %d orphaned  %d unreadable\n",
		rep.blobs, rep.corrupt, rep.missing, rep.orphaned, rep.unreadable)
	if rep.charts > 0 {
		fmt.Printf("  %d charts  %d corrupt\n", rep.charts, rep.badCharts)
	}
	if rep.leftovers > 0 {
		fmt.Printf("  %d partial file(s) left by an interrupted write — harmless, gappy rmi clears them\n", rep.leftovers)
	}
	fmt.Println()

	if rep.unreadable > 0 {
		fmt.Printf("%d blob(s) could not be read — this is a permissions problem, not a bad\n", rep.unreadable)
		fmt.Printf("transfer. run: gappy fix-perms %s\n\n", storeDir)
	}
	if rep.corrupt+rep.badCharts > 0 {
		fmt.Printf("delete the corrupt file(s), then pack, join, or merge again to replace them.\n\n")
	}
	if !rep.ok() || len(rep.warnings) > 0 {
		fmt.Println("FAIL")
		os.Exit(1)
	}
	fmt.Println("ok")
}

// --- rmi -------------------------------------------------------------------

// findImage picks the index entry ref names, by ref name or digest. A digest
// can be shared by several tags of the same image — in that case it asks for
// the tag rather than guessing which entries to drop.
func findImage(descs []v1.Descriptor, ref string) (int, error) {
	byDigest := false
	hash, err := v1.NewHash(ref)
	if err == nil {
		byDigest = true
	}
	var found []int
	for i, d := range descs {
		if byDigest && d.Digest == hash || !byDigest && d.Annotations[refAnnotationKey] == ref {
			found = append(found, i)
		}
	}
	switch {
	case len(found) == 0:
		return 0, fmt.Errorf("no such image: %s", ref)
	case len(found) > 1 && byDigest:
		tags := make([]string, len(found))
		for i, f := range found {
			tags[i] = splitRef(descs[f])
		}
		return 0, fmt.Errorf("%s is tagged as %s — remove one of those tags instead", ref, strings.Join(tags, ", "))
	}
	return found[0], nil
}

// removeImage drops ref from index.json and returns the entry it removed. A
// ref name listed more than once, as older versions could leave it, goes
// entirely.
func removeImage(storeDir, ref string) (v1.Descriptor, error) {
	var removed v1.Descriptor
	var findErr error
	err := updateIndex(storeDir, func(descs []v1.Descriptor) []v1.Descriptor {
		i, err := findImage(descs, ref)
		if err != nil {
			findErr = err
			return descs
		}
		removed = descs[i]
		refName := removed.Annotations[refAnnotationKey]
		return slices.DeleteFunc(descs, func(d v1.Descriptor) bool {
			return d.Annotations[refAnnotationKey] == refName && (refName != "" || d.Digest == removed.Digest)
		})
	})
	return removed, errors.Join(findErr, err)
}

// cmdRmi removes an image (by ref name or digest) from the store, then
// deletes any blobs that are no longer referenced by a remaining image —
// mirroring `docker rmi`'s all-in-one semantics rather than requiring a
// separate gc step.
func cmdRmi(storeDir, ref string) {
	useStore(storeDir)
	removed, err := removeImage(storeDir, ref)
	if err != nil {
		log.Fatal(err)
	}
	name := removed.Annotations[refAnnotationKey]
	if name == "" {
		name = removed.Digest.String()
	}
	fmt.Printf("removed %s (%s)\n", name, removed.Digest)

	freed, n, err := gcOrphanedBlobs(storeDir)
	if err != nil {
		log.Fatalf("its blobs were kept: %v", err)
	}
	if n > 0 {
		fmt.Printf("freed %s (%d blobs)\n", humanBytes(freed), n)
	}
}

// leftoverAge is how old a partial file must be before gc takes it for
// abandoned. A younger one may belong to a pack or push that is still running.
const leftoverAge = 24 * time.Hour

// gcOrphanedBlobs deletes every blob under storeDir that is no longer
// reachable from index.json, returning the bytes and blob count freed. It
// deletes nothing when a manifest can't be read, because there is no telling
// which blobs that image still needs.
func gcOrphanedBlobs(storeDir string) (freed int64, removed int, err error) {
	var unreadable []error
	referenced, err := loadReferencedBlobs(storeDir, func(d v1.Descriptor, err error) {
		unreadable = append(unreadable, fmt.Errorf("cannot tell which blobs %s needs: %w", splitRef(d), err))
	})
	if err != nil {
		return 0, 0, err
	}
	if len(unreadable) > 0 {
		return 0, 0, errors.Join(unreadable...)
	}

	blobsDir := filepath.Join(storeDir, "blobs", "sha256")
	entries, err := os.ReadDir(blobsDir)
	if err != nil {
		return 0, 0, fmt.Errorf("read blobs dir: %w", err)
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := referenced[e.Name()]; ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !isBlobName(e.Name()) && time.Since(info.ModTime()) < leftoverAge {
			continue
		}
		if err := os.Remove(filepath.Join(blobsDir, e.Name())); err != nil {
			log.Printf("warning: failed to remove blob %s: %v", e.Name(), err)
			continue
		}
		freed += info.Size()
		removed++
	}
	return freed, removed, nil
}

// --- split -----------------------------------------------------------------

// Rated capacities minus ~5 % for UDF filesystem overhead.
var discPresets = map[string]int64{
	"dvd":   4_400_000_000,  // DVD-5  (4.7 GB rated)
	"dvd9":  8_075_000_000,  // DVD-9  (8.5 GB rated)
	"bd25":  23_750_000_000, // BD-25  single-layer Blu-ray
	"bd50":  47_500_000_000, // BD-50  dual-layer Blu-ray
	"bd100": 95_000_000_000, // BD-100 BDXL
}

func parseSplitSize(s string) (int64, error) {
	lower := strings.ToLower(strings.TrimSpace(s))
	if n, ok := discPresets[lower]; ok {
		return n, nil
	}
	for _, p := range []struct {
		suf  string
		mult int64
	}{
		{"gib", 1 << 30},
		{"mib", 1 << 20},
		{"tib", 1 << 40},
		{"gb", 1_000_000_000},
		{"mb", 1_000_000},
		{"tb", 1_000_000_000_000},
		{"g", 1_000_000_000},
		{"m", 1_000_000},
		{"t", 1_000_000_000_000},
	} {
		if strings.HasSuffix(lower, p.suf) {
			f, err := strconv.ParseFloat(strings.TrimSuffix(lower, p.suf), 64)
			n := int64(f * float64(p.mult))
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("invalid size %q", s)
			}
			return n, nil
		}
	}
	n, err := strconv.ParseInt(lower, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n, nil
}

// splitItem is one thing that can't be spread over two discs: an image with
// all its blobs, or a chart archive.
type splitItem struct {
	label string
	desc  *v1.Descriptor // nil for a chart
	chart string         // path under the store, for a chart
	blobs blobMap        // for a chart, just its path and size
	total int64
}

type discVol struct {
	items []splitItem
	blobs blobMap
	used  int64
}

// marginalCost is the extra bytes needed to place newBlobs on this disc
// (blobs already present are free).
func (dv *discVol) marginalCost(newBlobs blobMap) int64 {
	extra := int64(0)
	for h, sz := range newBlobs {
		if _, ok := dv.blobs[h]; !ok {
			extra += sz
		}
	}
	return extra
}

func (dv *discVol) place(it splitItem) {
	dv.used += dv.marginalCost(it.blobs)
	dv.items = append(dv.items, it)
	maps.Copy(dv.blobs, it.blobs)
}

func (dv *discVol) labels() []string {
	out := make([]string, len(dv.items))
	for i, it := range dv.items {
		out[i] = it.label
	}
	return out
}

// discMeta is the .gappy-disc file that says which disc of the set this is.
type discMeta struct {
	Total  int      `json:"total"`
	Index  int      `json:"index"`
	Bytes  int64    `json:"bytes"`
	Images []string `json:"images"`
}

const discMetaFile = ".gappy-disc"

func writeDisc(storeDir, discDir string, vol *discVol, discIdx, total int) error {
	if err := perm.mkdirAll(filepath.Join(discDir, "blobs", "sha256")); err != nil {
		return err
	}
	if err := writeStoreFile(filepath.Join(discDir, "oci-layout"), []byte(ociLayoutJSON)); err != nil {
		return err
	}

	descs := []v1.Descriptor{}
	var todo []copyJob
	for _, it := range vol.items {
		if it.desc != nil {
			descs = append(descs, *it.desc)
			continue
		}
		dst := filepath.Join(discDir, it.chart)
		if err := perm.mkdirAll(filepath.Join(discDir, "helm")); err != nil {
			return err
		}
		if err := perm.mkdirAll(filepath.Dir(dst)); err != nil {
			return err
		}
		todo = append(todo, copyJob{filepath.Join(storeDir, it.chart), dst})
	}
	for name := range vol.blobs {
		if isBlobName(name) {
			todo = append(todo, copyJob{blobPath(storeDir, name), blobPath(discDir, name)})
		}
	}
	if err := copyAll(storeDir, discDir, todo); err != nil {
		return err
	}

	if err := writeStoreIndex(discDir, descs); err != nil {
		return err
	}
	meta, err := json.MarshalIndent(discMeta{
		Total:  total,
		Index:  discIdx,
		Bytes:  vol.used,
		Images: vol.labels(),
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeStoreFile(filepath.Join(discDir, discMetaFile), meta)
}

// splitItems lists everything in the store that has to go on a disc. It fails
// on an image that is missing blobs, which would be useless on the far side.
func splitItems(storeDir string) ([]splitItem, error) {
	storeIdx, err := readStoreIndex(storeDir)
	if err != nil {
		return nil, err
	}
	var items []splitItem
	var broken []error
	for _, t := range readTrees(storeDir, storeIdx.Manifests) {
		if err := t.problem(); err != nil {
			broken = append(broken, fmt.Errorf("%s: %w", splitRef(t.desc), err))
			continue
		}
		items = append(items, splitItem{label: splitRef(t.desc), desc: &t.desc, blobs: t.blobs, total: t.size()})
	}
	if len(broken) > 0 {
		return nil, fmt.Errorf("the store has incomplete images — pack them again or gappy rmi them:\n%w", errors.Join(broken...))
	}
	charts, err := storeCharts(storeDir)
	if err != nil {
		return nil, err
	}
	for _, c := range charts {
		items = append(items, splitItem{label: c.rel, chart: c.rel, blobs: blobMap{c.rel: c.size}, total: c.size})
	}
	return items, nil
}

// packDiscs assigns items to as few discs as first-fit decreasing manages,
// counting blobs that items share only once per disc.
func packDiscs(items []splitItem, discSize int64) []*discVol {
	sort.SliceStable(items, func(i, j int) bool { return items[i].total > items[j].total })
	var vols []*discVol
next:
	for _, it := range items {
		for _, vol := range vols {
			if vol.used <= discSize && vol.used+vol.marginalCost(it.blobs) <= discSize {
				vol.place(it)
				continue next
			}
		}
		vol := &discVol{blobs: make(blobMap)}
		vol.place(it)
		vols = append(vols, vol)
	}
	return vols
}

func cmdSplit(format, storeDir, outDir string) {
	useStore(storeDir)
	discSize, err := parseSplitSize(format)
	if err != nil {
		log.Fatalf("unknown disc format %q — use dvd, dvd9, bd25, bd50, bd100, or a size like 4.7GB", format)
	}

	items, err := splitItems(storeDir)
	if err != nil {
		log.Fatal(err)
	}
	if len(items) == 0 {
		log.Fatal("store is empty — nothing to split")
	}
	images := 0
	for _, it := range items {
		if it.desc != nil {
			images++
		}
		if it.total > discSize {
			fmt.Printf("WARNING: %s (%.2f GB) exceeds disc capacity (%.2f GB) — it will get its own disc\n",
				it.label, float64(it.total)/1e9, float64(discSize)/1e9)
		}
	}
	vols := packDiscs(items, discSize)

	// Discs from an earlier split would mix with these, and join takes disc-*.
	if old, _ := filepath.Glob(filepath.Join(outDir, "disc-[0-9][0-9][0-9]*")); len(old) > 0 {
		log.Fatalf("%s already exists — remove the old discs or name another output directory", old[0])
	}
	if err := perm.mkdirAll(outDir); err != nil {
		log.Fatalf("mkdir %s: %v", outDir, err)
	}

	fmt.Printf("splitting %d image(s) and %d chart(s) across %d disc(s) [%s / %.2f GB each]\n\n",
		images, len(items)-images, len(vols), strings.ToUpper(format), float64(discSize)/1e9)

	for i, vol := range vols {
		discDir := filepath.Join(outDir, fmt.Sprintf("disc-%03d", i+1))
		if err := writeDisc(storeDir, discDir, vol, i+1, len(vols)); err != nil {
			log.Fatalf("write %s: %v", discDir, err)
		}
		fmt.Printf("  disc-%03d  %5.2f GB  %s\n",
			i+1, float64(vol.used)/1e9, strings.Join(vol.labels(), ", "))
	}

	fmt.Printf("\nburn each disc-%03d/ directory to a disc.\n", 1)
	if len(vols) > 1 {
		fmt.Printf("to rejoin after transport: gappy join <out-store> %s/disc-*\n", outDir)
	}
}

// --- join ------------------------------------------------------------------

// cmdJoin adds disc volumes to outDir. What outDir already holds stays, so
// discs can go in one at a time through a single drive.
func cmdJoin(outDir string, discDirs []string) {
	useStore(outDir)
	if err := joinDiscs(outDir, discDirs); err != nil {
		log.Fatal(err)
	}
}

func joinDiscs(outDir string, discDirs []string) error {
	if err := ensureStore(outDir); err != nil {
		return err
	}

	seenDisc := make(map[int]bool)
	discTotal := 0
	var st mergeStats
	for _, discDir := range discDirs {
		idx, err := readStoreIndex(discDir)
		if err != nil {
			return err
		}
		var meta discMeta
		if data, err := os.ReadFile(filepath.Join(discDir, discMetaFile)); err == nil && json.Unmarshal(data, &meta) == nil {
			seenDisc[meta.Index] = true
			discTotal = max(discTotal, meta.Total)
		}

		entries, err := os.ReadDir(filepath.Join(discDir, "blobs", "sha256"))
		if err != nil {
			return fmt.Errorf("read blobs from %s: %w", discDir, err)
		}
		var todo []copyJob
		for _, e := range entries {
			if !isBlobName(e.Name()) {
				continue
			}
			src, dst := blobPath(discDir, e.Name()), blobPath(outDir, e.Name())
			if !sameSize(src, dst) {
				todo = append(todo, copyJob{src, dst})
			}
		}
		if err := copyAll(discDir, outDir, todo); err != nil {
			return fmt.Errorf("join: %w", err)
		}
		if err := mergeCharts(outDir, discDir, false, &st); err != nil {
			return fmt.Errorf("join charts from %s: %w", discDir, err)
		}

		// Record each disc as it completes, so an interrupted join keeps the
		// discs it got through.
		if err := updateIndex(outDir, func(descs []v1.Descriptor) []v1.Descriptor {
			out, _ := foldIndex(descs, idx.Manifests)
			return out
		}); err != nil {
			return fmt.Errorf("write index.json: %w", err)
		}
		fmt.Printf("  %s  %d image(s)  +%d blob(s)\n", discDir, len(idx.Manifests), len(todo))
	}

	idx, err := readStoreIndex(outDir)
	if err != nil {
		return err
	}
	fmt.Printf("\nmerged → %s  (%d image(s) total)\n", outDir, len(idx.Manifests))
	if len(seenDisc) < discTotal {
		fmt.Printf("\nnote: this was %d of the %d discs in the set. join the rest the same way.\n",
			len(seenDisc), discTotal)
	}
	var broken []error
	for _, t := range readTrees(outDir, idx.Manifests) {
		if err := t.problem(); err != nil {
			broken = append(broken, fmt.Errorf("  %s: %w", splitRef(t.desc), err))
		}
	}
	if len(broken) > 0 {
		return fmt.Errorf("incomplete images in %s:\n%w", outDir, errors.Join(broken...))
	}
	return nil
}

// sameSize reports whether a and b both exist with the same size. For blobs,
// which are named by digest, that means b needn't be copied again.
func sameSize(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && fa.Size() == fb.Size()
}

// --- merge -----------------------------------------------------------------

// mergeStats tallies one `gappy merge` run across every incremental store.
type mergeStats struct {
	added, updated, unchanged  int
	blobsAdded, blobsPresent   int
	chartsAdded, chartsPresent int
	blobBytes, chartBytes      int64
	// planned holds blobs a dry run would have copied by now.
	planned map[string]bool
	// broken describes incoming images that were left out.
	broken []string
}

// extractDryRun pulls a -n/--dry-run flag out of a subcommand's positional
// args, which Go's flag package stops parsing at.
func extractDryRun(args []string) ([]string, bool) {
	rest := make([]string, 0, len(args))
	dry := false
	for _, a := range args {
		switch a {
		case "-n", "-dry-run", "--dry-run":
			dry = true
		default:
			rest = append(rest, a)
		}
	}
	return rest, dry
}

// cmdMerge folds one or more incremental stores into baseDir in place — a left
// join, with baseDir as the side that survives and gets written to. Only the
// increments are read, so merging a 2 GB delta into a 500 GB base moves 2 GB.
//
// Blobs are content-addressed, so de-duplication is a digest check. Index
// entries de-duplicate on (ref name, digest): an entry whose ref name already
// exists in the base with a different digest replaces it, matching what `pack`
// does when a tag moves. Chart archives de-duplicate on path, matching
// `pack-charts`.
//
// An incoming image with blobs that neither store holds is left out, so it
// can't replace a good one in the base. The rest still merge.
func cmdMerge(baseDir string, incDirs []string, dryRun bool) {
	useStore(baseDir)
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		log.Fatalf("resolve %s: %v", baseDir, err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "index.json")); err != nil {
		log.Fatalf("%s is not an OCI store (no index.json) — use gappy join to build a fresh store from parts", baseDir)
	}
	baseIdx, err := readStoreIndex(baseDir)
	if err != nil {
		log.Fatal(err)
	}
	for _, incDir := range incDirs {
		incAbs, err := filepath.Abs(incDir)
		if err != nil {
			log.Fatalf("resolve %s: %v", incDir, err)
		}
		if incAbs == baseAbs || sameDir(baseDir, incDir) {
			log.Fatalf("%s and %s are the same store", incDir, baseDir)
		}
	}
	if !dryRun {
		if err := perm.mkdirAll(filepath.Join(baseDir, "blobs", "sha256")); err != nil {
			log.Fatalf("mkdir blobs: %v", err)
		}
	}

	fmt.Printf("merging %d store(s) into %s\n", len(incDirs), baseDir)

	st := mergeStats{planned: map[string]bool{}}
	descs := baseIdx.Manifests
	for _, incDir := range incDirs {
		fmt.Printf("\n  %s\n", incDir)
		if descs, err = mergeStore(baseDir, incDir, descs, dryRun, &st); err != nil {
			log.Fatalf("merge %s: %v", incDir, err)
		}
	}

	fmt.Printf("\n  images  +%d added  ~%d updated  =%d unchanged\n", st.added, st.updated, st.unchanged)
	fmt.Printf("  blobs   +%d (%s)  %d already present\n",
		st.blobsAdded, humanBytes(st.blobBytes), st.blobsPresent)
	if st.chartsAdded+st.chartsPresent > 0 {
		fmt.Printf("  charts  +%d (%s)  %d already present\n",
			st.chartsAdded, humanBytes(st.chartBytes), st.chartsPresent)
	}
	if dryRun {
		fmt.Printf("\ndry run — %s not modified\n", baseDir)
	} else {
		fmt.Printf("\nmerged → %s  (%d image(s) total)\n", baseDir, len(descs))
	}
	if len(st.broken) > 0 {
		fmt.Printf("\nleft out %d incomplete image(s):\n", len(st.broken))
		for _, b := range st.broken {
			fmt.Printf("  %s\n", b)
		}
		os.Exit(1)
	}
}

func sameDir(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// indexChange is what happened to one incoming entry in foldIndex.
type indexChange struct {
	desc v1.Descriptor
	kind byte // '+' added, '~' replaced old, '=' already there
	old  v1.Hash
}

// foldIndex adds inc to base. Entries match on ref name, and one that already
// exists with another digest is replaced in place. An untagged entry has only
// its digest to go by.
func foldIndex(base, inc []v1.Descriptor) ([]v1.Descriptor, []indexChange) {
	out := slices.Clone(base)
	byRef := make(map[string]int, len(out))
	digests := make(map[v1.Hash]bool, len(out))
	for i, d := range out {
		if ref := d.Annotations[refAnnotationKey]; ref != "" {
			byRef[ref] = i
		}
		digests[d.Digest] = true
	}

	changes := make([]indexChange, 0, len(inc))
	for _, d := range inc {
		ref := d.Annotations[refAnnotationKey]
		i, tagged := byRef[ref]
		switch {
		case ref == "" && digests[d.Digest], tagged && out[i].Digest == d.Digest:
			changes = append(changes, indexChange{desc: d, kind: '='})
			continue
		case tagged:
			changes = append(changes, indexChange{desc: d, kind: '~', old: out[i].Digest})
			out[i] = d
		default:
			changes = append(changes, indexChange{desc: d, kind: '+'})
			if ref != "" {
				byRef[ref] = len(out)
			}
			out = append(out, d)
		}
		digests[d.Digest] = true
	}
	return out, changes
}

// mergeStore folds a single incremental store into the base: blobs first, then
// charts, then index.json, so the store never points at blobs still in flight.
// descs is the base index so far, which a dry run doesn't write. It returns
// the index with incDir's images added.
func mergeStore(baseDir, incDir string, descs []v1.Descriptor, dryRun bool, st *mergeStats) ([]v1.Descriptor, error) {
	var incIdx ociIndexJSON
	if _, err := os.Stat(filepath.Join(incDir, "index.json")); err == nil {
		incIdx, err = readStoreIndex(incDir)
		if err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(filepath.Join(incDir, "helm")); err != nil {
		return nil, errors.New("not a gappy store (no index.json, no helm/)")
	}

	// Walk every incremental manifest for its blobs, including ones whose index
	// entry turns out to be unchanged — that way a base missing a blob it
	// already indexes gets healed rather than staying broken.
	wanted := make(blobMap)
	var good []v1.Descriptor
	for _, t := range readTrees(incDir, incIdx.Manifests) {
		// An increment may lean on blobs it knows the base has.
		t.missing = slices.DeleteFunc(t.missing, func(d v1.Descriptor) bool {
			if !hasBlob(baseDir, d) || isManifestType(d.MediaType) {
				return false
			}
			delete(t.blobs, d.Digest.Hex) // incDir's copy is the wrong size
			return true
		})
		if err := t.problem(); err != nil {
			st.broken = append(st.broken, fmt.Sprintf("%s in %s: %v", splitRef(t.desc), incDir, err))
			fmt.Printf("    ! %s: %v\n", splitRef(t.desc), err)
			continue
		}
		good = append(good, t.desc)
		maps.Copy(wanted, t.blobs)
	}

	out, changes := foldIndex(descs, good)
	for _, c := range changes {
		ref := splitRef(c.desc)
		switch c.kind {
		case '=':
			st.unchanged++
			fmt.Printf("    = %s\n", ref)
		case '~':
			st.updated++
			fmt.Printf("    ~ %-44s %s → %s\n", ref, shortDigest(c.old), shortDigest(c.desc.Digest))
		case '+':
			st.added++
			fmt.Printf("    + %-44s %s\n", ref, shortDigest(c.desc.Digest))
		}
	}

	if err := mergeBlobs(baseDir, incDir, wanted, dryRun, st); err != nil {
		return nil, err
	}
	if err := mergeCharts(baseDir, incDir, dryRun, st); err != nil {
		return nil, fmt.Errorf("charts: %w", err)
	}
	if dryRun || len(good) == 0 {
		return out, nil
	}
	return out, updateIndex(baseDir, func(now []v1.Descriptor) []v1.Descriptor {
		out, _ = foldIndex(now, good)
		return out
	})
}

// mergeBlobs copies the blobs in wanted that the base store does not already
// hold. Blobs are content-addressed, so a digest already present at the right
// size is skipped.
func mergeBlobs(baseDir, incDir string, wanted blobMap, dryRun bool, st *mergeStats) error {
	var todo []copyJob
	var bytes int64
	for hex, size := range wanted {
		dst := blobPath(baseDir, hex)
		if fi, err := os.Stat(dst); st.planned[hex] || err == nil && fi.Size() == size {
			st.blobsPresent++
			continue
		}
		todo = append(todo, copyJob{blobPath(incDir, hex), dst})
		bytes += size
		if dryRun {
			st.planned[hex] = true
		}
	}
	st.blobsAdded += len(todo)
	st.blobBytes += bytes

	if len(todo) == 0 || dryRun {
		return nil
	}
	fmt.Printf("    copying %d blob(s), %s\n", len(todo), humanBytes(bytes))
	return copyAll(incDir, baseDir, todo)
}

// chartFile is one file under a store's helm/ directory.
type chartFile struct {
	rel  string // path from the store root
	size int64
}

func storeCharts(storeDir string) ([]chartFile, error) {
	root := filepath.Join(storeDir, "helm")
	if _, err := os.Stat(root); err != nil {
		return nil, nil
	}
	var out []chartFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), tmpPrefix) {
			return err
		}
		rel, err := filepath.Rel(storeDir, path)
		if err != nil {
			return err
		}
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		out = append(out, chartFile{rel, fi.Size()})
		return nil
	})
	return out, err
}

// mergeCharts copies Helm archives under incDir/helm that the base store does
// not already have. Charts are identified by their path
// (repo/name-version.tgz), so one already in the base is left alone — the same
// rule pack-charts applies when it finds a chart on disk.
func mergeCharts(baseDir, incDir string, dryRun bool, st *mergeStats) error {
	charts, err := storeCharts(incDir)
	if err != nil {
		return err
	}
	var todo []copyJob
	for _, c := range charts {
		dst := filepath.Join(baseDir, c.rel)
		if fi, err := os.Stat(dst); err == nil {
			st.chartsPresent++
			if fi.Size() != c.size {
				fmt.Printf("    ! %s differs between the stores — kept the one in %s\n", filepath.ToSlash(c.rel), baseDir)
			}
			continue
		}
		st.chartsAdded++
		st.chartBytes += c.size
		fmt.Printf("    + %s\n", filepath.ToSlash(c.rel))
		if dryRun {
			continue
		}
		if err := perm.mkdirAll(filepath.Join(baseDir, "helm")); err != nil {
			return err
		}
		if err := perm.mkdirAll(filepath.Dir(dst)); err != nil {
			return err
		}
		todo = append(todo, copyJob{filepath.Join(incDir, c.rel), dst})
	}
	return copyAll(incDir, baseDir, todo)
}
