package controlcenter

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/core/pyjson"
)

// The Go form of cc_guards.py's make: the program the image installs, from Apple's original and the file hao-runtime
// embedded its x86_64 stub into. The arm64e slice gets the guards and is signed ad hoc as Apple's identifier with
// Apple's own entitlements and the hardened runtime; the installed stub is bound to that slice. The original's sha256,
// the identifier and the entitlements are never given by a caller: they are the pinned file's own.

const (
	// Path is the program, Contents its bundle's folder and Record the step's record, each relative to the System.
	Path     = "System/Library/CoreServices/ControlCenter.app/Contents/MacOS/ControlCenter"
	Contents = "System/Library/CoreServices/ControlCenter.app/Contents"
	Record   = "System/Library/CoreServices/golden-gate-control-center-guards.json"

	cpuARM64       = 0x0100000c
	cpuX8664       = 0x01000007
	alignLog2      = 14
	csAdhoc        = 0x2
	csRuntime      = 0x10000
	infoSlot       = 1
	resourcesSlot  = 3
	codesignTool   = "/usr/bin/codesign"
	builderReserve = 18000 // what the image builder's codesign keeps after the signature blobs (work/patch/make/sign.go)
)

var (
	sliceMagic = []byte("haoslice")
	// hao-runtime tools/hao-embed: the namespace of a stub's LC_UUID
	stubNamespace = []byte{0x6c, 0x1f, 0x2a, 0x4e, 0x9b, 0x0d, 0x5e, 0x2f, 0x8a, 0x51, 0x3d, 0x7c, 0x0e, 0x94, 0xb6, 0xa1}
	be            = binary.BigEndian
)

// digest is the CodeDirectory hash of DATA for a hash type; nil for an unknown type.
func digest(hashType byte, data []byte) []byte {
	h, err := codesig.Digest(hashType, data)
	if err != nil {
		return nil
	}
	return h
}

type part struct {
	cpu  int32
	sub  uint32
	data []byte
}

// fatSlices lists the slices of a fat32 file, in order.
func fatSlices(data []byte) ([]part, error) {
	if len(data) < 8 || be.Uint32(data) != 0xcafebabe {
		return nil, refuse("not a fat32 file")
	}
	n := int(be.Uint32(data[4:]))
	if n < 1 || n > 8 || 8+20*n > len(data) {
		return nil, refuse("bad fat header")
	}
	var out []part
	for k := range n {
		e := data[8+20*k:]
		off, size := uint64(be.Uint32(e[8:])), uint64(be.Uint32(e[12:]))
		if off+size > uint64(len(data)) {
			return nil, refuse("a slice runs past the file")
		}
		out = append(out, part{int32(be.Uint32(e)), be.Uint32(e[4:]), data[off : off+size]})
	}
	return out, nil
}

// fatBuild writes the slices as a fat32 file: 16 KiB aligned, in order, no padding after the last (the layout
// hao-runtime's hao_fat.combine writes).
func fatBuild(parts []part) ([]byte, error) {
	slices := make([]codesig.Slice, len(parts))
	for i, p := range parts {
		slices[i] = codesig.Slice{CPU: uint32(p.cpu), Sub: p.sub, Data: p.data}
	}
	out, err := codesig.Build(slices)
	if err != nil {
		return nil, refuse("a slice does not fit a fat32 file")
	}
	return out, nil
}

// loadCommands lists the load commands of a thin 64-bit Mach-O of any CPU.
func loadCommands(mo []byte) ([]command, error) {
	if len(mo) < 32 || !bytes.Equal(mo[:4], []byte{0xcf, 0xfa, 0xed, 0xfe}) {
		return nil, refuse("not a thin 64-bit Mach-O")
	}
	cmds, err := codesig.Commands(mo, "slice", 0)
	if err != nil {
		return nil, refuse("bad load command")
	}
	out := make([]command, len(cmds))
	for i, c := range cmds {
		out[i] = command{c.Cmd, c.Off, c.Size}
	}
	return out, nil
}

