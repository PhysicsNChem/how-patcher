// Package place puts what work/fetch downloaded where the parts of hao read it: at the paths of hao's input rows
// (release/inputs), each row checked as every build checks it.
package place

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/work"
)

// Row is one input: a file or folder a build reads, and what it must hold.
type Row struct {
	Name   string
	SHA256 string // of the file, or over the folder (hashRow); "-" for a file the checkout itself pins
	Path   string

	source  string // where the row is written, for messages
	only    []string
	without []string
	checks  []check
	err     error // what is wrong with those lines; it matters when the row is used
}

// check is a row's "# check: KIND key=value ..." line.
type check struct {
	kind   string
	values map[string]string
}

// class is what release/release-classes.json says about a row: how its download becomes the row.
type class struct {
	Include      []string `json:"include"`
	SourceSHA256 string   `json:"source_sha256"`
	Unpack       *struct {
		Strip int    `json:"strip"`
		Into  string `json:"into"`
	} `json:"unpack"`
	Made []madeFile `json:"made_on_mac_files"`
}

// madeFile is a file of a row this Mac adds: made by a producer, or a plain copy out of another row.
type madeFile struct {
	Path      string `json:"path"`
	FromRow   string `json:"from_row"`
	PathInRow string `json:"path_in_row"`
	Producer  string `json:"producer"`
}

func (m madeFile) label() string {
	if m.Producer != "" {
		return m.Producer
	}
	return "a copy out of row " + m.FromRow
}

// Tree is a hao tree as rows see it.
type Tree struct {
	top     string
	classes map[string]class
	locks   []map[string]Row // searched in this order
}

// OpenTree reads the rows of the hao tree at TOP for ASSEMBLY (release/assemblies): those of its macOS 27 build, then
// of its Tahoe build, then the common ones.
func OpenTree(top, assembly string) (*Tree, error) {
	t, err := newTree(top)
	if err != nil {
		return nil, err
	}
	if !plain(assembly) {
		return nil, fmt.Errorf("the assembly %q is not a plain name", assembly)
	}
	var a struct {
		Golden string `json:"golden_build"`
		Donor  string `json:"donor_build"`
	}
	b, err := os.ReadFile(filepath.Join(t.top, "profiles", assembly+".json"))
	if err != nil {
		if lb, lerr := os.ReadFile(filepath.Join(t.top, "store", "profiles", assembly+".json")); lerr == nil {
			b, err = lb, nil
		}
	}
	if err == nil {
		err = json.Unmarshal(b, &a)
	}
	if err == nil && (!plain(a.Golden) || !plain(a.Donor)) {
		err = fmt.Errorf("assembly %s does not name its builds", assembly)
	}
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"golden/" + a.Golden, a.Donor, "common"} {
		rows, err := t.Rows(filepath.Join(t.top, "release", "inputs", d))
		if err != nil {
			return nil, err
		}
		t.locks = append(t.locks, rows)
	}
	return t, nil
}

func newTree(top string) (*Tree, error) {
	top, err := filepath.Abs(top)
	if err != nil {
		return nil, err
	}
	var c struct {
		Rows map[string]class `json:"rows"`
	}
	b, err := os.ReadFile(filepath.Join(top, "release", "release-classes.json"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	return &Tree{top: top, classes: c.Rows}, err
}

// Find is the row NAME, from the first folder that has it.
func (t *Tree) Find(name string) (Row, bool) {
	for _, rows := range t.locks {
		if r, ok := rows[name]; ok {
			return r, true
		}
	}
	return Row{}, false
}

var (
	checkLine   = regexp.MustCompile(`^#\s*check:`)
	checkForm   = regexp.MustCompile(`^#\s*check:\s*(\S+)((?:\s+[a-z_0-9]+=\S+)*)\s*$`)
	scopeLine       = regexp.MustCompile(`^#\s*hash:\s*release-files(\s|$)`)
	payloadOnlyLine = regexp.MustCompile(`^#\s*hash:\s*payload-only(\s|$)`)
	withoutLine     = regexp.MustCompile(`^#\s*hash:\s*without\s+(\S.*?)\s*$`)
)

// Rows reads the rows of LOCK: a folder with a file for each row ("SHA256-or-- PATH"), or one file with a row on each line
// ("NAME SHA256-or-- PATH").
func (t *Tree) Rows(lock string) (map[string]Row, error) {
	out := map[string]Row{}
	st, err := os.Stat(lock)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		lines, err := readLines(lock)
		if err != nil {
			return nil, err
		}
		for _, l := range lines {
			f := fields(l)
			switch {
			case len(f) == 0:
				continue
			case len(f) != 3:
				return nil, fmt.Errorf("%s: bad row %q (want NAME SHA256|- PATH)", lock, strings.Join(f, " "))
			case out[f[0]].Name != "":
				return nil, fmt.Errorf("%s: row %s twice", lock, f[0])
			}
			out[f[0]] = Row{Name: f[0], SHA256: f[1], Path: t.resolve(f[2]), source: lock}
		}
		return out, nil
	}
	names, err := os.ReadDir(lock)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if strings.HasPrefix(n.Name(), ".") {
			continue
		}
		r, err := t.row(lock, n.Name())
		if err != nil {
			return nil, err
		}
		out[r.Name] = r
	}
	return out, nil
}

