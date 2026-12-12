package files

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/usb/kitlayout"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

const ListName = "kit-files.jsonl"

// File records what is installed at one relative name. All regular files have
// a SHA256, including zero-byte files. Links retain their exact text.
type File struct {
	Path   string `json:"path"`
	Kind   string `json:"type"`
	Mode   uint32 `json:"mode"`
	Link   string `json:"link,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// Digest hashes a regular file opened beneath a checked root. Not work.HashFile: the kit check shows its own error text.
func Digest(ctx context.Context, root *os.Root, name string, rep *work.Report) (string, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(before, st) {
		return "", fmt.Errorf("%s changed while opening it", name)
	}
	var count func(int64)
	if rep != nil {
		count = rep.Add
	}
	sum, _, err := work.Hash(ctx, f, count)
	return sum, err
}

func cloneSource(name string, clones map[string]string) string {
	for dst, src := range clones {
		if name == dst {
			return src
		}
		if rest, ok := strings.CutPrefix(name, dst+"/"); ok {
			return src + "/" + rest
		}
	}
	return ""
}

// InodeKey identifies a specific immutable regular-file inode in a private staging directory.
type InodeKey struct {
	Dev   int32
	Ino   uint64
	Size  int64
	Mtime int64
}

// RecordOptions configures RecordWithOptions.
type RecordOptions struct {
	InPlace string              // optional checked userspace row already on the installer drive
	Clones  map[string]string   // optional same-run APFS-cloned paths (relDst -> relSrc) inside dir
	Known   map[InodeKey]string // optional same-process verified SHA-256 digests keyed by kernel inode
}

func list(ctx context.Context, root *os.Root, out io.Writer, rep *work.Report, inspect func(string, fs.DirEntry) error, inPlace string, clones map[string]string, known map[InodeKey]string) error {
	type item struct {
		file      File
		hashRoot  *os.Root
		hashName  string
		dev       int32
		ino       uint64
		size      int64
		mtime     int64
		cloneFrom int // index of canonical item in items, or -1
	}
	var items []item
	var extraRoots []*os.Root
	defer func() {
		for _, r := range extraRoots {
			_ = r.Close()
		}
	}()
	err := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if inspect != nil {
			if err := inspect(name, d); err != nil {
				return err
			}
		}
		if name == "." || name == ListName {
			return nil
		}
		if inPlace != "" {
			if kitlayout.Skip(name, d.IsDir()) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		st, err := root.Lstat(name)
		if err != nil {
			return err
		}
		rawStat := st.Sys().(*syscall.Stat_t)
		e := File{Path: name, Mode: uint32(rawStat.Mode & 07777)}
		switch {
		case st.IsDir():
			e.Kind = "directory"
			if inPlace != "" {
				e.Mode = 0755
			}
			items = append(items, item{file: e, cloneFrom: -1})
		case st.Mode().IsRegular():
			e.Kind = "file"
			if inPlace != "" {
				e.Mode &^= kitlayout.OtherWrite
			}
			items = append(items, item{file: e, hashRoot: root, hashName: name, dev: rawStat.Dev, ino: rawStat.Ino, size: st.Size(), mtime: st.ModTime().UnixNano(), cloneFrom: -1})
		case st.Mode()&fs.ModeSymlink != 0:
			e.Kind = "link"
			e.Link, err = root.Readlink(name)
			if err != nil {
				return err
			}
			if inPlace != "" && filepath.Base(name) == "golden_gate_userspace" {
				resolved, err := filepath.EvalSymlinks(inPlace)
				if err != nil {
					return err
				}
				if e.Link != resolved {
					return fmt.Errorf("unexpected userspace link at %s", name)
				}
				input, err := os.OpenRoot(resolved)
				if err != nil {
					return err
				}
				extraRoots = append(extraRoots, input)
				return fs.WalkDir(input.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					f := File{Path: filepath.Join(name, rel), Kind: "directory", Mode: 0755}
					if !d.IsDir() {
						st, err := d.Info()
						if err != nil {
							return err
						}
						if !st.Mode().IsRegular() {
							return fmt.Errorf("unexpected userspace entry %s", rel)
						}
						f.Kind = "file"
						rawSt := st.Sys().(*syscall.Stat_t)
						f.Mode = uint32(rawSt.Mode&07777) &^ kitlayout.OtherWrite
						items = append(items, item{file: f, hashRoot: input, hashName: rel, dev: rawSt.Dev, ino: rawSt.Ino, size: st.Size(), mtime: st.ModTime().UnixNano(), cloneFrom: -1})
						return nil
					}
					items = append(items, item{file: f, cloneFrom: -1})
					return nil
				})
			}
			items = append(items, item{file: e, cloneFrom: -1})
		default:
			return fmt.Errorf("%s is neither a directory, a file nor a link", name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(clones) > 0 {
		byPath := make(map[string]int, len(items))
		for i := range items {
			if items[i].hashRoot == root {
				byPath[items[i].hashName] = i
			}
		}
		for i := range items {
			if items[i].hashRoot != root {
				continue
			}
			srcPath := cloneSource(items[i].hashName, clones)
			if srcPath == "" {
				continue
			}
			if j, ok := byPath[srcPath]; ok && j != i && cloneSource(items[j].hashName, clones) == "" &&
				items[j].size == items[i].size && items[j].mtime == items[i].mtime {
				items[i].cloneFrom = j
			}
		}
	}
	// Deduplicate hard-linked regular files sharing the exact same (dev, ino, size, mtime) beneath the same root:
	// two hard links reference the exact same kernel inode, so hashing once is cryptographically identical.
	type inodeKey struct {
		root  *os.Root
		dev   int32
		ino   uint64
		size  int64
		mtime int64
	}
	byInode := make(map[inodeKey]int, len(items))
	for i := range items {
		if items[i].hashRoot == nil || items[i].cloneFrom >= 0 || items[i].ino == 0 {
			continue
		}
		k := inodeKey{items[i].hashRoot, items[i].dev, items[i].ino, items[i].size, items[i].mtime}
		if j, ok := byInode[k]; ok {
			items[i].cloneFrom = j
		} else {
			byInode[k] = i
		}
	}
	var toHash []int
	for i := range items {
		if items[i].hashRoot == nil || items[i].cloneFrom >= 0 {
			continue
		}
		if len(known) > 0 && items[i].ino != 0 {
			if sum, ok := known[InodeKey{Dev: items[i].dev, Ino: items[i].ino, Size: items[i].size, Mtime: items[i].mtime}]; ok && sum != "" {
				items[i].file.SHA256 = sum
				if rep != nil {
					rep.Add(items[i].size)
				}
				continue
			}
		}
		toHash = append(toHash, i)
	}
	// Longest-processing-time order: start multi-GB DMGs at t=0 so no single large file stalls the tail.
	slices.SortStableFunc(toHash, func(a, b int) int {
		return cmp.Compare(items[b].size, items[a].size)
	})
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(runtime.GOMAXPROCS(0), 12))
	for _, idx := range toHash {
		g.Go(func() error {
			sum, err := Digest(gctx, items[idx].hashRoot, items[idx].hashName, rep)
			if err != nil {
				return err
			}
			items[idx].file.SHA256 = sum
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i := range items {
		if j := items[i].cloneFrom; j >= 0 {
			items[i].file.SHA256 = items[j].file.SHA256
			if rep != nil {
				rep.Add(items[i].size)
			}
		}
	}
	enc := json.NewEncoder(out)
	for i := range items {
		if err := enc.Encode(items[i].file); err != nil {
			return err
		}
	}
	return nil
}

// Record writes a private kit's list last. The temporary list stays outside
// the kit, so neither it nor a partial copy can become part of the record.
func Record(ctx context.Context, rep *work.Report, dir string) error {
	return RecordWithOptions(ctx, rep, dir, RecordOptions{})
}

// RecordWithClones is Record with a map of same-run APFS-cloned paths (relDst -> relSrc) inside DIR,
// hashing each canonical copy once and reusing its digest for clones with identical (size, mtime).
func RecordWithClones(ctx context.Context, rep *work.Report, dir string, clones map[string]string) error {
	return RecordWithOptions(ctx, rep, dir, RecordOptions{Clones: clones})
}

// RecordInstalled lists the final contents after the writer adopts the given userspace row.
func RecordInstalled(ctx context.Context, rep *work.Report, dir, inPlace string) error {
	if inPlace == "" {
		return errors.New("missing installer userspace row")
	}
	return RecordWithOptions(ctx, rep, dir, RecordOptions{InPlace: inPlace})
}

// RecordWithOptions writes kit-files.jsonl using optional in-place userspace adoption, clone hints,
// and same-process verified inode digests.
func RecordWithOptions(ctx context.Context, rep *work.Report, dir string, opts RecordOptions) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := os.CreateTemp(filepath.Dir(dir), ".kit-list-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := OthersCanChange(ctx, dir, true); err != nil {
		f.Close()
		return err
	}
	s := safety{owners: true, batch: true, checked: map[string]bool{}}
	err = list(ctx, root, f, rep, s.inspect(ctx, root, dir, opts.InPlace), opts.InPlace, opts.Clones, opts.Known)
	if err == nil {
		err = s.flush(ctx)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return unix.RenamexNp(f.Name(), filepath.Join(dir, ListName), unix.RENAME_EXCL)
}

// CheckKit checks permissions and reads back the complete tree before the
// assembler writes anything. A changed or extra entry changes the list digest.
func CheckKit(dir string, owners bool) func(context.Context, *work.Report) error {
	return func(ctx context.Context, rep *work.Report) error {
		err := check(ctx, rep, dir, owners)
		if err == nil || ctx.Err() != nil {
			return err
		}
		return &work.Stop{What: "The installation files could not be checked", Why: err.Error(), Left: "Assembly has not started", Do: []string{"Make the installation files again."}, Err: err}
	}
}

// inspect checks every entry without following a link outside the kit. The
// writer adopts the one row already on the drive and verifies it there.
func (s *safety) inspect(ctx context.Context, root *os.Root, dir, inPlace string) func(string, fs.DirEntry) error {
	return func(name string, d fs.DirEntry) error {
		path := filepath.Join(dir, name)
		if err := s.path(ctx, path, false); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if inPlace != "" && filepath.Base(name) == "golden_gate_userspace" {
				return nil
			} // list verifies its exact target
			if _, err := root.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
}

func check(ctx context.Context, rep *work.Report, dir string, owners bool) error {
	if err := OthersCanChange(ctx, dir, owners); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	s := safety{owners: owners, batch: true, checked: map[string]bool{}}
	if err := s.path(ctx, filepath.Join(dir, ListName), false); err != nil {
		return err
	}
	want, err := Digest(ctx, root, ListName, rep)
	if err != nil {
		return err
	}
	got := sha256.New()
	err = list(ctx, root, got, rep, s.inspect(ctx, root, dir, ""), "", nil, nil)
	if err != nil {
		return err
	}
	if err := s.flush(ctx); err != nil {
		return err
	}
	if hex.EncodeToString(got.Sum(nil)) != want {
		return errors.New("the contents differ from the list made when the kit was staged")
	}
	return nil
}