func machoUUID(mo []byte) ([]byte, error) {
	cmds, err := loadCommands(mo)
	if err != nil {
		return nil, err
	}
	var found [][]byte
	for _, c := range cmds {
		if c.cmd == lcUUID && c.size >= 24 {
			found = append(found, mo[c.at+8:c.at+24])
		}
	}
	if len(found) != 1 {
		return nil, refuse("not one LC_UUID")
	}
	return found[0], nil
}

// section gives the file offset and size of SEG,SECT.
func section(mo []byte, seg, sect string) (offset, size uint64, err error) {
	cmds, err := loadCommands(mo)
	if err != nil {
		return 0, 0, err
	}
	for _, c := range cmds {
		if c.cmd != lcSegment64 {
			continue
		}
		if c.size < 72 || 72+80*uint64(le.Uint32(mo[c.at+64:])) > uint64(c.size) {
			return 0, 0, refuse("bad load command")
		}
		for k := range int(le.Uint32(mo[c.at+64:])) {
			s := mo[c.at+72+80*k:]
			if trimmed(s[16:32]) == seg && trimmed(s[:16]) == sect {
				return uint64(le.Uint32(s[48:])), le.Uint64(s[40:]), nil
			}
		}
	}
	return 0, 0, refuse("no %s,%s section", seg, sect)
}

// cut is mo[from:from+n], shorter at the end of MO, as Python slices.
func cut(mo []byte, from, n uint64) []byte {
	if from >= uint64(len(mo)) {
		return nil
	}
	return mo[from:min(from+min(n, uint64(len(mo))), uint64(len(mo)))]
}

