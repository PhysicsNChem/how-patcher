// Package aot keeps the hao runtime's AOT caches true to the System they are installed on. The payload's caches were
// made from the programs as Apple signed them; a recipe that signs a program again after the payload is installed
// (Control Center's guards, the native identities) gives it another cdhash, and the runtime then ignores its cache and
// makes it again on the first boot. Look finds those caches; the assembler makes them again with the System's own
// generator (usr/libexec/hao --aot), which writes every header itself.
//
// The header is hao-runtime's include/hao/aot.h: magic "HAOAOT2", version 10 and size 144 at 8 and 12, the guest's
// LC_UUID at 16, the generating libhao's at 32, the kind of code identity at 96 (1: cdhash), its hash type at 100, the
// cdhash at 104 and the CPU profile at 136.
package aot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
)

// Where the runtime keeps its list, its caches, its generator and its libraries, in the System.
const (
	List = "usr/lib/hao/aot-list"
	Dir  = "usr/lib/hao/aot"
	Tool = "usr/libexec/hao"
	Lib  = "usr/lib/hao"
)

const (
	headerSize  = 144
	idCDHash    = 1
	cpuBaseline = 0x1f // aes, pclmul, avx, f16c, rdrand: every supported Mac (the payload's --cpu=baseline)
)

// Program is a listed program whose cache is made again.
type Program struct {
	Path string // in the System, as aot-list names it
	UUID string // its arm64 slice's LC_UUID, hex: the cache is Dir/UUID.aot
	Why  string
}

// Survey is what Look found among the listed programs.
type Survey struct {
	Listed   int
	Valid    int       // a cache the runtime takes as it is
	Stale    []Program // a cache bound to another program, signature, libhao or CPU
	Missing  []Program // no cache
	Native   int       // no arm64 slice: nothing to cache
	Absent   int       // listed, not in this System
	Unsigned int       // an arm64 slice without a signature: never cached in a System folder
	Again    int       // listed again under another path: one file, one cache
}

// Line is the survey in one line for the build's log.
func (s Survey) Line() string {
	return fmt.Sprintf("AOT caches: %d programs listed, %d valid, %d stale, %d missing, %d native, %d not here, %d unsigned, %d listed twice",
		s.Listed, s.Valid, len(s.Stale), len(s.Missing), s.Native, s.Absent, s.Unsigned, s.Again)
}

// LookOptions parameterizes Look so non-default AOT list paths, cache
// directories, and CPU feature masks require no code changes.
type LookOptions struct {
	List string
	Dir  string
	CPU  string // "baseline" (default, 0x1f), "haswell" (0xff), or hex mask "0x..."
}

func resolveCPUMask(cpu string) (uint64, error) {
	switch strings.ToLower(strings.TrimSpace(cpu)) {
	case "", "baseline":
		return cpuBaseline, nil
	case "haswell":
		return 0xff, nil
	default:
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(cpu)), "0x"), 16, 64)
		if err != nil || v == 0 {
			return 0, fmt.Errorf("unknown AOT CPU profile %q", cpu)
		}
		return v, nil
	}
}

// Look reads every program usr/lib/hao/aot-list names in SYS and checks its cache under default options.
func Look(ctx context.Context, rep *work.Report, sys *os.Root) (Survey, error) {
	return LookWithOptions(ctx, rep, sys, LookOptions{})
}

