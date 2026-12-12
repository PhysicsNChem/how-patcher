package schema3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/disk/vol"
)

// Darwin chflags bitmasks (sys/stat.h).
const (
	flagNodump     uint32 = 0x00000001
	flagUchg       uint32 = 0x00000002
	flagHidden     uint32 = 0x00008000
	flagSchg       uint32 = 0x00020000
	flagSunlnk     uint32 = 0x00040000
	flagRestricted uint32 = vol.SFRestricted
	systemFlags    uint32 = 0xffff0000
)

var flagBits = map[string]uint32{
	"nodump":     flagNodump,
	"uchg":       flagUchg,
	"hidden":     flagHidden,
	"schg":       flagSchg,
	"sunlnk":     flagSunlnk,
	"restricted": flagRestricted,
}

// ErrBadPath reports a path that escapes or is invalid for a target volume.
var ErrBadPath = errors.New("invalid volume-relative path")

// ApplyOptions configures production target-volume application in ApplyToRootWithOptions.
type ApplyOptions struct {
	// Privileged enables chown and system BSD flags (restricted, schg, sunlnk).
	// When ApplyOptions is nil, defaults to os.Geteuid() == 0.
	Privileged bool
	// DataRoot optionally points to the paired Data volume root for reading private/etc/{passwd,group}.
	DataRoot *os.Root
	// NotSet records attributes (e.g. "uid", "gid", "flags") that could not be applied when unprivileged.
	NotSet map[string][]string
}

// CheckRelPath validates that rel is a clean, non-empty, volume-relative path with no "..",
// leading/trailing slashes, empty segments, or NUL bytes.
func CheckRelPath(rel string) error {
	if rel == "" || strings.ContainsRune(rel, 0) || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return fmt.Errorf("%w: %q", ErrBadPath, rel)
	}
	if !filepath.IsLocal(rel) || path.Clean(rel) != rel || rel == "." {
		return fmt.Errorf("%w: %q", ErrBadPath, rel)
	}
	return nil
}

// ParseFlags converts schema3 flag names into a Darwin chflags bitmask.
func ParseFlags(names []string) (uint32, error) {
	var bits uint32
	for _, n := range names {
		b, ok := flagBits[n]
		if !ok {
			return 0, fmt.Errorf("unknown BSD flag %q", n)
		}
		bits |= b
	}
	return bits, nil
}

type targetAttrs struct {
	privileged bool
	users      map[string]int
	groups     map[string]int
	notSet     map[string][]string
}

func newTargetAttrs(sysTop *os.File, opts *ApplyOptions) *targetAttrs {
	priv := os.Geteuid() == 0
	var dataTop *os.File
	var notSet map[string][]string
	if opts != nil {
		priv = opts.Privileged
		notSet = opts.NotSet
		if opts.DataRoot != nil {
			if dt, err := vol.Top(opts.DataRoot); err == nil {
				dataTop = dt
				defer dt.Close()
			}
		}
	}
	return &targetAttrs{
		privileged: priv,
		users:      readIDTable("passwd", dataTop, sysTop),
		groups:     readIDTable("group", dataTop, sysTop),
		notSet:     notSet,
	}
}

func readIDTable(name string, tops ...*os.File) map[string]int {
	ids := map[string]int{}
	for _, top := range tops {
		if top == nil {
			continue
		}
		for _, rel := range []string{"private/etc/" + name, "etc/" + name} {
			data, err := readFileInside(top, rel, 16<<20)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(strings.ToValidUTF8(string(data), ""), "\n") {
				parts := strings.Split(strings.TrimSuffix(line, "\r"), ":")
				if len(parts) <= 2 || strings.HasPrefix(line, "#") || !allDigits(parts[2]) {
					continue
				}
				id, err := strconv.Atoi(parts[2])
				if _, exists := ids[parts[0]]; err == nil && !exists {
					ids[parts[0]] = id
				}
			}
			return ids
		}
	}
	return ids
}

func allDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func (a *targetAttrs) resolveOwner(owner string) (uid, gid int, err error) {
	if owner == "" {
		owner = "root:wheel"
	}
	uname, gname, _ := strings.Cut(owner, ":")
	if gname == "" {
		gname = uname
	}
	lookup := func(s, kind string, tbl map[string]int, host func(string) (int, bool)) (int, error) {
		if allDigits(s) {
			id, err := strconv.Atoi(s)
			if err != nil || id > 0x7fffffff {
				return 0, fmt.Errorf("%s %q is not a valid id", kind, s)
			}
			return id, nil
		}
		if id, ok := tbl[s]; ok {
			return id, nil
		}
		if id, ok := host(s); ok {
			return id, nil
		}
		return 0, fmt.Errorf("unknown %s %q", kind, s)
	}
	uid, err = lookup(uname, "user", a.users, func(s string) (int, bool) {
		u, err := user.Lookup(s)
		if err != nil {
			return 0, false
		}
		id, err := strconv.Atoi(u.Uid)
		return id, err == nil
	})
	if err != nil {
		return 0, 0, err
	}
	gid, err = lookup(gname, "group", a.groups, func(s string) (int, bool) {
		g, err := user.LookupGroup(s)
		if err != nil {
			return 0, false
		}
		id, err := strconv.Atoi(g.Gid)
		return id, err == nil
	})
	return uid, gid, err
}

func (a *targetAttrs) clearFlags(n vol.Node) error {
	st, err := n.Lstat()
	if err != nil {
		return err
	}
	have := st.Flags &^ vol.UFCompressed
	if have != 0 && (a.privileged || have&systemFlags == 0) {
		return n.Chflags(st.Flags & vol.UFCompressed)
	}
	return nil
}

func (a *targetAttrs) applyPreRename(rel string, n vol.Node, mode uint32, owner string, flagNames []string) (lateFlags uint32, err error) {
	flags, err := ParseFlags(flagNames)
	if err != nil {
		return 0, err
	}
	uid, gid, err := a.resolveOwner(owner)
	if err != nil {
		return 0, err
	}
	st, err := n.Lstat()
	if err != nil {
		return 0, err
	}
	stored := st.Flags & vol.UFCompressed
	if err := n.Chmod(mode); err != nil {
		return 0, fmt.Errorf("chmod %s: %w", rel, err)
	}
	var skipped []string
	if a.privileged {
		if err := n.Chown(uid, gid); err != nil {
			return 0, fmt.Errorf("chown %s: %w", rel, err)
		}
	} else if int(st.Uid) != uid || int(st.Gid) != gid {
		skipped = append(skipped, "uid", "gid")
	}
	lateFlags = flags
	if flags&systemFlags != 0 && !a.privileged {
		skipped = append(skipped, "flags")
		lateFlags = flags &^ systemFlags
	}
	if lateFlags != 0 {
		lateFlags |= stored
	}
	if len(skipped) > 0 && a.notSet != nil {
		a.notSet[rel] = skipped
	}
	return lateFlags, nil
}

// readFileInside reads a plain file strictly inside top without following any symlinks.
func readFileInside(top *os.File, rel string, limit int64) ([]byte, error) {
	if err := CheckRelPath(rel); err != nil {
		return nil, err
	}
	n, err := vol.Inside(top, rel)
	if err != nil {
		return nil, err
	}
	defer n.Close()
	f, err := n.OpenFile()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return vol.ReadAll(f, limit)
}

// mkdirInside creates rel (and any missing parent directories) strictly inside top,
// refusing to traverse or replace any symlink.
func mkdirInside(top *os.File, rel string, mode uint32, attrs *targetAttrs, owner string) error {
	if rel == "" {
		return nil
	}
	if err := CheckRelPath(rel); err != nil {
		return err
	}
	dir, err := dupFile(top)
	if err != nil {
		return err
	}
	defer func() {
		if dir != nil {
			_ = dir.Close()
		}
	}()
	parts := strings.Split(rel, "/")
	for i, seg := range parts {
		next, err := vol.Child(dir, seg)
		if err == nil {
			_ = dir.Close()
			dir = next
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", strings.Join(parts[:i+1], "/"), err)
		}
		segMode := uint32(0o755)
		if i == len(parts)-1 {
			segMode = mode
		}
		if err := unix.Mkdirat(int(dir.Fd()), seg, segMode); err != nil {
			return fmt.Errorf("mkdir %s: %w", strings.Join(parts[:i+1], "/"), err)
		}
		if attrs != nil && i == len(parts)-1 {
			node := vol.Node{Dir: dir, Leaf: seg}
			if _, err := attrs.applyPreRename(rel, node, segMode, owner, nil); err != nil {
				return err
			}
		}
		next, err = vol.Child(dir, seg)
		if err != nil {
			return fmt.Errorf("%s: %w", strings.Join(parts[:i+1], "/"), err)
		}
		_ = dir.Close()
		dir = next
	}
	return nil
}

