// Package runtime is the hao runtime's step inside an image: it gives each ARM-only program of the System that the
// payload lists its x86_64 launcher slice in place, checks the System for launchers bound to nothing, and writes
// usr/lib/hao/install.json (Embed: patches/hao-runtime/src/embed_step.py with the parts of the payload's
// hao-install.py it runs); and it binds HaoExec to one kernel (Stamp: the payload's stamp_identity.py). Every check
// and refusal of the Python is here, in its order; a program is changed only when its bytes have the recorded
// source hash and the result has the recorded result hash.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/core/pyjson"
)

const (
	manifestName = "payload-manifest.json"
	// Listed by the payload build, made on the installed system when absent: `hao --aot` makes them after the
	// first boot.
	madeLater = "root/usr/lib/hao/aot/"
)

// Unsafe is a name or file the step refuses: nothing more is done.
type Unsafe struct{ msg string }

func (u *Unsafe) Error() string { return u.msg }

func unsafef(format string, a ...any) error { return &Unsafe{fmt.Sprintf(format, a...)} }

// repr writes a JSON value as Python's repr does, for a refusal's words.
func repr(v any) string {
	switch t := v.(type) {
	case string:
		q := "'"
		if strings.Contains(t, "'") && !strings.Contains(t, `"`) {
			q = `"`
		}
		var b strings.Builder
		b.WriteString(q)
		for _, r := range t {
			switch {
			case r == '\\':
				b.WriteString(`\\`)
			case string(r) == q:
				b.WriteString(`\` + q)
			case r == '\n':
				b.WriteString(`\n`)
			case r == '\r':
				b.WriteString(`\r`)
			case r == '\t':
				b.WriteString(`\t`)
			case r < 0x20 || r == 0x7f:
				fmt.Fprintf(&b, `\x%02x`, r)
			default:
				b.WriteRune(r)
			}
		}
		return b.String() + q
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return t.String()
	case []any:
		parts := make([]string, len(t))
		for i, x := range t {
			parts[i] = repr(x)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *pyjson.Object:
		var parts []string
		for k, x := range t.All() {
			parts = append(parts, repr(k)+": "+repr(x))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

// relative gives NAME's components if it is a relative path by hao's rule: a non-empty string, not absolute, without
// "..", backslash or NUL, and already normalised.
func relative(v any) ([]string, error) {
	name, ok := v.(string)
	if !ok || name == "" {
		return nil, unsafef("empty or non-string path %s", repr(v))
	}
	parts := strings.Split(name, "/")
	if strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") || name == "." || slices.Contains(parts, "..") || path.Clean(name) != name {
		return nil, unsafef("unsafe path %s (must be relative, normalised, without ..)", repr(name))
	}
	return parts, nil
}

func isLink(p string) bool {
	var st unix.Stat_t
	return unix.Lstat(p, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

func isFile(p string) bool {
	var st unix.Stat_t
	return unix.Stat(p, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG
}

func isDir(p string) bool {
	var st unix.Stat_t
	return unix.Stat(p, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// inside gives ROOT/NAME for a relative NAME none of whose components under ROOT is a symbolic link. finalLink
// leaves the last component to the caller (which must not follow it).
func inside(root string, name any, finalLink bool) (string, error) {
	parts, err := relative(name)
	if err != nil {
		return "", err
	}
	p := root
	for k, part := range parts {
		p = filepath.Join(p, part)
		if isLink(p) && !(finalLink && k == len(parts)-1) {
			return "", unsafef("%s: %s is a symbolic link", name, strings.Join(parts[:k+1], "/"))
		}
	}
	return p, nil
}

// osError is an error of the system, written as Python writes an OSError.
type osError struct {
	errno unix.Errno
	path  string
	text  string // for an error that is not the system's
}

// strerror is the C library's text for an error number: Go's, with its first letter large.
func strerror(e unix.Errno) string {
	s := e.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (e *osError) Error() string {
	if e.text != "" {
		return e.text
	}
	if e.path == "" {
		return fmt.Sprintf("[Errno %d] %s", int(e.errno), strerror(e.errno))
	}
	return fmt.Sprintf("[Errno %d] %s: %s", int(e.errno), strerror(e.errno), repr(e.path))
}

func (e *osError) strerror() string {
	if e.text != "" {
		return "None"
	}
	return strerror(e.errno)
}

func oserr(err error, p string) *osError {
	var no unix.Errno
	if errors.As(err, &no) {
		return &osError{errno: no, path: p}
	}
	return &osError{text: err.Error()}
}

// openNoFollow opens the regular file PATH through one descriptor that follows no symbolic link.
func openNoFollow(p string, flags int) (*os.File, *osError) {
	fd, err := unix.Open(p, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, oserr(err, p)
	}
	return os.NewFile(uintptr(fd), p), nil
}

func regular(f *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG
}

// readNoFollow gives the bytes of the regular file PATH, read through one descriptor that follows no link.
func readNoFollow(p string) ([]byte, *osError) {
	f, e := openNoFollow(p, unix.O_RDONLY)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	if !regular(f) {
		return nil, &osError{text: "not a regular file"}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, oserr(errors.Unwrap(err), p)
	}
	return data, nil
}

type admittedFile struct {
	sha256 string
	mode   uint32
}

// payloadInventory gives the sha256 and mode of the files PAYLOAD holds, once it holds exactly what its manifest
// lists: a file it does not list, a symbolic link or special file anywhere, a listed file that is missing (an AOT
// cache may be), or a file under root/ with a set-ID or sticky bit refuses the payload.
func payloadInventory(payload string) (map[string]admittedFile, error) {
	if isLink(payload) || !isDir(payload) {
		return nil, unsafef("payload is not a directory")
	}
	malformed := func(why any) error { return unsafef("%s: missing or malformed (%v)", manifestName, why) }
	data, e := readNoFollow(filepath.Join(payload, manifestName))
	if e != nil {
		return nil, malformed(e)
	}
	v, err := pyjson.Decode(data)
	if err != nil {
		return nil, malformed(err)
	}
	o, ok := v.(*pyjson.Object)
	if !ok {
		return nil, malformed("not an object")
	}
	files, ok := o.Get("files").(*pyjson.Object)
	if !ok {
		return nil, malformed("'files'")
	}
	listed := map[string]any{}
	for k, v := range files.All() {
		if _, err := relative(k); err != nil {
			return nil, unsafef("%s: %s", manifestName, err)
		}
		listed[k] = v
	}
	for k := range files.All() {
		if _, ok := listed[k]; !ok {
			continue
		}
		d, ok := listed[k].(string)
		if k == manifestName || !ok || len(d) != 64 || strings.Trim(d, "0123456789abcdef") != "" {
			return nil, unsafef("%s: bad entry %s", manifestName, repr(k))
		}
	}
	have := map[string]admittedFile{}
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil // as os.walk goes past a folder it cannot list
		}
		var dirs []string
		for _, e := range entries { // in name order
			name := e.Name()
			r := path.Join(rel, name)
			var st unix.Stat_t
			if err := unix.Lstat(filepath.Join(dir, name), &st); err != nil {
				return oserr(err, filepath.Join(dir, name))
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				dirs = append(dirs, name)
				continue
			}
			if r == manifestName {
				continue
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				what := "not a regular file"
				if st.Mode&unix.S_IFMT == unix.S_IFLNK {
					what = "a symbolic link"
				}
				return unsafef("payload %s is %s", r, what)
			}
			if _, ok := listed[r]; !ok {
				return unsafef("payload %s is not in %s", r, manifestName)
			}
			if strings.HasPrefix(r, "root/") && st.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) != 0 {
				return unsafef("payload %s has a set-ID or sticky bit (mode %o)", r, st.Mode&0o7777)
			}
			have[r] = admittedFile{listed[r].(string), uint32(st.Mode)}
		}
		for _, d := range dirs {
			if err := walk(filepath.Join(dir, d), path.Join(rel, d)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(payload, ""); err != nil {
		return nil, err
	}
	var missing []string
	for r := range listed {
		if _, ok := have[r]; !ok {
			missing = append(missing, r)
		}
	}
	slices.Sort(missing)
	for _, r := range missing {
		if !strings.HasPrefix(r, madeLater) {
			return nil, unsafef("payload %s is listed in %s but missing", r, manifestName)
		}
	}
	return have, nil
}

type stagedFile struct {
	name string
	dev  int32
	ino  uint64
}

// staging is a private folder (mode 0700, this user's) for copies of payload files, used only through a descriptor
// of it, so renaming or replacing its path changes nothing. Each copy is created exclusively and remembered by
// inode; read opens it again through the descriptor and refuses anything else.
type staging struct {
	path  string
	dir   *os.File
	files map[string]stagedFile
	order []string
}

func newStaging() (*staging, error) {
	dir, err := os.MkdirTemp("", "hao-install.")
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &staging{path: dir, dir: os.NewFile(uintptr(fd), dir), files: map[string]stagedFile{}}, nil
}

func (s *staging) close() {
	s.dir.Close()
	os.RemoveAll(s.path)
}

func (s *staging) has(rel string) bool { _, ok := s.files[rel]; return ok }

// add copies the open file SRC as REL and gives the sha256 of what was copied.
func (s *staging) add(ctx context.Context, rel string, src io.Reader) (string, error) {
	name := fmt.Sprint(len(s.files))
	fd, err := unix.Openat(int(s.dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	sum, _, err := work.CopyHash(ctx, f, src, nil)
	if err != nil {
		return "", err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	s.files[rel] = stagedFile{name, st.Dev, st.Ino}
	s.order = append(s.order, rel)
	return sum, nil
}

func (s *staging) open(rel string) (*os.File, error) {
	c := s.files[rel]
	fd, err := unix.Openat(int(s.dir.Fd()), c.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Dev != c.dev || st.Ino != c.ino || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		unix.Close(fd)
		return nil, unsafef("the private copy of payload %s was changed", rel)
	}
	return os.NewFile(uintptr(fd), c.name), nil
}

func (s *staging) read(rel string) ([]byte, error) {
	if !s.has(rel) {
		return nil, fmt.Errorf("payload %s was not staged", rel)
	}
	f, err := s.open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// stage adds to OUT each of RELS not yet in it (a file the inventory admitted): read once through a descriptor that
// follows no link and checked against its sha256 in the manifest. Only the copies are read afterwards.
func stage(ctx context.Context, payload string, admitted map[string]admittedFile, rels []string, out *staging) error {
	rels = slices.Clone(rels)
	slices.Sort(rels)
	rels = slices.Compact(rels)
	var todo []string
	for _, rel := range rels {
		if out.has(rel) {
			continue
		}
		if _, ok := admitted[rel]; !ok {
			return unsafef("payload %s is not in %s", rel, manifestName)
		}
		todo = append(todo, rel)
	}
	if len(todo) == 0 {
		return nil
	}
	// Pre-assign sequential staging names in sorted order so concurrent copies never race on len(out.files)
	// and out.order stays strictly deterministic.
	baseIdx := len(out.files)
	results := make([]stagedFile, len(todo))
	errs := make([]error, len(todo))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(goruntime.GOMAXPROCS(0), 12))
	for i, rel := range todo {
		idx := i
		r := rel
		a := admitted[r]
		stagedName := fmt.Sprint(baseIdx + idx)
		g.Go(func() error {
			p, err := inside(payload, r, false)
			if err != nil {
				errs[idx] = err
				return err
			}
			f, e := openNoFollow(p, unix.O_RDONLY)
			if e != nil {
				err := unsafef("payload %s: not read (%s)", r, e.strerror())
				errs[idx] = err
				return err
			}
			if !regular(f) {
				f.Close()
				err := unsafef("payload %s is not a regular file", r)
				errs[idx] = err
				return err
			}
			fd, err := unix.Openat(int(out.dir.Fd()), stagedName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
			if err != nil {
				f.Close()
				errs[idx] = err
				return err
			}
			dst := os.NewFile(uintptr(fd), stagedName)
			sum, _, cerr := work.CopyHash(gctx, dst, f, nil)
			f.Close()
			var st unix.Stat_t
			if cerr == nil {
				cerr = unix.Fstat(fd, &st)
			}
			cerr = errors.Join(cerr, dst.Close())
			if cerr != nil {
				errs[idx] = cerr
				return cerr
			}
			if sum != a.sha256 {
				err := unsafef("payload %s does not match its sha256 in %s", r, manifestName)
				errs[idx] = err
				return err
			}
			results[idx] = stagedFile{name: stagedName, dev: st.Dev, ino: st.Ino}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		// Return the first error in sorted rel order for deterministic diagnostics.
		for _, e := range errs {
			if e != nil {
				return e
			}
		}
		return err
	}
	for i, rel := range todo {
		out.files[rel] = results[i]
		out.order = append(out.order, rel)
	}
	return nil
}

// dirAt gives a descriptor of the folder TOP/PARTS..., each component opened through its parent's descriptor without
// following a link, and owned by root or this user, writable by nobody else, with no access list granting write.
// missing is true when a component is not there.
func dirAt(top *os.File, parts []string) (dir *os.File, missing bool, err error) {
	fd, err := unix.Dup(int(top.Fd()))
	if err != nil {
		return nil, false, err
	}
	unix.CloseOnExec(fd)
	for _, part := range parts {
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) {
			return nil, true, oserr(err, part)
		}
		if err != nil {
			return nil, false, unsafef("%s: %s is a symbolic link or not a directory (%s)", strings.Join(parts, "/"), part, oserr(err, "").strerror())
		}
		fd = next
		f := os.NewFile(uintptr(fd), part)
		why, err := codesig.DirUnshared(f, 0, uint32(os.Geteuid()))
		if err != nil || why != "" {
			f.Close()
			if err != nil {
				return nil, false, err
			}
			return nil, false, unsafef("%s: %s: %s, so others could replace what is written there", strings.Join(parts, "/"), part, why)
		}
		if fd, err = unix.Dup(fd); err != nil {
			f.Close()
			return nil, false, err
		}
		unix.CloseOnExec(fd)
		f.Close()
	}
	return os.NewFile(uintptr(fd), strings.Join(parts, "/")), false, nil
}

func fold(s string) string { return cases.Fold().String(norm.NFD.String(s)) }

// checkNames refuses two NAMES (paths under the System) that are one file on a case-insensitive volume (case or
// Unicode normalisation only), or one that names a folder of another.
func checkNames(names []string) error {
	folded := map[string]string{}
	for _, n := range names {
		k := fold(n)
		if first, ok := folded[k]; ok {
			return unsafef("payload root/%s and root/%s are one file on a case-insensitive volume", first, n)
		}
		folded[k] = n
	}
	for _, n := range names {
		for d := path.Dir(n); d != "." && d != "/"; d = path.Dir(d) {
			if first, ok := folded[fold(d)]; ok {
				return unsafef("payload root/%s is a file and a directory of root/%s", first, n)
			}
		}
	}
	return nil
}

// hashRest checks the sha256 of every admitted payload file that was not staged (read once, no link followed): the
// step reads none of them, but the payload is what its manifest says or it is refused.
func hashRest(ctx context.Context, payload string, admitted map[string]admittedFile, staged *staging) error {
	var rest []string
	for rel := range admitted {
		if !staged.has(rel) {
			rest = append(rest, rel)
		}
	}
	slices.Sort(rest)
	if len(rest) == 0 {
		return nil
	}
	errs := make([]error, len(rest))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(goruntime.GOMAXPROCS(0), 12))
	for i, rel := range rest {
		idx := i
		r := rel
		want := admitted[r].sha256
		g.Go(func() error {
			p, err := inside(payload, r, false)
			if err != nil {
				errs[idx] = err
				return err
			}
			f, e := openNoFollow(p, unix.O_RDONLY)
			if e != nil {
				err := unsafef("payload %s: not read (%s)", r, e.strerror())
				errs[idx] = err
				return err
			}
			sum, _, err := work.Hash(gctx, f, nil)
			f.Close()
			if err != nil {
				errs[idx] = err
				return err
			}
			if sum != want {
				err := unsafef("payload %s does not match its sha256 in %s", r, manifestName)
				errs[idx] = err
				return err
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		for _, e := range errs {
			if e != nil {
				return e
			}
		}
		return err
	}
	return nil
}

func get(o *pyjson.Object, key string) any { v := o.Get(key); return v }

func entries(man *pyjson.Object) ([]*pyjson.Object, error) {
	list, ok := get(man, "files").([]any)
	if !ok {
		return nil, errors.New("'files'")
	}
	out := make([]*pyjson.Object, len(list))
	for i, e := range list {
		if out[i], ok = e.(*pyjson.Object); !ok {
			return nil, errors.New("an entry that is not an object")
		}
	}
	return out, nil
}

// manifestNames checks every path the manifests name before the step touches the System.
func manifestNames(what string, man *pyjson.Object, keys ...string) error {
	list, err := entries(man)
	if err != nil {
		return unsafef("%s/manifest.json: malformed (%s)", what, err)
	}
	for _, e := range list {
		for _, k := range keys {
			v := e.Get(k)
			if !e.Has(k) {
				return unsafef("%s/manifest.json: malformed (KeyError: %s)", what, repr(k))
			}
			if _, err := relative(v); err != nil {
				return unsafef("%s/manifest.json: %s", what, err)
			}
		}
		if !e.Has("bound") {
			continue
		}
		bounds, ok := e.Get("bound").([]any)
		if !ok {
			return unsafef("%s/manifest.json: malformed (bound is not a list)", what)
		}
		for _, x := range bounds {
			bo, ok := x.(*pyjson.Object)
			if !ok {
				return unsafef("%s/manifest.json: malformed (a bound entry is not an object)", what)
			}
			if f := bo.Get("file"); bo.Has("file") {
				if _, err := relative(f); err != nil {
					return unsafef("%s/manifest.json: %s", what, err)
				}
			}
		}
	}
	return nil
}

// loadPayload stages the manifests and every file the step reads, and checks the names they give and the payload's
// other files, all before the first write.
func loadPayload(ctx context.Context, system, payload string, admitted map[string]admittedFile, staged *staging) (manifest *pyjson.Object, replace *pyjson.Object, hasReplace bool, recordPath string, err error) {
	names := []string{"embed/manifest.json"}
	if _, ok := admitted["replace/manifest.json"]; ok {
		names, hasReplace = append(names, "replace/manifest.json"), true
	}
	if err = stage(ctx, payload, admitted, names, staged); err != nil {
		return
	}
	read := func(rel string) (*pyjson.Object, error) {
		data, err := staged.read(rel)
		if err != nil {
			return nil, err
		}
		v, err := pyjson.Decode(data)
		if err != nil {
			return nil, unsafef("a payload manifest is not JSON (%s)", err)
		}
		o, ok := v.(*pyjson.Object)
		if !ok {
			return nil, unsafef("%s: malformed (not an object)", rel)
		}
		return o, nil
	}
	if manifest, err = read(names[0]); err != nil {
		return
	}
	if hasReplace {
		if replace, err = read(names[1]); err != nil {
			return
		}
	}
	if err = manifestNames("embed", manifest, "path", "stub"); err != nil {
		return
	}
	if hasReplace {
		if err = manifestNames("replace", replace, "path", "file"); err != nil {
			return
		}
	}
	if recordPath, err = inside(system, "usr/lib/hao/install.json", false); err != nil {
		return
	}
	var rels []string
	for r := range admitted {
		if strings.HasPrefix(r, "root/") {
			rels = append(rels, r)
		}
	}
	list, _ := entries(manifest)
	for _, e := range list {
		rels = append(rels, path.Join("embed", get(e, "stub").(string)))
	}
	if hasReplace {
		list, _ := entries(replace)
		for _, e := range list {
			rels = append(rels, path.Join("replace", get(e, "file").(string)))
		}
	}
	if err = stage(ctx, payload, admitted, rels, staged); err != nil {
		return
	}
	var rootNames []string
	for _, r := range staged.order {
		if strings.HasPrefix(r, "root/") {
			rootNames = append(rootNames, r[len("root/"):])
		}
	}
	if err = checkNames(rootNames); err != nil {
		return
	}
	err = hashRest(ctx, payload, admitted, staged)
	return
}

// payloadIdentity gives the identity fields of the payload's manifest (nil when it cannot be read).
func payloadIdentity(payload string) any {
	data, e := readNoFollow(filepath.Join(payload, manifestName))
	if e != nil {
		return nil
	}
	v, err := pyjson.Decode(data)
	o, ok := v.(*pyjson.Object)
	if err != nil || !ok {
		return nil
	}
	out := pyjson.New()
	for _, k := range []string{"version", "commit", "os_build", "cache_uuid", "layout_version"} {
		out.Set(k, get(o, k))
	}
	return out
}