// row reads the row file LOCK/NAME, with the comment lines that say how it is checked.
func (t *Tree) row(lock, name string) (Row, error) {
	file := filepath.Join(lock, name)
	lines, err := readLines(file)
	if err != nil {
		return Row{}, err
	}
	var data [][]string
	r := Row{Name: name, source: lock}
	for _, l := range lines {
		if f := fields(l); len(f) > 0 {
			data = append(data, f)
		}
		if checkLine.MatchString(l) {
			m := checkForm.FindStringSubmatch(l)
			if m == nil {
				r.err = fmt.Errorf("%s: bad check line %q (want # check: KIND key=value ...)", file, strings.TrimSpace(l))
				continue
			}
			c := check{m[1], map[string]string{}}
			for _, kv := range strings.Fields(m[2]) {
				k, v, _ := strings.Cut(kv, "=")
				c.values[k] = v
			}
			r.checks = append(r.checks, c)
		}
		if m := withoutLine.FindStringSubmatch(l); m != nil {
			names, _, _ := strings.Cut(m[1], "#")
			r.without = append(r.without, strings.Fields(names)...)
		}
		if payloadOnlyLine.MatchString(l) && r.only == nil {
			// Hash only payload/ bytes so prose edits in build.json or manifest.json never invalidate a build.
			r.only = []string{"payload"}
		}
		if scopeLine.MatchString(l) && r.only == nil {
			// The sha256 covers what a release can give another Mac: its published files and the ones made there.
			c := t.classes[name]
			if len(c.Include) == 0 {
				r.err = fmt.Errorf("%s: \"# hash: release-files\", but release-classes.json gives %s no include list", file, name)
				continue
			}
			r.only = slices.Clone(c.Include)
			for _, m := range c.Made {
				r.only = append(r.only, m.Path)
			}
		}
	}
	if len(data) != 1 || len(data[0]) != 2 {
		return Row{}, fmt.Errorf("%s: want one line SHA256|- PATH", file)
	}
	r.SHA256, r.Path = data[0][0], t.resolve(data[0][1])
	return r, nil
}

func readLines(file string) ([]string, error) {
	b, err := os.ReadFile(file)
	return strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), err
}

// fields are a line's words before its comment.
func fields(line string) []string {
	data, _, _ := strings.Cut(line, "#")
	return strings.Fields(data)
}

// resolve is a row's path: ~ is the home folder, and a relative path starts at the tree.
func (t *Tree) resolve(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(t.top, p)
}

func plain(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// entry is one thing a folder's sha256 covers.
type entry struct {
	rel  string
	mode uint32 // permission bits, set-id bits with them
	body string // "dir", "link TARGET", or "" for a file, whose sha256 it is
	size int64
}

// covers reports that PATHS has REL or a folder above it.
func covers(paths []string, rel string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return rel == p || strings.HasPrefix(rel, strings.TrimRight(p, "/")+"/") })
}

// entries are what R's sha256 covers in the folder TOP, in the order it covers them: each folder's own entries by name,
// then each of its folders.
func (r Row) entries(top string) ([]entry, error) {
	var out []entry
	var walk func(rel string) error
	walk = func(dir string) error {
		names, err := os.ReadDir(filepath.Join(top, dir))
		if err != nil {
			return err
		}
		var below []string
		for _, n := range names {
			rel := filepath.Join(dir, n.Name())
			var st unix.Stat_t
			if err := unix.Lstat(filepath.Join(top, rel), &st); err != nil {
				return &fs.PathError{Op: "lstat", Path: filepath.Join(top, rel), Err: err}
			}
			e := entry{rel: rel, mode: uint32(st.Mode) & 0o7777}
			kind := st.Mode & unix.S_IFMT
			if kind == unix.S_IFDIR {
				below = append(below, rel)
			}
			above := slices.ContainsFunc(r.only, func(p string) bool { return strings.HasPrefix(p, rel+"/") })
			if r.only != nil && !above && !covers(r.only, rel) || covers(r.without, rel) {
				continue
			}
			switch kind {
			case unix.S_IFDIR:
				e.body = "dir"
			case unix.S_IFLNK:
				target, err := os.Readlink(filepath.Join(top, rel))
				if err != nil {
					return err
				}
				e.body = "link " + target
			case unix.S_IFREG:
				e.size = st.Size
			default:
				return fmt.Errorf("%s: not a file, folder or symlink", filepath.Join(top, rel))
			}
			out = append(out, e)
		}
		for _, d := range below {
			if err := walk(d); err != nil {
				return err
			}
		}
		return nil
	}
	return out, walk("")
}