// sectionsDigest is hao-runtime tools/hao-embed's sections_digest: SHA-256 over every section (names, address, size,
// type and, unless zero-fill, bytes).
func sectionsDigest(mo []byte) (string, error) {
	cmds, err := loadCommands(mo)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, c := range cmds {
		if c.cmd != lcSegment64 || c.size < 72 {
			continue
		}
		for k := range min(int(le.Uint32(mo[c.at+64:])), (c.size-72)/80) {
			s := mo[c.at+72+80*k:]
			kind := s[64]
			h.Write(s[:48])
			h.Write([]byte{kind})
			if kind != 1 && kind != 12 && kind != 18 {
				h.Write(cut(mo, uint64(le.Uint32(s[48:])), le.Uint64(s[40:])))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stubUUID is hao-runtime tools/hao-embed's stub_uuid: the LC_UUID of the stub STUB of a program whose arm slice is
// ARM (a version 5 UUID of both in the stubs' namespace).
func stubUUID(arm, stub []byte) ([]byte, error) {
	id, err := machoUUID(arm)
	if err != nil {
		return nil, err
	}
	sections, err := sectionsDigest(stub)
	if err != nil {
		return nil, err
	}
	h := sha1.New()
	h.Write(stubNamespace)
	h.Write([]byte("arm64-uuid:" + hex.EncodeToString(id) + ";x86_64-sections:" + sections))
	u := h.Sum(nil)[:16]
	u[6] = u[6]&0x0f | 0x50
	u[8] = u[8]&0x3f | 0x80
	return u, nil
}

func setUUID(mo, u []byte) ([]byte, error) {
	out := bytes.Clone(mo)
	cmds, err := loadCommands(out)
	if err != nil {
		return nil, err
	}
	for _, c := range cmds {
		if c.cmd == lcUUID {
			if c.size < 24 {
				return nil, refuse("bad load command")
			}
			copy(out[c.at+8:c.at+24], u)
		}
	}
	return out, nil
}

// A CodeDirectory's place in a slice, for binding.
type directory struct {
	at                 int // offset in the slice
	hashType, hashSize byte
	special, hashOff   uint32
}

// sig is a slice's signature, from the one CodeDirectory the kernel prefers.
type sig struct {
	cdhash       []byte
	hashType     byte
	flags        uint32
	identifier   string
	limit, codes uint32
	page         byte
	special      map[uint32][]byte
	code         [][]byte
	directories  []directory
	entitlements []byte // the XML blob's payload; nil: none
}

var rank = map[byte]int{1: 1, 3: 2, 2: 3, 4: 4}

func signature(mo []byte) (*sig, error) {
	cmds, err := loadCommands(mo)
	if err != nil {
		return nil, err
	}
	var at []int
	for _, c := range cmds {
		if c.cmd == lcCodeSignature {
			if c.size < 16 {
				return nil, refuse("bad load command")
			}
			at = append(at, c.at)
		}
	}
	if len(at) != 1 {
		return nil, refuse("not one LC_CODE_SIGNATURE")
	}
	dataoff, datasize := uint64(le.Uint32(mo[at[0]+8:])), uint64(le.Uint32(mo[at[0]+12:]))
	if dataoff+datasize > uint64(len(mo)) || datasize < 12 {
		return nil, refuse("no SuperBlob")
	}
	blob := mo[dataoff : dataoff+datasize]
	if be.Uint32(blob) != 0xfade0cc0 {
		return nil, refuse("no SuperBlob")
	}
	count := uint64(be.Uint32(blob[8:]))
	if 12+8*count > datasize {
		return nil, refuse("no SuperBlob")
	}
	var best *sig
	var dirs []directory
	var ents []byte
	for k := range count {
		off := uint64(be.Uint32(blob[12+8*k+4:]))
		if off+8 > datasize {
			return nil, refuse("a signature blob runs past the signature")
		}
		magic, size := be.Uint32(blob[off:]), uint64(be.Uint32(blob[off+4:]))
		if size < 8 || off+size > datasize {
			return nil, refuse("a signature blob runs past the signature")
		}
		switch magic {
		case 0xfade0c02:
			cd := blob[off : off+size]
			if len(cd) < 40 {
				return nil, refuse("a CodeDirectory is cut short")
			}
			flags, hashOff, identOff, nSpecial, nCode, limit := be.Uint32(cd[12:]), be.Uint32(cd[16:]), be.Uint32(cd[20:]), be.Uint32(cd[24:]), be.Uint32(cd[28:]), be.Uint32(cd[32:])
			hashSize, hashType, page := cd[36], cd[37], cd[39]
			dirs = append(dirs, directory{int(dataoff + off), hashType, hashSize, nSpecial, hashOff})
			if rank[hashType] == 0 || best != nil && rank[hashType] <= rank[best.hashType] {
				continue
			}
			n := uint64(hashSize)
			if uint64(hashOff) < n*uint64(nSpecial) || uint64(hashOff)+n*uint64(nCode) > size || uint64(identOff) >= size {
				return nil, refuse("a CodeDirectory's hashes or identifier run past it")
			}
			end := bytes.IndexByte(cd[identOff:], 0)
			if end < 0 {
				return nil, refuse("a CodeDirectory's hashes or identifier run past it")
			}
			best = &sig{cdhash: digest(hashType, cd)[:20], hashType: hashType, flags: flags, identifier: string(cd[identOff:][:end]),
				limit: limit, page: page, codes: nCode, special: map[uint32][]byte{}}
			for i := uint64(1); i <= uint64(nSpecial); i++ {
				best.special[uint32(i)] = cd[uint64(hashOff)-n*i:][:n]
			}
			for i := range uint64(nCode) {
				best.code = append(best.code, cd[uint64(hashOff)+n*i:][:n])
			}
		case 0xfade7171:
			ents = blob[off+8 : off+size]
		}
	}
	if best == nil {
		return nil, refuse("no CodeDirectory")
	}
	best.directories, best.entitlements = dirs, ents
	return best, nil
}

// codeValid says whether every code page hash of the CodeDirectory matches the slice's bytes.
func codeValid(mo []byte, s *sig) bool {
	if s.page > 30 {
		return false
	}
	page, limit := uint64(1)<<s.page, uint64(s.limit)
	for i, want := range s.code {
		from, to := min(uint64(i)*page, uint64(len(mo))), min(min(uint64(i+1)*page, limit), uint64(len(mo)))
		if from > to {
			from = to
		}
		got := digest(s.hashType, mo[from:to])
		if len(want) > len(got) || !bytes.Equal(got[:len(want)], want) {
			return false
		}
	}
	return uint64(s.codes) == (limit+page-1)/page
}

// bind sets special slot -N of every CodeDirectory to the hash of bound[N] (hao-runtime hao_codesig
// bind_special_slots). Only the slot hashes change: an ad hoc signature has no CMS over the CodeDirectory.
func bind(mo []byte, bound [][]byte) ([]byte, error) {
	out, err := codesig.BindSpecialSlots(mo, map[uint32][]byte{infoSlot: bound[infoSlot], resourcesSlot: bound[resourcesSlot]})
	if err != nil {
		return nil, refuse("the special slots cannot be bound: %s", err)
	}
	return out, nil
}

// builderLayout refills what codesign reserved after a thin slice's signature blobs with the bytes BEFORE had there
// (zeros past its end), matching the image builder VM's codesign layout so every host produces the same cdhash and
// signature slack.
func builderLayout(signed, before []byte) ([]byte, error) {
	cmds, err := loadCommands(signed)
	if err != nil {
		return nil, err
	}
	var at []int
	for _, c := range cmds {
		if c.cmd == lcCodeSignature {
			if c.size < 16 {
				return nil, refuse("bad load command")
			}
			at = append(at, c.at)
		}
	}
	if len(at) != 1 {
		return nil, refuse("not one LC_CODE_SIGNATURE")
	}
	dataoff, datasize := uint64(le.Uint32(signed[at[0]+8:])), uint64(le.Uint32(signed[at[0]+12:]))
	if dataoff+datasize > uint64(len(signed)) || datasize < 12 {
		return nil, refuse("no SuperBlob")
	}
	blob := signed[dataoff : dataoff+datasize]
	if be.Uint32(blob) != 0xfade0cc0 {
		return nil, refuse("no SuperBlob")
	}
	count := uint64(be.Uint32(blob[8:]))
	if 12+8*count > datasize {
		return nil, refuse("no SuperBlob")
	}
	end := 12 + 8*count
	for k := range count {
		off := uint64(be.Uint32(blob[12+8*k+4:]))
		if off+8 > datasize {
			return nil, refuse("a signature blob runs past the signature")
		}
		size := uint64(be.Uint32(blob[off+4:]))
		if size < 8 || off+size > datasize {
			return nil, refuse("a signature blob runs past the signature")
		}
		end = max(end, off+size)
	}
	out := bytes.Clone(signed)
	for i := dataoff + end; i < dataoff+datasize; i++ {
		out[i] = 0
		if i < uint64(len(before)) {
			out[i] = before[i]
		}
	}
	return out, nil
}

// codesign signs MO ad hoc as IDENTIFIER with the XML ENTITLEMENTS (as they are) and, if RUNTIME, the hardened runtime,
// reserving builderReserve bytes with builderLayout so macOS 27 and Tahoe VMs produce the same bytes and cdhashes.
// The result must verify on its own, before any special slot is bound.
func codesign(ctx context.Context, mo []byte, identifier string, entitlements []byte, runtime bool, work, name string) ([]byte, error) {
	path, ents := filepath.Join(work, name), filepath.Join(work, name+".entitlements")
	if err := os.WriteFile(path, mo, 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(ents, entitlements, 0600); err != nil {
		return nil, err
	}
	args := []string{"-f", "-s", "-", "-i", identifier, "--entitlements", ents, "--signature-size", fmt.Sprint(builderReserve)}
	if runtime {
		args = append(args, "-o", "runtime")
	}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, codesignTool, args...)
		var said bytes.Buffer
		cmd.Stderr = &said
		err := cmd.Run()
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		return strings.TrimSpace(said.String()), err
	}
	if said, err := run(append(args, path)...); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, refuse("codesign %s: %s", name, said)
	}
	signed, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	laid, err := builderLayout(signed, mo)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(laid, signed) {
		if err := os.WriteFile(path, laid, 0600); err != nil {
			return nil, err
		}
	}
	if said, err := run("--verify", "--strict", path); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, refuse("codesign --verify %s: %s", name, said)
	}
	return laid, nil
}

func sliceRecord(s *sig) []byte {
	return append(append(bytes.Clone(sliceMagic), 1, s.hashType, 0, 0), s.cdhash...)
}

// Facts is what was made: the step's record.
type Facts struct {
	OriginalSHA256, UUID      string // from the GuardSpec
	InstalledSHA256, SHA256   string // the file hao-runtime embedded, and the new file
	AppleCDHash, CDHash       string // the arm64e slice: Apple's, and with the guards
	InstalledStub, StubCDHash string // the x86_64 stub: as installed, and bound to the new slice
	StubUUID                  string
	Guards                    Guards
}

// JSON is the record as the Python writes it.
func (f *Facts) JSON() []byte {
	origSHA := f.OriginalSHA256
	if origSHA == "" {
		origSHA = originalSHA256
	}
	uuid := f.UUID
	if uuid == "" {
		uuid = guardUUID
	}
	guards := pyjson.New()
	for _, g := range f.Guards {
		guards.Set(g.Name, fmt.Sprintf("%#x", g.At))
	}
	return append(pyjson.Dumps(pyjson.New().Set("path", Path).Set("original_sha256", origSHA).Set("installed_sha256", f.InstalledSHA256).
		Set("sha256", f.SHA256).Set("uuid", uuid).
		Set("arm64e", pyjson.New().Set("apple_cdhash", f.AppleCDHash).Set("cdhash", f.CDHash)).
		Set("stub", pyjson.New().Set("installed_cdhash", f.InstalledStub).Set("cdhash", f.StubCDHash).Set("uuid", f.StubUUID)).
		Set("guards", guards), 1, false), '\n')
}

// Lines is what the Python prints about the record.
func (f *Facts) Lines() []string {
	out := []string{fmt.Sprintf("cc-guards: %s %s (arm64e %s, stub %s)", Path, f.SHA256, f.CDHash, f.StubCDHash)}
	for _, g := range f.Guards {
		out = append(out, fmt.Sprintf("cc-guards: guard %-13s %#x", g.Name, g.At))
	}
	return out
}

func isARM64e(p part) bool { return p.cpu == cpuARM64 && p.sub&0xff == 2 && p.sub&0x00ffff00 == 0 }

func samePart(a, b part) bool { return a.cpu == b.cpu && a.sub == b.sub && bytes.Equal(a.data, b.data) }

// Make gives the new ControlCenter using the embedded default GuardSpec.
func Make(ctx context.Context, embedded, original, infoPlist, resources []byte, scratch string) ([]byte, *Facts, error) {
	return MakeWithSpec(ctx, embedded, original, infoPlist, resources, scratch, defaultSpec)
}

// MakeWithSpec gives the new ControlCenter from the installed EMBEDDED file, Apple's ORIGINAL and the bundle's Info.plist
// and CodeResources bytes using GuardSpec sp. Anything not matching sp is Refused.
func MakeWithSpec(ctx context.Context, embedded, original, infoPlist, resources []byte, scratch string, sp GuardSpec) ([]byte, *Facts, error) {
	if got := work.SHA256(original); got != sp.OriginalSHA256 {
		return nil, nil, refuse("the original ControlCenter sha256 %s does not match guard spec %s", got, sp.OriginalSHA256)
	}
	orig, err := fatSlices(original)
	if err != nil {
		return nil, nil, err
	}
	inst, err := fatSlices(embedded)
	if err != nil {
		return nil, nil, err
	}
	if laid, err := fatBuild(inst); err != nil || !bytes.Equal(laid, embedded) {
		return nil, nil, refuse("the installed file is not laid out as hao-runtime lays out an embedded program")
	}
	var stubs, arms []part
	for _, p := range inst {
		if p.cpu == cpuX8664 {
			stubs = append(stubs, p)
		} else {
			arms = append(arms, p)
		}
	}
	same := len(arms) == len(orig)
	for i := 0; same && i < len(arms); i++ {
		same = samePart(arms[i], orig[i])
	}
	if len(stubs) != 1 || !same || !samePart(inst[len(inst)-1], stubs[0]) {
		return nil, nil, refuse("the installed file is not Apple's slices followed by one x86_64 stub")
	}
	k, first := -1, -1
	for i, p := range orig {
		if isARM64e(p) && k < 0 {
			k = i
		}
		if p.cpu == cpuARM64 && first < 0 {
			first = i
		}
	}
	if k < 0 || k != first {
		return nil, nil, refuse("the arm64e slice is not the first arm slice (the one hao runs)")
	}
	apple, stub := orig[k].data, stubs[0].data
	asig, err := signature(apple)
	if err != nil {
		return nil, nil, err
	}
	if asig.hashType != 2 || asig.entitlements == nil {
		return nil, nil, refuse("the original slice has no SHA-256 CodeDirectory or no entitlements")
	}
	bound := [][]byte{infoSlot: infoPlist, resourcesSlot: resources}
	binds := func(s *sig, slot uint32) bool {
		h := sha256.Sum256(bound[slot])
		return bytes.Equal(s.special[slot], h[:])
	}
	for _, slot := range []uint32{infoSlot, resourcesSlot} {
		if !binds(asig, slot) {
			return nil, nil, refuse("the bundle file of special slot -%d is not the one Apple's signature binds", slot)
		}
	}
	ssig, err := signature(stub)
	if err != nil {
		return nil, nil, err
	}
	recOff, recSize, err := section(stub, "__TEXT", "__hao_slice")
	if err != nil {
		return nil, nil, err
	}
	if recSize != 32 || recOff+32 > uint64(len(stub)) || !bytes.Equal(stub[recOff:recOff+32], sliceRecord(asig)) {
		return nil, nil, refuse("the installed stub does not name Apple's arm64e slice")
	}
	have, err := machoUUID(stub)
	if err != nil {
		return nil, nil, err
	}
	want, err := stubUUID(apple, stub)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(have, want) {
		return nil, nil, refuse("the installed stub's LC_UUID does not follow hao-embed's rule (not a stub this can rebind)")
	}
	if ssig.flags&^(csAdhoc|csRuntime) != 0 || ssig.flags&csAdhoc == 0 || ssig.entitlements == nil || ssig.identifier != asig.identifier {
		return nil, nil, refuse("the installed stub is not signed ad hoc as hao-embed signs it")
	}
	for _, slot := range []uint32{infoSlot, resourcesSlot} {
		if !binds(ssig, slot) {
			return nil, nil, refuse("the installed stub does not bind the bundle file of special slot -%d", slot)
		}
	}

	patched, guards, err := PatchWithSpec(apple, sp)
	if err != nil {
		return nil, nil, err
	}
	signed, err := codesign(ctx, patched, asig.identifier, asig.entitlements, true, scratch, "arm64e")
	if err != nil {
		return nil, nil, err
	}
	if signed, err = bind(signed, bound); err != nil {
		return nil, nil, err
	}
	nsig, err := signature(signed)
	if err != nil {
		return nil, nil, err
	}
	if !codeValid(signed, nsig) || nsig.flags != csAdhoc|csRuntime || nsig.identifier != asig.identifier ||
		nsig.entitlements == nil || !bytes.Equal(nsig.entitlements, asig.entitlements) || nsig.hashType != 2 {
		return nil, nil, refuse("the signed arm64e slice does not read back as made")
	}

	restub := bytes.Clone(stub)
	copy(restub[recOff:], sliceRecord(nsig))
	id, err := stubUUID(signed, restub)
	if err != nil {
		return nil, nil, err
	}
	if restub, err = setUUID(restub, id); err != nil {
		return nil, nil, err
	}
	if restub, err = codesign(ctx, restub, ssig.identifier, ssig.entitlements, ssig.flags&csRuntime != 0, scratch, "x86_64"); err != nil {
		return nil, nil, err
	}
	if restub, err = bind(restub, bound); err != nil {
		return nil, nil, err
	}
	rsig, err := signature(restub)
	if err != nil {
		return nil, nil, err
	}
	if !codeValid(restub, rsig) || rsig.flags != ssig.flags || rsig.entitlements == nil || !bytes.Equal(rsig.entitlements, ssig.entitlements) ||
		recOff+32 > uint64(len(restub)) || !bytes.Equal(restub[recOff:recOff+32], sliceRecord(nsig)) {
		return nil, nil, refuse("the re-signed stub does not read back as made")
	}

	parts := make([]part, len(inst))
	for n, p := range inst {
		parts[n] = p
		if n == k {
			parts[n].data = signed
		} else if p.cpu == cpuX8664 {
			parts[n].data = restub
		}
	}
	out, err := fatBuild(parts)
	if err != nil {
		return nil, nil, err
	}
	newID, err := machoUUID(restub)
	if err != nil {
		return nil, nil, err
	}
	u := strings.ToUpper(hex.EncodeToString(newID))
	return out, &Facts{OriginalSHA256: sp.OriginalSHA256, UUID: sp.UUID, InstalledSHA256: work.SHA256(embedded), SHA256: work.SHA256(out), AppleCDHash: hex.EncodeToString(asig.cdhash), CDHash: hex.EncodeToString(nsig.cdhash),
		InstalledStub: hex.EncodeToString(ssig.cdhash), StubCDHash: hex.EncodeToString(rsig.cdhash),
		StubUUID: u[:8] + "-" + u[8:12] + "-" + u[12:16] + "-" + u[16:20] + "-" + u[20:], Guards: guards}, nil
}

// codePart is a slice's bytes up to its code signature, with the fields signing rewrites zeroed (the signature's size,
// __LINKEDIT's sizes): equal for the unsigned edit output and for it signed by any codesign.
func codePart(mo []byte) ([]byte, error) {
	mo = bytes.Clone(mo)
	cmds, err := loadCommands(mo)
	if err != nil {
		return nil, err
	}
	dataoff := -1
	for _, c := range cmds {
		if c.cmd == lcCodeSignature && c.size >= 16 {
			dataoff = int(le.Uint32(mo[c.at+8:]))
			le.PutUint32(mo[c.at+12:], 0)
		} else if c.cmd == lcSegment64 && c.size >= 72 && trimmed(mo[c.at+8:c.at+24]) == "__LINKEDIT" {
			le.PutUint64(mo[c.at+32:], 0)
			le.PutUint64(mo[c.at+40:], 0)
			le.PutUint64(mo[c.at+48:], 0)
		}
	}
	if dataoff < 0 {
		return nil, refuse("no code signature")
	}
	return mo[:min(dataoff, len(mo))], nil
}

// already says whether INSTALLED is this step's output for ORIGINAL under the default GuardSpec.
func already(installed, original []byte) bool {
	return alreadyWithSpec(installed, original, defaultSpec)
}

func alreadyWithSpec(installed, original []byte, sp GuardSpec) bool {
	orig, err := fatSlices(original)
	if err != nil {
		return false
	}
	inst, err := fatSlices(installed)
	if err != nil {
		return false
	}
	var stubs, arms []part
	for _, p := range inst {
		if p.cpu == cpuX8664 {
			stubs = append(stubs, p)
		} else {
			arms = append(arms, p)
		}
	}
	if len(stubs) != 1 || len(arms) != len(orig) || work.SHA256(original) != sp.OriginalSHA256 {
		return false
	}
	var guarded []byte
	for i, p := range arms {
		if p.cpu != orig[i].cpu || p.sub != orig[i].sub {
			return false
		}
		if !bytes.Equal(p.data, orig[i].data) {
			if !isARM64e(p) {
				return false
			}
			made, _, err := PatchWithSpec(orig[i].data, sp)
			if err != nil {
				return false
			}
			a, errA := codePart(p.data)
			b, errB := codePart(made)
			if errA != nil || errB != nil || !bytes.Equal(a, b) {
				return false
			}
		}
		if guarded == nil && isARM64e(p) {
			guarded = p.data
		}
	}
	if guarded == nil {
		return false
	}
	off, size, err := section(stubs[0].data, "__TEXT", "__hao_slice")
	if err != nil || size != 32 || off+32 > uint64(len(stubs[0].data)) {
		return false
	}
	s, err := signature(guarded)
	return err == nil && bytes.Equal(stubs[0].data[off:off+32], sliceRecord(s))
}
