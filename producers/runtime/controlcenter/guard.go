// Package controlcenter gives the image's Control Center its transition-step guards: the Go form of
// patches/golden-gate-control-center-guards/src (ccguard.py and cc_guards.py).
//
// Control Center's _BentoTransitionCoordinator queues each step of a module's expand or collapse on the main queue, and
// each step writes the next state without reading the current one. A dismissal handled between a step's scheduling and
// its run is overwritten. Each queued step is sent through a guard stub in __TEXT padding that checks the state is
// still the one the step was scheduled from, then tail-calls the unchanged step or returns.
//
// Target binary geometry, UUID, SHA-256, step handlers, and call sites are loaded from data/guards.json (or a
// recipe-supplied guards.json view) so adding a new OS build requires no Go code changes.
package controlcenter

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/lythka/hao/producers/edit/codesig"
)

const (
	stubSize  = 176 // 42 instructions, then NOPs to 16 bytes
	guardGrow = 16  // keeps every later offset (and the signature) 16-aligned
	nop       = 0xd503201f
)

// A step function, the register that holds self, the register that holds the module (-1: none) and the case tag the
// step is scheduled from.
type guardStep struct {
	Name   string `json:"name"`
	Step   uint64 `json:"step"`
	Self   uint32 `json:"self"`
	Module int    `json:"module"`
	Tag    uint32 `json:"tag"`
}

// A call site: its kind, its address, the word or words expected there and the step it reaches. adrp_add is the
// closure's ADRP x16 / ADD x16 pair.
type guardSite struct {
	Kind string    `json:"kind"`
	At   uint64    `json:"at"`
	Want [2]uint32 `json:"want"`
	Step string    `json:"step"`
}

// defaultSpec and its derived aliases are loaded from data/guards.json at init time.
var (
	defaultSpec    = DefaultSpec()
	guardUUID      = defaultSpec.UUID
	originalSHA256 = defaultSpec.OriginalSHA256
	guardBase      = defaultSpec.Base
	ehFrameEnd     = defaultSpec.EhFrameEnd
	guardCave      = defaultSpec.Cave
	guardText      = defaultSpec.TextEnd
	guardGetter    = defaultSpec.Getter
	guardFree      = defaultSpec.Release
	guardSteps     = defaultSpec.Steps
	guardSites     = defaultSpec.Sites
)

// The stub as assembled (ccguard.py's STUB_ASM, xcrun clang -arch arm64e), with SELF, MODULE, TAG, GETTER, RELEASE and
// STEP as placeholders.
var stubWords = strings.Fields("d503237f d10243ff a9087bfd 910203fd a90007e0 a9010fe2 a90253e4 6d0307e0 6d040fe2 6d0517e4 6d061fe6 " +
	"a90757f3 SELF MODULE GETTER d37cfc09 TAG 54000101 b40000b3 9240ec0a f940094a eb13015f 54000061 " +
	"d2800033 14000002 d2800013 RELEASE aa1303e9 a94007e0 a9410fe2 a94253e4 6d4307e0 6d440fe2 6d4517e4 " +
	"6d461fe6 a94757f3 a9487bfd 910243ff d50323ff b4000049 STEP d65f03c0")

const (
	lcSegment64      = 0x19
	lcSymtab         = 0x2
	lcDysymtab       = 0xb
	lcUUID           = 0x1b
	lcFunctionStarts = 0x26
	lcCodeSignature  = 0x1d
)

// Load commands that hold a dataoff and datasize into __LINKEDIT, and those that hold no file offset.
var (
	linkeditData = []uint32{0x1d, 0x1e, 0x26, 0x29, 0x2b, 0x2e, 0x80000033, 0x80000034}
	noOffsets    = []uint32{0xc, 0x80000018, 0x8000001f, 0x20, 0x80000023, 0xe, 0x1b, 0x2a, 0x32, 0x80000028, 0x8000001c, 0x24, 0x25, 0x2f, 0x30}
)