// applyDirAttrs sets mode and owner on an existing directory strictly inside top without
// following symlinks (used to preserve archive directory metadata even when directories already exist).
func applyDirAttrs(top *os.File, rel string, mode uint32, owner string, attrs *targetAttrs) error {
	if attrs == nil || rel == "" {
		return nil
	}
	if err := CheckRelPath(rel); err != nil {
		return err
	}
	n, err := vol.Inside(top, rel)
	if err != nil {
		return fmt.Errorf("dir %s: %w", rel, err)
	}
	defer n.Close()
	kind, err := n.Kind()
	if err != nil {
		return fmt.Errorf("dir %s: %w", rel, err)
	}
	if kind != unix.S_IFDIR {
		return fmt.Errorf("%s is not a directory", rel)
	}
	_, err = attrs.applyPreRename(rel, n, mode, owner, nil)
	return err
}

// writeFileAtomic writes data strictly inside top at rel without following any symlink,
// using a sibling temp file + renameat, clearing any existing lock flags before replacing,
// and applying mode, owner, and post-rename BSD flags.
func writeFileAtomic(ctx context.Context, top *os.File, rel string, data []byte, mode uint32, owner string, flagNames []string, attrs *targetAttrs) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := CheckRelPath(rel); err != nil {
		return err
	}
	parent, leaf := "", rel
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		parent, leaf = rel[:idx], rel[idx+1:]
	}
	if parent != "" {
		if err := mkdirInside(top, parent, 0o755, nil, ""); err != nil {
			return err
		}
	}
	dir, err := vol.Enter(top, parent)
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	defer dir.Close()

	targetNode := vol.Node{Dir: dir, Leaf: leaf}
	kind, err := targetNode.Kind()
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if kind == unix.S_IFDIR {
		return fmt.Errorf("%s is a directory; refusing to overwrite with file", rel)
	}
	if kind == unix.S_IFLNK {
		return fmt.Errorf("%s is a symlink; refusing to write through it", rel)
	}
	if kind != 0 {
		if err := attrs.clearFlags(targetNode); err != nil {
			return fmt.Errorf("%s: clear flags: %w", rel, err)
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpLeaf := fmt.Sprintf(".hao-tmp-%s", hex.EncodeToString(rnd[:]))
	fd, err := unix.Openat(int(dir.Fd()), tmpLeaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode&0o7777)
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", rel, err)
	}
	tmpFile := os.NewFile(uintptr(fd), tmpLeaf)
	cleanupTmp := func() {
		_ = unix.Unlinkat(int(dir.Fd()), tmpLeaf, 0)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("write %s: %w", rel, err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanupTmp()
		return fmt.Errorf("close %s: %w", rel, err)
	}

	tmpNode := vol.Node{Dir: dir, Leaf: tmpLeaf}
	lateFlags, err := attrs.applyPreRename(rel, tmpNode, mode, owner, flagNames)
	if err != nil {
		cleanupTmp()
		return err
	}
	if err := unix.Renameat(int(dir.Fd()), tmpLeaf, int(dir.Fd()), leaf); err != nil {
		cleanupTmp()
		return fmt.Errorf("rename %s: %w", rel, err)
	}
	if lateFlags != 0 {
		if err := targetNode.Chflags(lateFlags); err != nil {
			return fmt.Errorf("set flags on %s: %w", rel, err)
		}
	}
	return nil
}

// removeInside unlinks a file or symlink strictly inside top (clearing flags if needed).
func removeInside(top *os.File, rel string, attrs *targetAttrs) (existed bool, err error) {
	if err := CheckRelPath(rel); err != nil {
		return false, err
	}
	n, err := vol.Inside(top, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer n.Close()
	kind, err := n.Kind()
	if err != nil {
		return false, err
	}
	if kind == 0 {
		return false, nil
	}
	if kind == unix.S_IFDIR {
		return false, fmt.Errorf("%s is a directory", rel)
	}
	if err := attrs.clearFlags(n); err != nil {
		return false, fmt.Errorf("clear flags on %s: %w", rel, err)
	}
	if err := unix.Unlinkat(n.Fd(), n.Leaf, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return false, fmt.Errorf("remove %s: %w", rel, err)
	}
	return true, nil
}

func dupFile(f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}
