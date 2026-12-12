package cryptex

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/lythka/hao/core/diskio"
)

var (
	bigEndian    = binary.BigEndian
	littleEndian = binary.LittleEndian
)

type command func(context.Context, string, ...string) ([]byte, error)

func apple(ctx context.Context, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, name, args...)
	b, err := c.Output()
	if e, ok := err.(*exec.ExitError); ok {
		return nil, fmt.Errorf("%s: %w: %s", name, err, e.Stderr)
	}
	return b, err
}

// Tools are the programs a step starts and the place it reports to.
type Tools struct {
	// DMG owns disk image attach, detach, creation, ownership, and APFS cryptex sealing (disk/dmg).
	DMG diskio.DMG
	// Apple runs one of macOS's non-disk helper tools (cp, ditto, chflags, sw_vers) and returns its output. Nil is the tools of this Mac.
	Apple func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Say gets a line for the build's log.
	Say func(string)

	// shrink stands in for a new image's size in a test, which has no use for gigabytes of spare room
	shrink func(int64) int64
}

// sized is the size a new image is made with.
func (t *Tools) sized(n int64) int64 {
	if t.shrink != nil {
		return t.shrink(n)
	}
	return n
}

func (t *Tools) apple() command {
	if t.Apple == nil {
		return apple
	}
	return t.Apple
}

func (t *Tools) say(format string, a ...any) {
	if t.Say != nil {
		t.Say(fmt.Sprintf(format, a...))
	}
}

const (
	chflags  = "/usr/bin/chflags"
	unlocked = "noschg,nouchg,norestricted"
)

func (t *Tools) requireDMG() (diskio.DMG, error) {
	if t.DMG == nil {
		return nil, errors.New("cryptex: disk engine (DMG) not configured")
	}
	return t.DMG, nil
}

func (t *Tools) sealImage(ctx context.Context, image string) (string, error) {
	d, err := t.requireDMG()
	if err != nil {
		return "", err
	}
	return d.SealCryptex(ctx, image)
}

func (t *Tools) createCryptex(ctx context.Context, image string, size int64, like string) error {
	d, err := t.requireDMG()
	if err != nil {
		return err
	}
	return d.CreateCryptex(ctx, image, size, like)
}

// attach mounts the image file IMAGE at the new folder DIR, with owners, and returns what detaches it.
func (t *Tools) attach(ctx context.Context, image, dir string, writable bool) (func() error, error) {
	d, err := t.requireDMG()
	if err != nil {
		return nil, err
	}
	return d.Attach(ctx, image, dir, writable)
}

// remove deletes PATH, a file, link or tree, whatever flags protect it. Nothing there is no error.
func (t *Tools) remove(ctx context.Context, path string) error {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	flag := "-RP"
	if st.Mode()&os.ModeSymlink != 0 {
		flag = "-h"
	}
	if _, err := t.apple()(ctx, chflags, flag, unlocked, path); err != nil {
		return err
	}
	return os.RemoveAll(path)
}

// treeSize is the sum of the sizes of everything in the tree at ROOT that is not a folder, links by their own size;
// a link to a folder does not count. STORED: the blocks the volume keeps each in, which for a compressed file is less
// than its size.
func treeSize(ctx context.Context, root string, stored bool) (int64, error) {
	var sum int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return context.Cause(ctx)
		}
		if d.Type()&os.ModeSymlink != 0 {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return nil
			}
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if sum += st.Size(); stored {
			sum += st.Sys().(*syscall.Stat_t).Blocks*512 - st.Size()
		}
		return nil
	})
	return sum, err
}

// usedBytes is what the files and metadata of the volume mounted at MOUNT take.
func usedBytes(mount string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(mount, &st); err != nil {
		return 0, err
	}
	return int64(st.Blocks-st.Bfree) * int64(st.Bsize), nil
}

// fittedSize is the image size for a volume whose files will take NEED bytes: room for the file system's own records,
// the seal's integrity data and APFS's reserve, rounded up to 1 MiB.
func fittedSize(need int64) int64 {
	size := need + max(1<<30, need*3/100)
	return (size + 1<<20 - 1) / (1 << 20) * (1 << 20)
}

// rootMeta is the mode and flags of a mounted volume's top folder.
type rootMeta struct {
	mode  uint32
	flags uint32
}

func metaOf(path string) (rootMeta, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return rootMeta{}, fmt.Errorf("%s: %w", path, err)
	}
	return rootMeta{uint32(st.Mode) & 0o7777, st.Flags}, nil
}

func (m rootMeta) apply(path string) error {
	if err := syscall.Chmod(path, m.mode); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := setFlags(path, int(m.flags)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
