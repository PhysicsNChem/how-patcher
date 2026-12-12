package runtime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
)

const flagsLocked = 0x00020000 | 0x00000002 | 0x00080000

// The launchers of the programs in the App and OS cryptexes (patches/golden-gate-userspace/src/cryptex_stubs.py).
// hao-image-payload scans a root that has the cryptexes where the running system grafts them, so their arm64-only
// programs (Safari's helpers, WebKit's XPC services) are listed under that prefix, where the System has only empty
// graft points. A cryptex is a sealed image: the launchers go into the files of the image the cryptex step builds,
// before it is sealed, with Embed's checks: the exact source hash, the bundle files the launcher binds, and the merged
// file's recorded hash. Unlike Embed, every program of the cryptex must get its launcher: the image is built from the
// exact files the payload saw.

const cryptexes = "System/Volumes/Preboot/Cryptexes/"

// Launchers is a hao payload's embed manifest, read once.
type Launchers struct {
	payload  string
	manifest *pyjson.Object
}

// ReadLaunchers reads the embed manifest of the hao payload PAYLOAD.
func ReadLaunchers(payload string) (*Launchers, error) {
	payload = realpath(payload)
	data, err := os.ReadFile(filepath.Join(payload, "embed/manifest.json"))
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(payload, "embed/manifest.json"), err)
	}
	m, ok := v.(*pyjson.Object)
	if !ok {
		return nil, unsafef("embed/manifest.json: malformed (not an object)")
	}
	return &Launchers{payload, m}, nil
}

// Programs are the manifest's entries for the programs of cryptex NAME (App, OS), the first of each path.
func (l *Launchers) Programs(name string) ([]*pyjson.Object, error) {
	list, err := entries(l.manifest)
	if err != nil {
		return nil, unsafef("embed/manifest.json: malformed (%s)", err)
	}
	prefix, seen := cryptexes+name+"/", map[string]bool{}
	var out []*pyjson.Object
	for _, e := range list {
		p, err := text(e, "path")
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(p, prefix) && !seen[p] {
			seen[p] = true
			out = append(out, e)
		}
	}
	return out, nil
}

// rebase is ENTRY with its program's and bound files' paths relative to the cryptex's root; a bound file outside it
// is refused.
func rebase(entry *pyjson.Object, name string) (*pyjson.Object, error) {
	prefix := cryptexes + name + "/"
	strip := func(p string) (string, error) {
		if rel, ok := strings.CutPrefix(p, prefix); ok && rel != "" {
			return rel, nil
		}
		return "", fmt.Errorf("%s: %s is not in the %s cryptex", entry.Str("path"), p, name)
	}
	out := pyjson.Clone(entry).(*pyjson.Object)
	rel, err := strip(entry.Str("path"))
	if err != nil {
		return nil, err
	}
	out.Set("path", rel)
	for _, b := range out.List("bound") {
		if b, ok := b.(*pyjson.Object); ok && b.Has("file") {
			if rel, err = strip(b.Str("file")); err != nil {
				return nil, err
			}
			b.Set("file", rel)
		}
	}
	return out, nil
}

// Embed gives every program of cryptex NAME, mounted writable at MOUNT, the launcher slice the payload has for it, in
// place: the same file, owner, mode and flags. It says how many programs have their launcher and how many had it
// already, and fails unless every program has it.
func (l *Launchers) Embed(name, mount string) (embedded, already int, err error) {
	mount = realpath(mount)
	selected, err := l.Programs(name)
	if err != nil || len(selected) == 0 {
		return 0, 0, err
	}
	if err := manifestNames("embed", l.manifest, "path", "stub"); err != nil {
		return 0, 0, err
	}
	var refused []string
	for _, original := range selected {
		why, had, err := l.embed(original, name, mount)
		switch {
		case err != nil:
			return 0, 0, err
		case why != "":
			refused = append(refused, fmt.Sprintf("%s (%s)", original.Str("path"), why))
			continue
		case had:
			already++
		}
		embedded++
	}
	if len(refused) > 0 {
		return 0, 0, fmt.Errorf("%s cryptex: %d of %d hao stubs not embedded: %s", name, len(refused), len(selected), strings.Join(refused[:min(10, len(refused))], "; "))
	}
	return embedded, already, nil
}

// embed gives the one program of ENTRY its launcher. WHY says why it does not get one; HAD that it had it already.
func (l *Launchers) embed(entry *pyjson.Object, name, mount string) (why string, had bool, err error) {
	e, err := rebase(entry, name)
	if err == nil && e.Get("mode") == "translate" {
		err = errors.New("translate entries are not supported in a cryptex")
	}
	var stubPath string
	if err == nil {
		if _, err = inside(mount, e.Get("path"), true); err == nil {
			stubPath, err = inside(filepath.Join(l.payload, "embed"), e.Get("stub"), false)
		}
	}
	if err != nil {
		return err.Error(), false, nil
	}
	stub, err := os.ReadFile(stubPath)
	if err != nil {
		return "", false, err
	}
	rel := e.Str("path")
	f := openTarget(mount, rel)
	if f == nil {
		return "missing", false, nil
	}
	defer f.Close()
	if why := checkBound(mount, e, stub); why != "" {
		return why, false, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", false, err
	}
	result, err := text(e, "result_sha256")
	if err != nil {
		return "", false, err
	}
	digest := work.SHA256(data)
	if digest == result {
		return "", true, nil
	}
	if source, err := text(e, "source_sha256"); err != nil || digest != source {
		return "source hash differs", false, err
	}
	merged, err := codesig.Combine(data, stub, false)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", entry.Str("path"), err)
	}
	if work.SHA256(merged) != result {
		return "merge result differs", false, nil
	}
	// the cryptex's copy keeps Apple's flags: those that stop a write are taken off for it and put back
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", false, err
	}
	if st.Flags&flagsLocked != 0 {
		if err := unix.Fchflags(int(f.Fd()), int(st.Flags&^flagsLocked)); err != nil {
			return "", false, err
		}
		defer func() { err = errors.Join(err, unix.Fchflags(int(f.Fd()), int(st.Flags))) }()
	}
	w := openTargetRW(mount, rel)
	if w == nil {
		return "", false, fmt.Errorf("%s: not written (not a regular file)", filepath.Join(mount, rel))
	}
	_, werr := w.WriteAt(merged, 0)
	if werr == nil {
		werr = w.Truncate(int64(len(merged)))
	}
	return "", false, errors.Join(werr, w.Close())
}

// openTargetRW opens REL under a private writable staged cryptex mount for in-place rewrite.
func openTargetRW(root, rel string) *os.File {
	parts, err := relative(rel)
	if err != nil {
		return nil
	}
	tfd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	top := os.NewFile(uintptr(tfd), root)
	dir, _, err := dirAt(top, parts[:len(parts)-1])
	top.Close()
	if err != nil {
		return nil
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), parts[len(parts)-1], unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), rel)
	if !regular(f) {
		f.Close()
		return nil
	}
	return f
}
