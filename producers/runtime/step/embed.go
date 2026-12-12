package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/core/pyjson"
)

var (
	legacyRequired = []any{"sbin/launchd", "usr/libexec/xpcproxy"}
	aotDirs        = []string{"usr/lib/hao/aot", "private/var/db/hao"}
	machoMagics    = [][]byte{{0xca, 0xfe, 0xba, 0xbe}, {0xca, 0xfe, 0xba, 0xbf}, {0xcf, 0xfa, 0xed, 0xfe}, {0xce, 0xfa, 0xed, 0xfe}}
	le             = codesigLE{}
)

type codesigLE struct{}

func (codesigLE) u32(b []byte, at int) uint32 {
	if at < 0 || at+4 > len(b) {
		var v [4]byte
		if at >= 0 && at < len(b) {
			copy(v[:], b[at:])
		}
		return uint32(v[0]) | uint32(v[1])<<8 | uint32(v[2])<<16 | uint32(v[3])<<24
	}
	return uint32(b[at]) | uint32(b[at+1])<<8 | uint32(b[at+2])<<16 | uint32(b[at+3])<<24
}

func (l codesigLE) u64(b []byte, at int) uint64 {
	return uint64(l.u32(b, at)) | uint64(l.u32(b, at+4))<<32
}

func cut(b []byte, from, to uint64) []byte {
	n := uint64(len(b))
	from, to = min(from, n), min(to, n)
	if from >= to {
		return nil
	}
	return b[from:to]
}