// Refused says the slice is not the one the guards were written for. Nothing was made.
type Refused string

func (e Refused) Error() string { return string(e) }

func refuse(format string, a ...any) error { return Refused(fmt.Sprintf(format, a...)) }

var le = binary.LittleEndian

func movReg(rd, rn uint32) uint32 { return 0xaa0003e0 | rn<<16 | rd }

func b26(op uint32, pc, target uint64) (uint32, error) {
	off := int64(target) - int64(pc)
	if off%4 != 0 || off < -(1<<27) || off >= 1<<27 {
		return 0, refuse("branch from %#x to %#x out of range", pc, target)
	}
	return op | uint32(off>>2)&0x3ffffff, nil
}

func adrp(rd uint32, pc, target uint64) uint32 {
	imm := int64(target>>12) - int64(pc>>12)
	return 0x90000000 | uint32(imm&3)<<29 | uint32(imm>>2)&0x7ffff<<5 | rd
}

func addImm(rd, rn, imm12 uint32) uint32 { return 0x91000000 | imm12<<10 | rn<<5 | rd }

// stub is the bytes of one guard stub at ADDRESS, stubSize long.
func stub(address uint64, s guardStep) ([]byte, error) {
	return stubWithSpec(address, s, defaultSpec)
}

func stubWithSpec(address uint64, s guardStep, sp GuardSpec) ([]byte, error) {
	out := make([]byte, 0, stubSize)
	for k, w := range stubWords {
		pc := address + 4*uint64(k)
		var word uint32
		var err error
		switch w {
		case "SELF":
			word = movReg(20, s.Self)
		case "MODULE":
			word = 0xd2800013
			if s.Module >= 0 {
				word = movReg(19, uint32(s.Module))
			}
		case "TAG":
			word = 0xf100013f | s.Tag<<10
		case "GETTER":
			word, err = b26(0x94000000, pc, sp.Getter)
		case "RELEASE":
			word, err = b26(0x94000000, pc, sp.Release)
		case "STEP":
			word, err = b26(0x14000000, pc, s.Step)
		default:
			var b []byte
			if b, err = hex.DecodeString(w); err == nil {
				word = binary.BigEndian.Uint32(b)
			}
		}
		if err != nil {
			return nil, err
		}
		out = le.AppendUint32(out, word)
	}
	for len(out) < stubSize {
		out = le.AppendUint32(out, nop)
	}
	return out, nil
}

type command struct {
	cmd      uint32
	at, size int
}

// commands lists the load commands of a thin arm64e executable.
func commands(data []byte) ([]command, error) {
	if len(data) < 4 || !bytes.Equal(data[:4], []byte{0xcf, 0xfa, 0xed, 0xfe}) {
		return nil, refuse("not a thin 64-bit Mach-O")
	}
	if len(data) < 32 {
		return nil, refuse("not an arm64e executable")
	}
	if le.Uint32(data[4:]) != 0x0100000c || le.Uint32(data[8:])&0xff != 2 || le.Uint32(data[12:]) != 2 {
		return nil, refuse("not an arm64e executable")
	}
	var out []command
	for c, err := range codesig.LoadCommands(data, "slice", 0) {
		if err != nil {
			at := 32
			if len(out) > 0 {
				at = out[len(out)-1].at + out[len(out)-1].size
			}
			return nil, refuse("bad load command at %#x", at)
		}
		out = append(out, command{c.Cmd, c.Off, c.Size})
	}
	return out, nil
}

type segment struct {
	addr, size, fileoff, filesize uint64
	initprot                      int32
	sections                      map[string][2]uint64 // name: address, size
}

func trimmed(b []byte) string { return string(bytes.TrimRight(b, "\x00")) }