// LookWithOptions reads every program in opts.List (default List) in SYS and checks each arm64 slice's cache in
// opts.Dir (default Dir) against opts.CPU (default baseline).
func LookWithOptions(ctx context.Context, rep *work.Report, sys *os.Root, opts LookOptions) (Survey, error) {
	var s Survey
	listPath := opts.List
	if listPath == "" {
		listPath = List
	}
	cacheDir := opts.Dir
	if cacheDir == "" {
		cacheDir = Dir
	}
	cpuMask, err := resolveCPUMask(opts.CPU)
	if err != nil {
		return s, err
	}
	list, err := sys.ReadFile(listPath)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	gen, err := libhaoUUID(sys)
	if err != nil {
		return s, err
	}
	var paths []string
	sc := bufio.NewScanner(bytes.NewReader(list))
	for sc.Scan() {
		if p := strings.TrimRight(sc.Text(), "\r"); p != "" && p[0] != '#' {
			paths = append(paths, strings.TrimPrefix(p, "/"))
		}
	}
	s.Listed = len(paths)
	if rep != nil {
		rep.PhaseOf("checking", "programs", int64(len(paths)))
	}
	// every program is read and checked on its own core; the survey takes them in the list's order, so a file listed under
	// two paths is counted once, under the first
	found := make([]finding, len(paths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i, rel := range paths {
		g.Go(func() error {
			if err := context.Cause(gctx); err != nil {
				return err
			}
			f, err := look(sys, rel, gen, cacheDir, cpuMask)
			if err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			found[i] = f
			if rep != nil {
				rep.Add(1)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return s, err
	}
	seen := map[string]bool{}
	for i, f := range found {
		switch {
		case f.kind == absent:
			s.Absent++
		case f.kind == native:
			s.Native++
		case seen[f.uuid]:
			s.Again++
		case f.kind == unsigned:
			seen[f.uuid] = true
			s.Unsigned++
		case f.kind == valid:
			seen[f.uuid] = true
			s.Valid++
		default:
			seen[f.uuid] = true
			p := Program{paths[i], f.uuid, f.why}
			if f.kind == missing {
				s.Missing = append(s.Missing, p)
			} else {
				s.Stale = append(s.Stale, p)
			}
		}
	}
	return s, nil
}

type kind uint8

const (
	valid kind = iota
	absent
	native
	unsigned
	missing
	stale
)

// finding is what look found for one listed path.
type finding struct {
	kind kind
	uuid string
	why  string
}

func look(sys *os.Root, rel, gen, cacheDir string, cpuMask uint64) (finding, error) {
	if st, err := sys.Lstat(rel); err != nil || !st.Mode().IsRegular() {
		return finding{kind: absent}, nil // the runtime counts it "listed but not present"
	}
	data, err := sys.ReadFile(rel)
	if err != nil {
		return finding{}, err
	}
	arm := guestSlice(codesig.Slices(data))
	if arm == nil {
		return finding{kind: native}, nil
	}
	u, err := codesig.UUID(arm)
	if err != nil || u == nil {
		return finding{}, fmt.Errorf("its arm64 slice has no LC_UUID")
	}
	uuid := hex.EncodeToString(u)
	off, size, signed, err := codesig.SignatureRange(arm)
	if err != nil {
		return finding{}, err
	}
	if !signed || size == 0 || uint64(off)+uint64(size) > uint64(len(arm)) {
		return finding{kind: unsigned, uuid: uuid}, nil
	}
	sig, err := codesig.Parse(arm[off : off+size])
	if err != nil {
		return finding{}, fmt.Errorf("its signature: %w", err)
	}
	h, err := header(sys, cacheDir, uuid)
	if errors.Is(err, fs.ErrNotExist) {
		return finding{missing, uuid, "no cache"}, nil
	}
	if err != nil {
		return finding{}, err
	}
	if why := h.differsWithMask(uuid, gen, sig.HashType, sig.CDHash, cpuMask); why != "" {
		return finding{stale, uuid, why}, nil
	}
	return finding{kind: valid, uuid: uuid}, nil
}

// guestSlice is the slice hao runs and binds a cache to, as hao-runtime's hao_macho_choose_slice picks it: plain
// arm64e (no capability bits but the ABI's 0x80000000) before an arm64e with others (arm64e.x1), before arm64; the
// first of its rank. Nil without an arm64 slice.
func guestSlice(slices []codesig.Slice) []byte {
	const mask, arm64e = 0xff000000, 2
	best, rank := []byte(nil), 0
	for _, sl := range slices {
		if sl.CPU != codesig.CPUARM64 {
			continue
		}
		r := 1
		if sl.Sub&^mask == arm64e {
			r = 2
			if caps := sl.Sub & mask; caps == 0 || caps == 0x80000000 {
				r = 3
			}
		}
		if r > rank {
			best, rank = sl.Data, r
		}
	}
	return best
}

// Header is the part of a cache's header that says what it belongs to.
type Header []byte

func header(sys *os.Root, cacheDir, uuid string) (Header, error) {
	f, err := sys.Open(path.Join(cacheDir, uuid+".aot"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s.aot is not a file", uuid)
	}
	h := make([]byte, headerSize)
	if _, err := io.ReadFull(f, h); err != nil {
		return Header(h[:0]), nil // too short: stale
	}
	return h, nil
}

// differs says why the cache with header H is not the one for the guest UUID signed with the cdhash CDHASH of hash type
// HASHTYPE, under the libhao GEN and default baseline CPU mask; "" when it is.
func (h Header) differs(uuid, gen string, hashType uint8, cdhash []byte) string {
	return h.differsWithMask(uuid, gen, hashType, cdhash, cpuBaseline)
}

func (h Header) differsWithMask(uuid, gen string, hashType uint8, cdhash []byte, cpuMask uint64) string {
	le := binary.LittleEndian
	switch {
	case len(h) < headerSize || string(h[:8]) != "HAOAOT2\x00" || le.Uint32(h[8:]) != 10 || le.Uint32(h[12:]) != headerSize:
		return "not a cache of this format"
	case hex.EncodeToString(h[16:32]) != uuid:
		return "made for another program"
	case hex.EncodeToString(h[32:48]) != gen:
		return "made by another libhao"
	case le.Uint32(h[96:]) != idCDHash:
		return "not bound to a cdhash"
	case le.Uint64(h[136:])&^cpuMask != 0:
		return "made for a newer CPU"
	case le.Uint32(h[100:]) != uint32(hashType) || !bytes.Equal(h[104:124], cdhash):
		return fmt.Sprintf("bound to cdhash %x, the program is signed %x", h[104:124], cdhash)
	}
	return ""
}

// libhaoUUID is the LC_UUID of the System's libhao: the generator every cache must name.
func libhaoUUID(sys *os.Root) (string, error) {
	mo, err := sys.ReadFile(path.Join(Lib, "libhao.dylib"))
	if err != nil {
		return "", err
	}
	for _, sl := range codesig.Slices(mo) {
		if sl.CPU == codesig.CPUX8664 {
			if u, err := codesig.UUID(sl.Data); err == nil && u != nil {
				return hex.EncodeToString(u), nil
			}
		}
	}
	return "", errors.New(Lib + "/libhao.dylib has no x86_64 LC_UUID")
}