// containsASCIIFold reports whether data contains the lowercase ASCII needle case-insensitively without allocating.
func containsASCIIFold(data []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(data) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first - ('a' - 'A')
	limit := len(data) - n
	for i := 0; i <= limit; i++ {
		b := data[i]
		if b != first && b != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			c := data[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// haoSlice says of the x86 slice MO whether it is a hao executable (an executable that names libhao in any form: a
// library load command of any kind whose name is libhao*, or the bytes "libhao" anywhere), whether it has
// __TEXT,__hao_cli, and its __hao_slice record (nil without one).
func haoSlice(mo []byte) (libhao, cli bool, record []byte, err error) {
	libhao = containsASCIIFold(mo, "libhao")
	for c, err := range codesig.LoadCommands(mo, "Mach-O", 0) {
		if err != nil {
			return false, false, nil, err
		}
		off, size := c.Off, c.Size
		switch {
		case (c.Cmd == 0xC || c.Cmd == 0x80000018 || c.Cmd == 0x8000001F || c.Cmd == 0x20 || c.Cmd == 0x80000023) && size >= 24:
			name := codesig.CString(cut(mo, uint64(off)+uint64(le.u32(mo, off+8)), uint64(off+size)))
			base := name[bytes.LastIndexByte(name, '/')+1:]
			libhao = libhao || bytes.HasPrefix(bytes.ToLower(base), []byte("libhao"))
		case c.Cmd == codesig.LCSegment64 && size >= 72 && string(bytes.TrimRight(mo[off+8:off+24], "\x00")) == "__TEXT":
			for k := range min(int(le.u32(mo, off+64)), (size-72)/80) {
				at := off + 72 + 80*k
				sect := string(bytes.TrimRight(mo[at:at+16], "\x00"))
				cli = cli || sect == "__hao_cli"
				if sect == "__hao_slice" {
					n, fo := le.u64(mo, at+40), uint64(le.u32(mo, at+48))
					record = []byte{}
					if n == 32 && fo+n <= uint64(len(mo)) {
						record = mo[fo : fo+n]
					}
				}
			}
		}
	}
	return libhao, cli, record, nil
}

// stubBinding looks at every x86 slice of DATA (x86_64 of any subtype, i386). found is false if none is a hao stub:
// an executable naming libhao, other than hao's launcher. Otherwise why is "" if every such slice's
// __TEXT,__hao_slice record names the cdhash of DATA's arm slice, else why not: hao runs only that slice under the
// stub. A slice with the launcher's __TEXT,__hao_cli marker counts as the launcher only where CLIOK says this file
// is the payload's own launcher; anywhere else the marker proves nothing.
// mayHoldStub says whether stubBinding could find anything in the file F whose first bytes are HEAD (up to 4096): only an
// x86 slice that is a program (MH_EXECUTE), or that is no 64-bit Mach-O, is looked at. It reads 16 bytes per x86 slice of
// a fat file and answers yes whenever the head cannot decide, so the whole file is read and checked as before.
func mayHoldStub(f io.ReaderAt, head []byte) (bool, error) {
	if len(head) < 32 {
		return true, nil
	}
	x86 := func(cpu uint32) bool { return cpu == codesig.CPUX8664 || cpu == 7 }
	switch magic := le.u32(head, 0); magic {
	case codesig.Magic64:
		return x86(le.u32(head, 4)) && le.u32(head, 12) == 2, nil
	case 0xBEBAFECA, 0xBFBAFECA: // a fat file, read as codesig.Slices reads it
		st, err := f.(interface{ Stat() (os.FileInfo, error) }).Stat()
		if err != nil {
			return false, err
		}
		size := uint64(st.Size())
		n, entry := uint64(binary.BigEndian.Uint32(head[4:])), uint64(20)
		if magic == 0xBFBAFECA {
			entry = 32
		}
		if 8+n*entry > uint64(len(head)) {
			return true, nil
		}
		type part struct{ cpu, off, n uint64 }
		parts := make([]part, n)
		for k := range n {
			e := head[8+k*entry:]
			p := part{cpu: uint64(binary.BigEndian.Uint32(e)), off: uint64(binary.BigEndian.Uint32(e[8:])), n: uint64(binary.BigEndian.Uint32(e[12:]))}
			if entry == 32 {
				p.off, p.n = binary.BigEndian.Uint64(e[8:]), binary.BigEndian.Uint64(e[16:])
			}
			if p.off+p.n < p.off || p.off+p.n > size {
				return false, nil // codesig.Slices gives no slices for such a file: nothing to find
			}
			parts[k] = p
		}
		for _, p := range parts {
			if !x86(uint32(p.cpu)) {
				continue
			}
			if p.n < 16 {
				return true, nil
			}
			var b [16]byte
			if _, err := f.ReadAt(b[:], int64(p.off)); err != nil {
				return false, err
			}
			if !bytes.Equal(b[:4], machoMagics[2]) && !bytes.Equal(b[:4], machoMagics[3]) || le.u32(b[:], 12) == 2 {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil // codesig.Slices reads no other form
}

func stubBinding(data []byte, cliOK func([]byte) bool) (why string, found bool) {
	sl := codesig.Slices(data)
	first := func(s string) {
		if why == "" {
			why = s
		}
	}
	for _, s := range sl {
		mo := s.Data
		if s.CPU != codesig.CPUX8664 && s.CPU != 7 {
			continue
		}
		if len(mo) < 4 || !bytes.Equal(mo[:4], machoMagics[2]) && !bytes.Equal(mo[:4], machoMagics[3]) {
			return "an x86 slice that is not a Mach-O", true
		}
		if le.u32(mo, 12) != 2 {
			continue
		}
		libhao, cli, record, err := haoSlice(mo)
		if err != nil {
			return fmt.Sprintf("an unreadable x86 slice (%s)", err), true
		}
		if !libhao || cli && cliOK != nil && cliOK(data) {
			continue
		}
		found = true
		switch {
		case record == nil:
			first("a hao stub without a __hao_slice record (legacy: it would run any arm slice)")
		case len(record) < 9 || string(record[:8]) != "haoslice" || record[8] != 1:
			first("a hao stub whose __hao_slice record is malformed")
		default:
			arm := codesig.ArmSlice(data)
			valid := false
			var c codesig.Verdict
			if arm != nil {
				var err error
				c, err = codesig.Check(arm)
				valid = err == nil && c.Verdict == "valid"
			}
			switch {
			case !valid && arm != nil:
				first("a hao stub whose arm slice is not signed validly")
			case !valid:
				first("a hao stub whose arm slice is missing")
			case record[9] != c.HashType || !bytes.Equal(record[12:32], c.CDHash):
				first("a hao stub whose __hao_slice record names another arm slice")
			}
		}
	}
	if !found {
		return "", false
	}
	return why, true
}

type problem struct{ path, why string }

func isMachOMagic(head []byte) bool {
	return len(head) >= 4 && (bytes.Equal(head[:4], machoMagics[0]) || bytes.Equal(head[:4], machoMagics[1]) ||
		bytes.Equal(head[:4], machoMagics[2]) || bytes.Equal(head[:4], machoMagics[3]))
}

// legacyStubs lists every Mach-O in SYSTEM (fat or thin) with a hao stub that does not name the file's arm slice,
// and every file or folder the scan cannot read: it cannot say there is no stub there. Symbolic links are not
// followed; each inode is read once.
func legacyStubs(ctx context.Context, rep *work.Report, system string, cliOK func(rel string, data []byte) bool) ([]problem, error) {
	type inode struct {
		dev int32
		ino uint64
	}
	var seenMu sync.Mutex
	seen := map[inode]bool{}
	var out []problem
	var mu sync.Mutex
	add := func(p problem) { mu.Lock(); out = append(out, p); mu.Unlock() }
	unreadable := func(rel string, err error) {
		add(problem{rel, fmt.Sprintf("not readable (%s): not checked", oserr(under(err), "").strerror())})
	}
	topFD, err := unix.Open(system, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		unreadable(".", err)
		return out, nil
	}
	top := os.NewFile(uintptr(topFD), system)

	walkCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var errOnce sync.Once
	var firstErr error
	fail := func(err error) {
		if err != nil {
			errOnce.Do(func() { firstErr = err; cancel() })
		}
	}

	workers := min(16, max(2, goruntime.NumCPU()))
	sem := make(chan struct{}, workers-1)
	bufPool := sync.Pool{New: func() any { b := make([]byte, 4096); return &b }}
	var wg sync.WaitGroup

	var walk func(dir *os.File, rel string, buf []byte)
	walk = func(dir *os.File, rel string, buf []byte) {
		defer dir.Close()
		if cerr := context.Cause(walkCtx); cerr != nil {
			fail(cerr)
			return
		}
		names, err := dir.Readdirnames(-1)
		if err != nil {
			r := rel
			if r == "" {
				r = "."
			}
			unreadable(r, err)
			return
		}
		dirFd := int(dir.Fd())
		var subdirs []string
		for _, leaf := range names {
			if cerr := context.Cause(walkCtx); cerr != nil {
				fail(cerr)
				return
			}
			childRel := leaf
			if rel != "" {
				childRel = rel + "/" + leaf
			}
			var st unix.Stat_t
			if err := unix.Fstatat(dirFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				unreadable(childRel, err)
				continue
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				subdirs = append(subdirs, leaf)
			case unix.S_IFREG:
				if st.Size < 4096 {
					continue
				}
				if st.Nlink > 1 {
					key := inode{st.Dev, st.Ino}
					seenMu.Lock()
					dup := seen[key]
					if !dup {
						seen[key] = true
					}
					seenMu.Unlock()
					if dup {
						continue
					}
				}
				fd, err := unix.Openat(dirFd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					unreadable(childRel, err)
					continue
				}
				n := 0
				var rerr error
				for n < len(buf) {
					k, err := unix.Read(fd, buf[n:])
					if err == unix.EINTR {
						continue
					}
					if err != nil {
						rerr = err
						break
					}
					if k == 0 {
						break
					}
					n += k
				}
				if rerr != nil {
					_ = unix.Close(fd)
					unreadable(childRel, rerr)
					continue
				}
				head := buf[:n]
				if !isMachOMagic(head) {
					_ = unix.Close(fd)
					continue
				}
				f := os.NewFile(uintptr(fd), childRel)
				need, err := mayHoldStub(f, head)
				if err != nil || !need {
					f.Close()
					if err != nil {
						unreadable(childRel, err)
					}
					continue
				}
				rest, err := io.ReadAll(f)
				f.Close()
				if err != nil {
					unreadable(childRel, err)
					continue
				}
				data := make([]byte, len(head)+len(rest))
				copy(data, head)
				copy(data[len(head):], rest)
				var ok func([]byte) bool
				if cliOK != nil {
					ok = func(d []byte) bool { return cliOK(childRel, d) }
				}
				if why, _ := stubBinding(data, ok); why != "" {
					add(problem{childRel, why})
				}
			}
		}
		for _, sub := range subdirs {
			if cerr := context.Cause(walkCtx); cerr != nil {
				fail(cerr)
				return
			}
			childRel := sub
			if rel != "" {
				childRel = rel + "/" + sub
			}
			cfd, err := unix.Openat(dirFd, sub, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				unreadable(childRel, err)
				continue
			}
			child := os.NewFile(uintptr(cfd), childRel)
			select {
			case sem <- struct{}{}:
				wg.Add(1)
				go func(f *os.File, r string) {
					defer wg.Done()
					defer func() { <-sem }()
					bp := bufPool.Get().(*[]byte)
					defer bufPool.Put(bp)
					walk(f, r, *bp)
				}(child, childRel)
			default:
				walk(child, childRel, buf)
			}
		}
	}

	bp := bufPool.Get().(*[]byte)
	walk(top, "", *bp)
	bufPool.Put(bp)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	slices.SortFunc(out, func(a, b problem) int {
		if c := strings.Compare(a.path, b.path); c != 0 {
			return c
		}
		return strings.Compare(a.why, b.why)
	})
	return out, nil
}

// under gives the system's error inside ERR.
func under(err error) error {
	var no unix.Errno
	if errors.As(err, &no) {
		return no
	}
	return err
}

// regionFileKept reports whether NAME in an AOT folder is a guest-record region file the runtime would read
// (`<cache UUID>.region`, a 32-byte header of magic, version 1, size 32 and that cache UUID): a regular file with
// one link, owned by the installing user (root:wheel when root installs) and writable by no one else. Such a file
// is already root's, so keeping it adopts nothing, and nothing makes it again.
func regionFileKept(dir int, name string, st *unix.Stat_t) bool {
	if len(name) != 39 || !strings.HasSuffix(name, ".region") || strings.Trim(name[:32], "0123456789abcdef") != "" {
		return false
	}
	euid := uint32(os.Geteuid())
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Mode&0o022 != 0 || st.Uid != euid || euid == 0 && st.Gid != 0 {
		return false
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	h := make([]byte, 32)
	n, _ := unix.Read(fd, h)
	return n == 32 && string(h[:8]) == "HAOREGF\x00" && le.u32(h, 8) == 1 && le.u32(h, 12) == 32 && hex.EncodeToString(h[16:32]) == name[:32]
}

// ensureAOTDirs plans creation/cleanup of the root-owned AOT cache folders, recording removals
// of everything except KEEP (the payload's caches installed into usr/lib/hao/aot) and valid
// guest-record region files. What is in a folder already is not adopted.
func ensureAOTDirs(system, stageDir string, errs *[]string, keep map[string]bool, plannedDirs *[]string) ([]string, []string) {
	done := []string{}
	removedPaths := []string{}
	root := os.Geteuid() == 0
	for _, rel := range aotDirs {
		d := filepath.Join(system, rel)
		parent := filepath.Dir(d)
		parentWillExist := stageDir != "" && isDir(filepath.Join(stageDir, filepath.Dir(rel)))
		if !parentWillExist {
			if _, err := inside(system, path.Dir(rel), false); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s (%s)", rel, err))
				continue
			}
			if !isDir(parent) || isLink(parent) {
				r, _ := filepath.Rel(system, parent)
				done = append(done, rel+" (skipped: no "+r+")")
				continue
			}
		}
		var st unix.Stat_t
		if isLink(d) || unix.Stat(d, &st) == nil && !isDir(d) {
			*errs = append(*errs, rel+" (exists and is not a directory)")
			continue
		}
		if plannedDirs != nil {
			*plannedDirs = append(*plannedDirs, rel)
		}
		removed, regions := 0, 0
		if isDir(d) {
			if fd, err := unix.Open(d, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0); err == nil {
				f := os.NewFile(uintptr(fd), d)
				names, _ := f.Readdirnames(-1)
				slices.Sort(names)
				for _, name := range names {
					if rel == aotDirs[0] && keep[name] {
						continue
					}
					var est unix.Stat_t
					if err := unix.Fstatat(fd, name, &est, unix.AT_SYMLINK_NOFOLLOW); err != nil {
						continue
					}
					if est.Mode&unix.S_IFMT == unix.S_IFDIR {
						*errs = append(*errs, path.Join(rel, name)+" (a directory: not removed)")
						continue
					}
					if regionFileKept(fd, name, &est) {
						regions++
						continue
					}
					removed++
					removedPaths = append(removedPaths, path.Join(rel, name))
				}
				f.Close()
			}
		}
		if removed != 0 {
			done = append(done, fmt.Sprintf("%s (%d earlier files removed)", rel, removed))
		}
		if regions != 0 {
			done = append(done, fmt.Sprintf("%s (%d region files kept)", rel, regions))
		}
		uid := uint32(os.Geteuid())
		if root {
			uid = 0
		}
		done = append(done, fmt.Sprintf("%s (uid %d, mode %o)", rel, uid, 0o755))
	}
	return done, removedPaths
}

// machoUUID gives the LC_UUID (hex) of the thin 64-bit Mach-O at PATH, or "" (ok false).
func machoUUID(p string) (string, bool) {
	mo, err := os.ReadFile(p)
	if err != nil || len(mo) < 4 || !bytes.Equal(mo[:4], machoMagics[2]) {
		return "", false
	}
	for c, err := range codesig.LoadCommands(mo, p, 0) {
		if err != nil {
			return "", false
		}
		if c.Cmd == codesig.LCUUID {
			if c.Size >= 24 {
				return hex.EncodeToString(mo[c.Off+8 : c.Off+24]), true
			}
			return "", false
		}
	}
	return "", false
}

const aotCPUBaseline = 0x1f // aes, pclmul, avx, f16c, rdrand: every supported Mac

func hexName(name string, n int, suffix string) bool {
	return len(name) == 32+len(suffix) && strings.HasSuffix(name, suffix) && strings.Trim(name[:32], "0123456789abcdef") == "" && n == 32
}

func plainFile(p string) bool { return !isLink(p) && isFile(p) }

func head(p string, n int) []byte {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	b := make([]byte, n)
	got, _ := io.ReadFull(f, b)
	return b[:got]
}

func fileSize(p string) int64 {
	var st unix.Stat_t
	if unix.Stat(p, &st) != nil {
		return 0
	}
	return st.Size
}

// checkAOTCaches looks at the caches in usr/lib/hao/aot (include/hao/aot.h: magic, version 10, the guest UUID at
// 16, the generating libhao at 32, the kind of code identity at 96 and the CPU profile at 136, in a 144-byte
// header): it keeps those of the installed libhao that are bound to a signed guest's cdhash and need no CPU feature
// beyond the baseline, and removes the rest; then the mapped-code companions and retired metadata files. It gives
// the record.
func checkAOTCaches(system, stageDir string, errs *[]string, alreadyRemoved []string, plannedRemovals *[]string) *pyjson.Object {
	d := filepath.Join(system, aotDirs[0])
	skipRemoved := map[string]bool{}
	for _, r := range alreadyRemoved {
		skipRemoved[r] = true
	}
	libPath := filepath.Join(system, "usr/lib/hao/libhao.dylib")
	if stageDir != "" {
		if sp := filepath.Join(stageDir, "usr/lib/hao/libhao.dylib"); plainFile(sp) {
			libPath = sp
		}
	}
	gen, haveGen := machoUUID(libPath)
	var genValue any
	if haveGen {
		genValue = gen
	}
	caches, size := 0, int64(0)
	removed := []any{}
	record := func() *pyjson.Object {
		return pyjson.New().Set("libhao_uuid", genValue).Set("caches", caches).Set("bytes", size).
			Set("removed_stale", removed)
	}
	rmFile := func(_, name string) {
		if plannedRemovals != nil {
			*plannedRemovals = append(*plannedRemovals, path.Join(aotDirs[0], name))
		}
		removed = append(removed, name)
	}
	if !isDir(d) || isLink(d) {
		return record()
	}
	list := func() []string {
		entries, _ := os.ReadDir(d)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if skipRemoved[path.Join(aotDirs[0], e.Name())] {
				continue
			}
			names = append(names, e.Name())
		}
		slices.Sort(names)
		return names
	}
	valid := map[string]bool{}
	for _, name := range list() {
		if !hexName(name, 32, ".aot") {
			continue
		}
		f := filepath.Join(d, name)
		if !plainFile(f) {
			continue // ensureAOTDirs reported it
		}
		h := head(f, 144)
		if len(h) == 144 && string(h[:8]) == "HAOAOT2\x00" && le.u32(h, 8) == 10 && le.u32(h, 12) == 144 && le.u32(h, 96) == 1 &&
			le.u64(h, 136)&^aotCPUBaseline == 0 && hex.EncodeToString(h[16:32]) == name[:32] && haveGen && hex.EncodeToString(h[32:48]) == gen {
			valid[name[:32]] = true
			caches++
			size += fileSize(f)
		} else {
			rmFile(f, name)
		}
	}
	// Mapped code and its pin are one optional companion pair. An orphan, stale generator, bad embedded identity or
	// digest removes both; the ordinary cache remains usable. This is cleanup, not executable admission.
	names := list()
	var uuids []string
	for _, n := range names {
		if (hexName(n, 32, ".aot9") || hexName(n, 32, ".aot9.sha256")) && !slices.Contains(uuids, n[:32]) {
			uuids = append(uuids, n[:32])
		}
	}
	slices.Sort(uuids)
	mapped := 0
	for _, uuid := range uuids {
		pair := []string{uuid + ".aot9", uuid + ".aot9.sha256"}
		paths := []string{filepath.Join(d, pair[0]), filepath.Join(d, pair[1])}
		ok := valid[uuid] && plainFile(paths[0]) && plainFile(paths[1])
		if ok {
			ok = mappedPair(paths[0], paths[1], filepath.Join(d, uuid+".aot"))
		}
		if ok {
			mapped++
			size += fileSize(paths[0]) + fileSize(paths[1])
			continue
		}
		for i, name := range pair {
			if slices.Contains(names, name) && plainFile(paths[i]) {
				rmFile(paths[i], name)
			}
		}
	}
	// Prebuilt Swift metadata comes only from the cache family's guest region now: a retired UUID.swmd companion left
	// by an older install is removed like a stale cache.
	for _, name := range names {
		if p := filepath.Join(d, name); strings.HasSuffix(name, ".swmd") && plainFile(p) {
			rmFile(p, name)
		}
	}
	if !haveGen && len(removed) != 0 {
		*errs = append(*errs, "usr/lib/hao/libhao.dylib has no LC_UUID: AOT caches removed")
	}
	rec := record()
	rec.Set("mapped_caches", mapped)
	return rec
}

// mappedPair reports whether the mapped-code file, its pin and the ordinary cache belong together.
func mappedPair(code, pin, ordinary string) bool {
	data, err := os.ReadFile(code)
	if err != nil || len(data) < 584 {
		return false
	}
	size := uint64(len(data))
	lo, ls := le.u64(data, 552), le.u64(data, 560)
	ok := string(data[512:520]) == "HAOMAP9\x00" && le.u32(data, 520) == 9 && le.u32(data, 524) == 72 &&
		size >= 144 && 584 <= lo && lo <= size-144 && 144 <= ls && ls <= size-lo
	if ok {
		h := cut(data, lo, lo+144)
		standard := head(ordinary, 144)
		// Translation sizes and layouts may differ, identities may not.
		ok = len(h) == 144 && len(standard) == 144 && bytes.Equal(h[:64], standard[:64]) && bytes.Equal(h[96:144], standard[96:144]) && le.u64(h, 80) == ls
	}
	digest := sha256.Sum256(data)
	return ok && bytes.Equal(head(pin, 33), digest[:])
}

// checkBound says why the stub's special slots -1 (Info.plist) and -3 (resource seal) are not what the manifest
// entry's "bound" list says, or that a bound file in SYSTEM has not that hash; "" if all is as listed. Entries that
// predate the list are accepted only if their stub binds no resource seal.
func checkBound(system string, e *pyjson.Object, stub []byte) string {
	bv, hasBound := e.Get("bound"), e.Has("bound")
	listed := map[uint32]*pyjson.Object{}
	if hasBound {
		list, ok := bv.([]any)
		if !ok {
			return "bad bound entry or stub signature: bound is not a list"
		}
		for _, x := range list {
			b, ok := x.(*pyjson.Object)
			n, isNumber := get(b, "slot").(interface{ Int64() (int64, error) })
			if !ok || !isNumber {
				return "bad bound entry or stub signature: 'slot'"
			}
			slot, err := n.Int64()
			if err != nil {
				return "bad bound entry or stub signature: 'slot'"
			}
			listed[uint32(-slot)] = b
		}
	}
	for _, slot := range []uint32{codesig.SlotInfo, codesig.SlotResources} {
		have, err := codesig.SpecialSlots(stub, slot)
		if err != nil {
			return fmt.Sprintf("bad bound entry or stub signature: %s", err)
		}
		b, isListed := listed[slot]
		if !hasBound {
			if len(have) != 0 && slot == codesig.SlotResources {
				return "stub binds a resource seal the manifest does not name"
			}
			continue
		}
		if (len(have) != 0) != (isListed && b.Len() != 0) {
			is, says := "is empty", "not bound"
			if len(have) != 0 {
				is = "is bound"
			}
			if isListed && b.Len() != 0 {
				says = "bound"
			}
			return fmt.Sprintf("stub slot -%d %s but the manifest says %s", slot, is, says)
		}
		if !isListed || b.Len() == 0 || b.Has("section") {
			continue // nothing bound, or the stub's own carried __info_plist (in result_sha256)
		}
		name, ok := get(b, "file").(string)
		if !ok {
			return "bad bound entry or stub signature: 'file'"
		}
		f, err := inside(system, name, false)
		if err != nil {
			return err.Error()
		}
		if !isFile(f) {
			return fmt.Sprintf("bound %s missing", name)
		}
		blob, err := os.ReadFile(f)
		if err != nil {
			return fmt.Sprintf("bound %s missing", name)
		}
		differs := work.SHA256(blob) != get(b, "sha256")
		for t, h := range have {
			d, _ := codesig.Digest(t, blob)
			differs = differs || !bytes.Equal(d, h)
		}
		if differs {
			return fmt.Sprintf("bound %s differs from the one the stub binds", name)
		}
	}
	return ""
}

// openTarget opens REL under SYSTEM read-only through folder descriptors that follow no link;
// nil if it is missing, a link or not a regular file.
func openTarget(system string, rel string) *os.File {
	parts, err := relative(rel)
	if err != nil {
		return nil
	}
	tfd, err := unix.Open(system, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	top := os.NewFile(uintptr(tfd), system)
	dir, _, err := dirAt(top, parts[:len(parts)-1])
	top.Close()
	if err != nil {
		return nil
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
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

type embedded struct {
	done, already, native, missing, bound, restubbed, keptStubs, staged []string
}

func text(e *pyjson.Object, key string) (string, error) {
	s, ok := get(e, key).(string)
	if !ok {
		return "", fmt.Errorf("the embed manifest has an entry without %s", key)
	}
	return s, nil
}

// embedPrograms gives every program of the embed MANIFEST found in SYSTEM with the recorded source hash its stub
// slice, in place. A file that already has the recorded result hash counts as embedded; one whose x86_64 slice is a
// hao stub of another build gets this payload's stub when that gives the recorded result; other files that already
// carry an x86_64 slice are left alone. What is refused goes to ERRS.
// Unique single-link entries run in parallel across up to 8 workers and are assembled in exact manifest order;
// duplicate paths and multi-link inodes fall back to a sequential pass in manifest order so hard-link and repeat
// behavior is identical.
func embedPrograms(ctx context.Context, rep *work.Report, system, stageDir string, manifest *pyjson.Object, staged *staging, errs *[]string) (*embedded, error) {
	list, err := entries(manifest)
	if err != nil {
		return nil, err
	}
	if rep != nil {
		rep.PhaseOf("launchers", "programs", int64(len(list)))
	}
	paths := make([]string, len(list))
	dup := make([]bool, len(list))
	seenPath := make(map[string]bool, len(list))
	for i, e := range list {
		p, err := text(e, "path")
		if err != nil {
			return nil, err
		}
		paths[i] = p
		if seenPath[p] {
			dup[i] = true
		} else {
			seenPath[p] = true
		}
	}

	type inodeKey struct{ dev, ino uint64 }
	var stagedInodesMu sync.Mutex
	stagedInodes := map[inodeKey]string{}

	type outcome struct {
		deferred  bool // duplicate path or multi-link inode: handled sequentially in manifest order
		done      bool
		already   bool
		native    bool
		missing   bool
		bound     bool
		restubbed bool
		keptStubs bool
		staged    bool
		errMsg    string
	}
	processOne := func(e *pyjson.Object, p string, deferMultiLink bool) (outcome, error) {
		var o outcome
		if _, err := inside(system, p, true); err != nil {
			o.errMsg = fmt.Sprintf("%s (%s; not embedded)", p, err)
			return o, nil
		}
		f := openTarget(system, p)
		if f == nil {
			o.missing = true
			return o, nil
		}
		defer f.Close()
		var st unix.Stat_t
		_ = unix.Fstat(int(f.Fd()), &st)
		if deferMultiLink && st.Nlink > 1 {
			o.deferred = true
			return o, nil
		}
		ik := inodeKey{uint64(st.Dev), st.Ino}
		stagedInodesMu.Lock()
		prevPath, seen := stagedInodes[ik]
		stagedInodesMu.Unlock()
		if seen && prevPath != p {
			result, _ := text(e, "result_sha256")
			if b, rerr := os.ReadFile(filepath.Join(stageDir, filepath.FromSlash(prevPath))); rerr == nil && work.SHA256(b) == result {
				o.done, o.already = true, true
				return o, nil
			}
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return o, err
		}
		translate := get(e, "mode") == "translate"
		stubName, err := text(e, "stub")
		if err != nil {
			return o, err
		}
		stub, err := staged.read(path.Join("embed", stubName))
		if err != nil {
			return o, err
		}
		if why := checkBound(system, e, stub); why != "" {
			o.errMsg = fmt.Sprintf("%s (%s; not embedded)", p, why)
			return o, nil
		}
		if b, ok := get(e, "bound").([]any); ok {
			for _, x := range b {
				if bo, ok := x.(*pyjson.Object); ok && bo.Has("file") {
					o.bound = true // a bundle's main executable: Info.plist and seal bound
					break
				}
			}
		}
		result, err := text(e, "result_sha256")
		if err != nil {
			return o, err
		}
		source, err := text(e, "source_sha256")
		if err != nil {
			return o, err
		}
		digest := work.SHA256(data)
		if digest == result {
			o.done, o.already = true, true
			return o, nil
		}
		var merged []byte
		if digest == source {
			if merged, err = codesig.Combine(data, stub, translate); err != nil {
				return o, fmt.Errorf("%s: %w", p, err)
			}
		} else {
			old, found := stubBinding(data, nil)
			switch {
			case found: // a hao stub of another build: this payload's, if that gives the recorded result
				merged, _ = codesig.Combine(data, stub, true)
				if work.SHA256(merged) != result {
					if old != "" {
						o.errMsg = fmt.Sprintf("%s (%s; not replaced: the payload's stub is for another file)", p, old)
					} else {
						o.keptStubs = true
					}
					return o, nil
				}
				o.restubbed = true
			case translate:
				o.errMsg = fmt.Sprintf("%s (source hash differs; not translated)", p)
				return o, nil
			case codesig.HasCPU(data, codesig.CPUX8664):
				o.native = true
				return o, nil
			default:
				o.errMsg = p
				return o, nil
			}
		}
		if work.SHA256(merged) != result {
			o.errMsg = fmt.Sprintf("%s (merge result differs)", p)
			return o, nil
		}
		if why, _ := stubBinding(merged, nil); why != "" {
			o.errMsg = fmt.Sprintf("%s (the payload's stub is %s; not embedded)", p, why)
			return o, nil
		}
		dst := filepath.Join(stageDir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return o, err
		}
		if err := os.WriteFile(dst, merged, 0o755); err != nil {
			return o, err
		}
		stagedInodesMu.Lock()
		stagedInodes[ik] = p
		stagedInodesMu.Unlock()
		o.staged = true
		o.done = true
		return o, nil
	}

	outcomes := make([]outcome, len(list))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(goruntime.GOMAXPROCS(0), 16))
	for i, e := range list {
		if dup[i] {
			outcomes[i].deferred = true
			continue
		}
		g.Go(func() error {
			if err := context.Cause(gctx); err != nil {
				return err
			}
			o, err := processOne(e, paths[i], true)
			if err != nil {
				return err
			}
			outcomes[i] = o
			if !o.deferred && rep != nil {
				rep.Add(1)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	out := &embedded{}
	doneSet := make(map[string]bool, len(list))
	missingSet := make(map[string]bool)
	record := func(p string, o outcome) {
		if o.bound {
			out.bound = append(out.bound, p)
		}
		if o.missing {
			out.missing = append(out.missing, p)
			missingSet[p] = true
		}
		if o.already {
			out.already = append(out.already, p)
		}
		if o.restubbed {
			out.restubbed = append(out.restubbed, p)
		}
		if o.keptStubs {
			out.keptStubs = append(out.keptStubs, p)
		}
		if o.native {
			out.native = append(out.native, p)
		}
		if o.done {
			out.done = append(out.done, p)
			doneSet[p] = true
		}
		if o.staged {
			out.staged = append(out.staged, p)
		}
		if o.errMsg != "" {
			*errs = append(*errs, o.errMsg)
		}
	}
	for i, e := range list {
		p := paths[i]
		if !outcomes[i].deferred {
			record(p, outcomes[i])
			continue
		}
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		if rep != nil {
			rep.Add(1)
		}
		if doneSet[p] || missingSet[p] {
			continue // listed twice (payloads built before hao-embed skipped repeats)
		}
		o, err := processOne(e, p, false)
		if err != nil {
			return nil, err
		}
		record(p, o)
	}
	return out, nil
}

// replacedFiles is hao-install.py's replace step without writing: the whole-file fixes (usr/lib/dyld) come from the
// overlays, so each must be in place already; the paths that are give the record's "replaced".
func replacedFiles(system string, replace *pyjson.Object, staged *staging, errs *[]string) ([]string, error) {
	replaced := []string{}
	list, err := entries(replace)
	if err != nil {
		return nil, err
	}
	fail := func(format string, a ...any) { *errs = append(*errs, fmt.Sprintf(format, a...)) }
	for _, e := range list {
		p, err := text(e, "path")
		if err != nil {
			return nil, err
		}
		if _, err := inside(system, p, false); err != nil {
			fail("%s (%s; not replaced)", p, err)
			continue
		}
		var data []byte
		nlink := uint16(1)
		if f := openTarget(system, p); f != nil {
			data, err = io.ReadAll(f)
			var st unix.Stat_t
			unix.Fstat(int(f.Fd()), &st)
			nlink = st.Nlink
			f.Close()
			if err != nil {
				return nil, err
			}
		}
		file, err := text(e, "file")
		if err != nil {
			return nil, err
		}
		fresh, err := staged.read(path.Join("replace", file))
		if err != nil {
			return nil, err
		}
		switch result, source := get(e, "result_sha256"), get(e, "source_sha256"); {
		case work.SHA256(fresh) != result:
			fail("%s (replacement file corrupt)", p)
		case work.SHA256(data) == result:
			replaced = append(replaced, p)
		case work.SHA256(data) != source:
			fail("%s (source hash differs; fix not applicable)", p)
		case nlink != 1:
			fail("%s (has another hard link; not replaced)", p)
		default:
			replaced = append(replaced, p) // the overlays write it at its last writer's turn
		}
	}
	return replaced, nil
}