func segments(data []byte, cmds []command) (map[string]segment, error) {
	out := map[string]segment{}
	for _, c := range cmds {
		if c.cmd != lcSegment64 {
			continue
		}
		if c.size < 72 {
			return nil, refuse("bad load command at %#x", c.at)
		}
		d := data[c.at:]
		s := segment{le.Uint64(d[24:]), le.Uint64(d[32:]), le.Uint64(d[40:]), le.Uint64(d[48:]), int32(le.Uint32(d[60:])), map[string][2]uint64{}}
		count := uint64(le.Uint32(d[64:]))
		if 72+80*count > uint64(c.size) {
			return nil, refuse("bad load command at %#x", c.at)
		}
		for k := range count {
			sect := d[72+80*k:]
			s.sections[trimmed(sect[:16])] = [2]uint64{le.Uint64(sect[32:]), le.Uint64(sect[40:])}
		}
		out[trimmed(d[8:24])] = s
	}
	return out, nil
}

// past says whether a+b is more than limit, for numbers that need not fit 64 bits together.
func past(a, b, limit uint64) bool {
	sum, carry := bits.Add64(a, b, 0)
	return carry != 0 || sum > limit
}

// check refuses unless the slice's UUID, __TEXT, the cave, the step functions and every word to replace match sp.
func check(data []byte, sp GuardSpec) ([]command, map[string]segment, error) {
	cmds, err := commands(data)
	if err != nil {
		return nil, nil, err
	}
	var uuids []string
	for _, c := range cmds {
		if c.cmd == lcUUID {
			uuids = append(uuids, strings.ToUpper(hex.EncodeToString(data[c.at+8:min(c.at+24, len(data))])))
		}
	}
	if len(uuids) != 1 || uuids[0] != sp.UUID {
		have := strings.Join(uuids, ",")
		if have == "" {
			have = "none"
		}
		return nil, nil, refuse("LC_UUID %s, not %s", have, sp.UUID)
	}
	segs, err := segments(data, cmds)
	if err != nil {
		return nil, nil, err
	}
	text, ok := segs["__TEXT"]
	if !ok || text.addr != sp.Base || text.fileoff != 0 || text.size != sp.TextEnd-sp.Base || text.initprot != 5 {
		return nil, nil, refuse("__TEXT is not the r-x segment at %#x..%#x", sp.Base, sp.TextEnd)
	}
	eh, ok := text.sections["__eh_frame"]
	reaches := !ok || past(eh[0], eh[1], sp.EhFrameEnd) || eh[0]+eh[1] != sp.EhFrameEnd
	for _, s := range text.sections {
		reaches = reaches || past(s[0], s[1], sp.Cave)
	}
	if reaches {
		return nil, nil, refuse("a __TEXT section reaches the cave (%#x)", sp.Cave)
	}
	code, ok := text.sections["__text"]
	if !ok {
		return nil, nil, refuse("__TEXT has no __text section")
	}
	for _, s := range sp.Steps {
		if s.Step < code[0] || s.Step-code[0] >= code[1] {
			return nil, nil, refuse("step %#x is not in __text", s.Step)
		}
	}
	if uint64(len(data)) < sp.TextEnd-sp.Base {
		return nil, nil, refuse("the file ends before __TEXT does")
	}
	for _, b := range data[sp.Cave-sp.Base : sp.TextEnd-sp.Base] {
		if b != 0 {
			return nil, nil, refuse("the cave at %#x is not empty", sp.Cave)
		}
	}
	if sp.Cave+uint64(stubSize*len(sp.Steps)) > sp.TextEnd {
		return nil, nil, refuse("the stubs do not fit the cave")
	}
	for _, s := range sp.Sites {
		at := data[s.At-sp.Base:]
		if s.Kind == "adrp_add" {
			if got := [2]uint32{le.Uint32(at), le.Uint32(at[4:])}; got != s.Want {
				return nil, nil, refuse("%#x: words %08x %08x, not the expected ones", s.At, got[0], got[1])
			}
		} else if got := le.Uint32(at); got != s.Want[0] {
			return nil, nil, refuse("%#x: words %08x, not the expected ones", s.At, got)
		}
	}
	return cmds, segs, nil
}