// size is how many bytes hashing R reads; 0 when it is not there.
func (r Row) size() (n int64) {
	st, err := os.Stat(r.Path)
	if err != nil {
		return 0
	}
	if !st.IsDir() {
		return st.Size()
	}
	es, _ := r.entries(r.Path)
	for _, e := range es {
		n += e.size
	}
	return n
}

// hashRow is what R's sha256 column says about the file or folder at PATH: a file's sha256; over a folder, a line for
// each entry with its name, its permission bits and its sha256, link target or "dir". Owners and times are not in it.
func (r Row) hashRow(ctx context.Context, path string, count func(int64)) (string, error) {
	return r.hashWith(ctx, path, nil, nil, count)
}

// hashWith is hashRow with the sha256 of the files in KNOWN (by path below the folder) taken as they are, not read.
// When COLLECT is non-nil, each regular file's sha256 is stored there by path below the folder.
func (r Row) hashWith(ctx context.Context, path string, known, collect map[string]string, count func(int64)) (string, error) {
	if st, err := os.Stat(path); err != nil {
		return "", err
	} else if !st.IsDir() {
		sum, err := work.HashFile(ctx, nil, path, count)
		if err == nil && collect != nil {
			collect[""] = sum
		}
		return sum, err
	}
	es, err := r.entries(path)
	if err != nil {
		return "", err
	}
	sums := make([]string, len(es))
	var need []int
	for i, e := range es {
		if e.body != "" {
			continue
		}
		if sum, ok := known[e.rel]; ok {
			sums[i] = sum
			continue
		}
		need = append(need, i)
	}
	if len(need) > 0 {
		var countMu sync.Mutex
		var safeCount func(int64)
		if count != nil {
			safeCount = func(n int64) {
				countMu.Lock()
				count(n)
				countMu.Unlock()
			}
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(min(runtime.GOMAXPROCS(0), 8))
		for _, idx := range need {
			rel := es[idx].rel
			g.Go(func() error {
				sum, err := work.HashFile(gctx, nil, filepath.Join(path, rel), safeCount)
				if err != nil {
					return err
				}
				sums[idx] = sum
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return "", err
		}
	}
	h := sha256.New()
	for i, e := range es {
		if e.body == "" {
			sum := sums[i]
			if collect != nil {
				collect[e.rel] = sum
			}
			e.body = "file " + sum
		}
		work.TreeHashLine(h, e.rel, e.mode, e.body)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Check refuses R unless its path holds what its sha256 and its check lines say.
func (r Row) Check(ctx context.Context, count func(int64)) error {
	_, err := r.check(ctx, false, count)
	return err
}

// CheckWithSums verifies R like Check and also returns the SHA-256 of every regular file hashed during verification
// (keyed by slash-separated path relative to R.Path, or "" for a single-file row).
func (r Row) CheckWithSums(ctx context.Context, count func(int64)) (map[string]string, error) {
	return r.check(ctx, true, count)
}

func (r Row) check(ctx context.Context, collectAll bool, count func(int64)) (map[string]string, error) {
	if r.err != nil {
		return nil, r.err
	}
	var sums map[string]string
	if r.SHA256 != "-" {
		if _, err := os.Stat(r.Path); err != nil {
			return nil, fmt.Errorf("%s: %s is not there (%s)", r.source, r.Path, r.Name)
		}
		if collectAll || len(r.checks) > 0 {
			sums = map[string]string{}
		}
		got, err := r.hashWith(ctx, r.Path, nil, sums, count)
		if err != nil {
			return nil, err
		}
		if got != r.SHA256 {
			return nil, fmt.Errorf("%s: %s is not %s (%s)", r.source, r.Path, r.SHA256, r.Name)
		}
	}
	var errs []error
	for _, c := range r.checks {
		for _, bad := range r.payload(ctx, c, nil, sums, func(int64) {}) {
			errs = append(errs, fmt.Errorf("%s: %s: %s", r.source, r.Name, bad))
		}
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return sums, nil
}

// payload is what is wrong with a hao-runtime payload by its own manifest (tools/hao-contract, check_payload): built from
// a clean tree, for this macOS build and install layout, every listed file there and right. A listed file the row's
// sha256 leaves out may be absent: it is made later. KNOWN holds file sha256s already computed by hashWith in this check.
func (r Row) payload(ctx context.Context, c check, generated []string, known map[string]string, count func(int64)) (bad []string) {
	if c.kind != "payload" {
		return []string{"unknown check " + c.kind}
	}
	var lacks []string
	for _, k := range []string{"layout_version", "os_build"} {
		if _, ok := c.values[k]; !ok {
			lacks = append(lacks, k)
		}
	}
	if lacks != nil {
		return []string{"check payload needs " + strings.Join(lacks, ", ")}
	}
	layout, err := strconv.Atoi(c.values["layout_version"])
	if err != nil {
		return []string{"check payload: layout_version is not a number"}
	}
	file := filepath.Join(r.Path, "payload-manifest.json")
	b, err := os.ReadFile(file)
	if err != nil {
		return []string{"payload: " + file + " is missing"}
	}
	if want, ok := c.values["manifest_sha256"]; ok && work.SHA256(b) != want {
		return []string{file + " is not " + want}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return []string{"payload: " + file + " is damaged: " + err.Error()}
	}
	for _, k := range []string{"version", "commit", "clean", "os_build", "cache_uuid", "units_version", "units_sha256", "layout_version", "files"} {
		if _, ok := m[k]; !ok {
			bad = append(bad, "payload: manifest lacks "+k)
		}
	}
	if bad != nil {
		return bad
	}
	files, ok := m["files"].(map[string]any)
	if !ok {
		return []string{"payload: the manifest's files are not a list of names"}
	}
	if m["clean"] != true {
		bad = append(bad, "payload: built from a dirty tree")
	}
	if m["os_build"] != c.values["os_build"] {
		bad = append(bad, fmt.Sprintf("payload: OS build %v, the patcher declares %s", m["os_build"], c.values["os_build"]))
	}
	if m["layout_version"] != float64(layout) {
		bad = append(bad, fmt.Sprintf("payload: install-layout version %v, the patcher declares %d", m["layout_version"], layout))
	}
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if ctx.Err() != nil {
			return []string{context.Cause(ctx).Error()}
		}
		if covers(generated, rel) {
			continue
		}
		if !filepath.IsLocal(rel) {
			bad = append(bad, "payload: "+rel+" is not a path inside it")
			continue
		}
		f := filepath.Join(r.Path, rel)
		if st, err := os.Stat(f); err != nil || !st.Mode().IsRegular() {
			if !covers(r.without, rel) {
				bad = append(bad, "payload: "+rel+" is listed but missing")
			}
		} else {
			got, ok := known[rel]
			var err error
			if !ok {
				got, err = work.HashFile(ctx, nil, f, count)
			}
			if err != nil || got != files[rel] {
				bad = append(bad, "payload: "+rel+" does not match its sha256")
			}
		}
	}
	return bad
}

// unknownOwner is the owner macOS reports for everything on a volume whose owners it ignores, such as a USB drive.
const unknownOwner = 99

// owned refuses PATH when a name on the way to it belongs to someone else than root, this user or the user who ran sudo:
// they could put another file there after it was checked.
func owned(path string, uid int) error {
	mine := []int{0, uid}
	if n, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil {
		mine = append(mine, n)
	}
	names, err := onTheWay(path)
	if err != nil {
		return err
	}
	for _, n := range names {
		var st unix.Stat_t
		if err := unix.Lstat(n, &st); err != nil {
			return &fs.PathError{Op: "lstat", Path: n, Err: err}
		}
		if slices.Contains(mine, int(st.Uid)) {
			continue
		}
		var v unix.Statfs_t
		if st.Uid == unknownOwner && unix.Statfs(filepath.Dir(n), &v) == nil && v.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
			continue
		}
		return fmt.Errorf("%s belongs to another user (uid %d)", n, st.Uid)
	}
	return nil
}

// onTheWay is every name the system visits for PATH, links followed one at a time. ".." after a link leaves the folder the
// link leads to, so it is never folded away first (filepath.Clean would).
func onTheWay(path string) ([]string, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s is not a whole path", path)
	}
	queue := strings.Split(path, "/")
	var out []string
	at, links := "/", 0
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if c == "" || c == "." {
			continue
		}
		if c == ".." {
			at = filepath.Dir(at)
			continue
		}
		name := filepath.Join(at, c)
		out = append(out, name)
		target, err := os.Readlink(name)
		if err != nil {
			at = name // not a link; owned says when it is not there
			continue
		}
		if links++; links > 40 {
			return nil, fmt.Errorf("%s: too many links", path)
		}
		if strings.HasPrefix(target, "/") {
			at = "/"
		}
		queue = append(strings.Split(target, "/"), queue...)
	}
	return out, nil
}