func appendULEB(out []byte, value uint64) []byte {
	for {
		b := byte(value & 0x7f)
		value >>= 7
		if value == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

// functionStarts reads the addresses an LC_FUNCTION_STARTS blob lists and where its terminating zero is.
func functionStarts(data []byte, offset, size uint64) (starts []uint64, term uint64, err error) {
	addr, at, end := uint64(guardBase), offset, offset+size
	for at < end {
		var delta uint64
		next := at
		for shift := 0; ; shift += 7 {
			if next >= uint64(len(data)) || shift > 56 {
				return nil, 0, refuse("LC_FUNCTION_STARTS is not a list of addresses")
			}
			b := data[next]
			next++
			delta |= uint64(b&0x7f) << shift
			if b < 0x80 {
				break
			}
		}
		if delta == 0 {
			return starts, at, nil
		}
		if addr += delta; addr < delta {
			return nil, 0, refuse("LC_FUNCTION_STARTS is not a list of addresses")
		}
		starts = append(starts, addr)
		at = next
	}
	return nil, 0, refuse("LC_FUNCTION_STARTS has no terminator")
}

// addStarts appends ADDRS to LC_FUNCTION_STARTS. The blob grows by guardGrow bytes and everything in __LINKEDIT after
// it moves by as much, with every offset that points there. Any layout it does not know is refused.
func addStarts(data []byte, cmds []command, segs map[string]segment, addrs []uint64) ([]byte, error) {
	var fs []command
	for _, c := range cmds {
		if c.cmd == lcFunctionStarts {
			fs = append(fs, c)
		}
	}
	if len(fs) != 1 || fs[0].size < 16 {
		return nil, refuse("not one LC_FUNCTION_STARTS")
	}
	off, size := uint64(le.Uint32(data[fs[0].at+8:])), uint64(le.Uint32(data[fs[0].at+12:]))
	starts, term, err := functionStarts(data, off, size)
	if err != nil {
		return nil, err
	}
	end := off + size
	if end > uint64(len(data)) {
		return nil, refuse("LC_FUNCTION_STARTS runs past the file")
	}
	for _, b := range data[term:end] {
		if b != 0 {
			return nil, refuse("LC_FUNCTION_STARTS padding is not zero")
		}
	}
	if len(starts) == 0 || starts[len(starts)-1] >= addrs[0] || !slices.IsSorted(addrs) {
		return nil, refuse("the stubs do not come after every listed function")
	}
	blob := bytes.Clone(data[off:term])
	last := starts[len(starts)-1]
	for _, a := range addrs {
		blob = appendULEB(blob, a-last)
		last = a
	}
	blob = append(blob, 0)
	if uint64(len(blob)) > size+guardGrow {
		return nil, refuse("the new function starts do not fit %d more bytes", guardGrow)
	}
	blob = append(blob, make([]byte, size+guardGrow-uint64(len(blob)))...)
	link, ok := segs["__LINKEDIT"]
	if !ok || link.fileoff > off || past(link.fileoff, link.filesize, uint64(len(data))) || link.fileoff+link.filesize != uint64(len(data)) {
		return nil, refuse("__LINKEDIT is not the last segment, holding LC_FUNCTION_STARTS")
	}
	// An offset is 32 bits in the file: one that would not fit after the move is refused.
	put := func(at int, value uint64) error {
		if value >= end {
			value += guardGrow
		}
		if value > 0xffffffff {
			return refuse("an offset into __LINKEDIT does not fit after the move")
		}
		le.PutUint32(data[at:], uint32(value))
		return nil
	}
	for _, c := range cmds {
		switch {
		case slices.Contains(linkeditData, c.cmd):
			if c.size < 16 {
				return nil, refuse("bad load command at %#x", c.at)
			}
			dataoff, datasize := uint64(le.Uint32(data[c.at+8:])), uint64(le.Uint32(data[c.at+12:]))
			if c.cmd == lcFunctionStarts {
				le.PutUint32(data[c.at+12:], uint32(size+guardGrow))
			} else if off < dataoff+datasize && dataoff < end || off < dataoff && dataoff < end {
				return nil, refuse("load command %#x overlaps the function starts", c.cmd)
			} else if err = put(c.at+8, dataoff); err != nil {
				return nil, err
			}
		case c.cmd == lcSymtab:
			if c.size < 24 {
				return nil, refuse("bad load command at %#x", c.at)
			}
			if err = put(c.at+8, uint64(le.Uint32(data[c.at+8:]))); err != nil {
				return nil, err
			}
			if err = put(c.at+16, uint64(le.Uint32(data[c.at+16:]))); err != nil {
				return nil, err
			}
		case c.cmd == lcDysymtab:
			if c.size < 80 {
				return nil, refuse("bad load command at %#x", c.at)
			}
			// tocoff, modtaboff, extrefsymoff, indirectsymoff, extreloff, locreloff: each with its count behind it
			for _, field := range []int{32, 40, 48, 56, 64, 72} {
				if le.Uint32(data[c.at+field+4:]) != 0 {
					if err = put(c.at+field, uint64(le.Uint32(data[c.at+field:]))); err != nil {
						return nil, err
					}
				}
			}
		case c.cmd == lcSegment64:
			if trimmed(data[c.at+8:c.at+24]) == "__LINKEDIT" {
				vmsize, filesize := le.Uint64(data[c.at+32:]), le.Uint64(data[c.at+48:])+guardGrow
				le.PutUint64(data[c.at+32:], max(vmsize, (filesize+0x3fff)&^0x3fff))
				le.PutUint64(data[c.at+48:], filesize)
			}
		case !slices.Contains(noOffsets, c.cmd):
			return nil, refuse("load command %#x is not one this knows", c.cmd)
		}
	}
	return slices.Concat(data[:off], blob, data[end:]), nil
}

// Guards is where each step's guard stub is, in the order the steps run.
type Guards []Guard

// Guard is one step's name and its stub's address.
type Guard struct {
	Name string
	At   uint64
}

// Patch gives the arm64e slice of ControlCenter its guards using the default GuardSpec.
func Patch(slice []byte) ([]byte, Guards, error) {
	return PatchWithSpec(slice, defaultSpec)
}

// PatchWithSpec gives the arm64e slice of ControlCenter its transition-step guards described by sp and lists them in
// LC_FUNCTION_STARTS. The result is unsigned: its old signature is stale and has moved with __LINKEDIT. SLICE is not changed.
func PatchWithSpec(slice []byte, sp GuardSpec) ([]byte, Guards, error) {
	data := bytes.Clone(slice)
	cmds, segs, err := check(data, sp)
	if err != nil {
		return nil, nil, err
	}
	var guards Guards
	var addrs []uint64
	var code []byte
	at := map[string]uint64{}
	for _, s := range sp.Steps {
		address := sp.Cave + uint64(len(code))
		b, err := stubWithSpec(address, s, sp)
		if err != nil {
			return nil, nil, err
		}
		code = append(code, b...)
		guards, addrs, at[s.Name] = append(guards, Guard{s.Name, address}), append(addrs, address), address
	}
	copy(data[sp.Cave-sp.Base:], code)
	for _, s := range sp.Sites {
		to, word := at[s.Step], data[s.At-sp.Base:]
		if s.Kind == "adrp_add" {
			le.PutUint32(word, adrp(16, s.At, to))
			le.PutUint32(word[4:], addImm(16, 16, uint32(to&0xfff)))
			continue
		}
		op := uint32(0x14000000)
		if s.Kind == "bl" {
			op = 0x94000000
		}
		w, err := b26(op, s.At, to)
		if err != nil {
			return nil, nil, err
		}
		le.PutUint32(word, w)
	}
	out, err := addStarts(data, cmds, segs, addrs)
	if err != nil {
		return nil, nil, err
	}
	return out, guards, nil
}
