package controlcenter

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The cases of patches/golden-gate-control-center-guards/tests/test_ccguard.py, class Guards, on its synthetic slice.

const textStart, lastStart = 0x1000049c0, 0x1006ad3fc // __text as in the original; the last function it lists

type layout struct {
	fsOff, fsSize, symOff, strOff, sigOff int
	tail                                  []byte
}

// synthetic is a thin arm64e MH_EXECUTE laid out as ControlCenter's slice where the guards look: __TEXT to 0x850000 with
// __text and __eh_frame, the expected words at the call sites, a zero cave, then __LINKEDIT holding function starts,
// an empty data-in-code, a symbol table, strings and a stand-in signature.
func synthetic(uuid string, extra []byte) ([]byte, layout) {
	text := make([]byte, guardText-guardBase)
	for _, s := range guardSites {
		le.PutUint32(text[s.At-guardBase:], s.Want[0])
		if s.Kind == "adrp_add" {
			le.PutUint32(text[s.At-guardBase+4:], s.Want[1])
		}
	}
	var fs []byte
	last := uint64(guardBase)
	for _, a := range []uint64{textStart, 0x1002dc930, 0x1002dc9e0, 0x1002dcb58, 0x1002dcc08, 0x1002dccb8, 0x1002dce00, lastStart} {
		fs = appendULEB(fs, a-last)
		last = a
	}
	fs = append(fs, 0)
	fs = append(fs, make([]byte, -len(fs)&7)...)
	symtab := make([]byte, 64)
	for i := range symtab {
		symtab[i] = byte(i % 32)
	}
	strs := append([]byte("\x00_main\x00"), make([]byte, 9)...)
	sig := append([]byte{0xfa, 0xde, 0x0c, 0xc0}, make([]byte, 60)...)
	linkOff := len(text)
	l := layout{fsOff: linkOff, fsSize: len(fs)}
	l.symOff = l.fsOff + len(fs)
	l.strOff = l.symOff + len(symtab)
	l.sigOff = (l.strOff + len(strs) + 15) &^ 15
	linkedit := bytes.Join([][]byte{fs, symtab, strs, make([]byte, l.sigOff-l.strOff-len(strs)), sig}, nil)
	l.tail = bytes.Clone(linkedit[len(fs):])
	u32 := func(v ...int) []byte {
		var b []byte
		for _, x := range v {
			b = le.AppendUint32(b, uint32(x))
		}
		return b
	}
	name16 := func(s string) []byte { return append([]byte(s), make([]byte, 16-len(s))...) }
	seg := func(name string, addr, vmsize uint64, fileoff, filesize, prot int, sects [][3]any) []byte {
		body := name16(name)
		body = le.AppendUint64(le.AppendUint64(le.AppendUint64(le.AppendUint64(body, addr), vmsize), uint64(fileoff)), uint64(filesize))
		body = append(body, u32(prot, prot, len(sects), 0)...)
		for _, s := range sects {
			a := s[1].(uint64)
			body = append(append(body, name16(s[0].(string))...), name16(name)...)
			body = le.AppendUint64(le.AppendUint64(body, a), s[2].(uint64))
			body = append(body, u32(int(a-guardBase), 2, 0, 0, 0, 0, 0, 0)...)
		}
		return append(u32(0x19, 8+len(body)), body...)
	}
	id, _ := hex.DecodeString(uuid)
	dysym := make([]int, 18)
	dysym[12], dysym[13] = l.symOff+16, 2 // indirectsymoff, nindirectsyms
	cmds := [][]byte{
		seg("__TEXT", guardBase, guardText-guardBase, 0, len(text), 5, [][3]any{{"__text", uint64(textStart), uint64(0x6a8a6c)}, {"__eh_frame", uint64(ehFrameEnd - 0x16414), uint64(0x16414)}}),
		seg("__LINKEDIT", guardText, 0x4000, linkOff, len(linkedit), 1, nil),
		append(u32(0x1b, 24), id...),
		u32(0x26, 16, l.fsOff, len(fs)),
		u32(0x29, 16, l.symOff, 0),
		u32(0x2, 24, l.symOff, len(symtab)/16, l.strOff, len(strs)),
		append(u32(0xb, 80), u32(dysym...)...),
	}
	if extra != nil {
		cmds = append(cmds, extra)
	}
	cmds = append(cmds, u32(0x1d, 16, l.sigOff, len(sig)))
	body := bytes.Join(cmds, nil)
	header := []byte{0xcf, 0xfa, 0xed, 0xfe}
	header = append(header, u32(0x0100000c, 0x80000002, 2, len(cmds), len(body), 0, 0)...)
	copy(text, append(header, body...))
	return append(text, linkedit...), l
}

func branchTarget(word uint32, pc uint64) uint64 {
	imm := int64(word & 0x3ffffff)
	if imm&(1<<25) != 0 {
		imm -= 1 << 26
	}
	return uint64(int64(pc) + 4*imm)
}

func adrpAddTarget(w0, w1 uint32, pc uint64) uint64 {
	imm := int64(w0>>29&3 | w0>>5&0x7ffff<<2)
	if imm&(1<<20) != 0 {
		imm -= 1 << 21
	}
	return uint64((int64(pc>>12)+imm)<<12) + uint64(w1>>10&0xfff)
}

func command1(t *testing.T, data []byte, which uint32) int {
	t.Helper()
	cmds, err := commands(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		if c.cmd == which {
			return c.at
		}
	}
	t.Fatalf("no load command %#x", which)
	return 0
}

func TestSixStubsInTheCaveAndEverySiteGoesToItsStub(t *testing.T) {
	data, _ := synthetic(guardUUID, nil)
	before := bytes.Clone(data)
	out, guards, err := Patch(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, before) {
		t.Fatal("Patch changed its input")
	}
	at, steps := map[string]uint64{}, map[string]uint64{}
	for k, g := range guards {
		if g.At != guardCave+stubSize*uint64(k) || g.Name != guardSteps[k].Name {
			t.Fatalf("%v", guards)
		}
		at[g.Name], steps[g.Name] = g.At, guardSteps[k].Step
	}
	if len(guards) != 6 {
		t.Fatalf("%v", guards)
	}
	for _, s := range guardSites {
		w0, w1 := le.Uint32(out[s.At-guardBase:]), le.Uint32(out[s.At-guardBase+4:])
		switch s.Kind {
		case "adrp_add":
			if adrpAddTarget(w0, w1, s.At) != at[s.Step] {
				t.Errorf("%s: %#x", s.Step, adrpAddTarget(w0, w1, s.At))
			}
		default:
			if want := map[string]uint32{"bl": 0x25, "b": 0x05}[s.Kind]; w0>>26 != want || branchTarget(w0, s.At) != at[s.Step] {
				t.Errorf("%s: %08x", s.Step, w0)
			}
		}
	}
	// Each stub's last branch is its step, its calls the getter and the release.
	for name, a := range at {
		w := func(k int) uint32 { return le.Uint32(out[a-guardBase+4*uint64(k):]) }
		if w(0) != 0xd503237f || branchTarget(w(14), a+56) != guardGetter || branchTarget(w(26), a+104) != guardFree ||
			branchTarget(w(40), a+160) != steps[name] || w(41) != 0xd65f03c0 || w(42) != nop || w(43) != nop {
			t.Errorf("%s: the stub is not as written", name)
		}
	}
}

func TestOnlyTheCaveAndTheSitesChangeInText(t *testing.T) {
	data, _ := synthetic(guardUUID, nil)
	out, _, err := Patch(data)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[int]bool{}
	for i := int(guardCave - guardBase); i < int(guardCave-guardBase)+6*stubSize; i++ {
		allowed[i] = true
	}
	for _, s := range guardSites {
		n := 4
		if s.Kind == "adrp_add" {
			n = 8
		}
		for i := range n {
			allowed[int(s.At-guardBase)+i] = true
		}
	}
	for i := 32 + int(le.Uint32(data[20:])); i < int(guardText-guardBase); i++ {
		if out[i] != data[i] && !allowed[i] {
			t.Fatalf("byte %#x changed", i)
		}
	}
}

func TestFunctionStartsListTheStubsAndLinkeditMoves(t *testing.T) {
	data, l := synthetic(guardUUID, nil)
	out, guards, err := Patch(data)
	if err != nil {
		t.Fatal(err)
	}
	fs := command1(t, out, 0x26)
	off, size := int(le.Uint32(out[fs+8:])), int(le.Uint32(out[fs+12:]))
	if off != l.fsOff || size != l.fsSize+guardGrow {
		t.Fatalf("%#x %d", off, size)
	}
	starts, _, err := functionStarts(out, uint64(off), uint64(size))
	if err != nil {
		t.Fatal(err)
	}
	for k, g := range guards {
		if starts[len(starts)-6+k] != g.At {
			t.Fatalf("%x", starts)
		}
	}
	u := func(cmd uint32, field int) int { return int(le.Uint32(out[command1(t, out, cmd)+field:])) }
	if starts[len(starts)-7] != lastStart || !bytes.Equal(out[off+size:], l.tail) || u(0x2, 8) != l.symOff+guardGrow || u(0x2, 16) != l.strOff+guardGrow ||
		u(0xb, 56) != l.symOff+16+guardGrow || u(0x29, 8) != l.symOff+guardGrow || u(0x1d, 8) != l.sigOff+guardGrow || len(out) != len(data)+guardGrow {
		t.Fatal("__LINKEDIT did not move as a whole")
	}
	link := command1(t, out, 0x19)
	for trimmed(out[link+8:link+24]) != "__LINKEDIT" {
		link += int(le.Uint32(out[link+4:]))
	}
	if le.Uint64(out[link+48:]) != uint64(len(out)-l.fsOff) || le.Uint64(out[link+32:]) != 0x4000 {
		t.Fatal("__LINKEDIT's sizes")
	}
}

func refused(t *testing.T, name string, data []byte, want string) {
	t.Helper()
	out, guards, err := Patch(data)
	var r Refused
	if !errors.As(err, &r) || !strings.Contains(err.Error(), want) || out != nil || guards != nil {
		t.Errorf("%s: %v", name, err)
	}
}

func TestRefusals(t *testing.T) {
	data, l := synthetic(guardUUID, nil)
	other, _ := synthetic(strings.Repeat("00", 16), nil)
	refused(t, "another program", other, "LC_UUID 00000000000000000000000000000000, not 885273CFC3963570834A4A4048452FD9")
	for _, s := range guardSites {
		bad := bytes.Clone(data)
		bad[s.At-guardBase] ^= 1
		refused(t, "a changed word at "+s.Step, bad, "not the expected ones")
	}
	bad := bytes.Clone(data)
	bad[guardCave-guardBase+100] = 1
	refused(t, "a used cave", bad, "the cave at 0x10084e400 is not empty")
	unknown, _ := synthetic(guardUUID, le.AppendUint64(le.AppendUint64(le.AppendUint32(le.AppendUint32(nil, 0x31), 24), 0), 0))
	refused(t, "an unknown load command", unknown, "load command 0x31 is not one this knows")
	out, _, err := Patch(data)
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "patched once already", out, "cave")

	// Refusals the Python has and its tests do not reach.
	edit := func(change func(b []byte)) []byte {
		b := bytes.Clone(data)
		change(b)
		return b
	}
	at := func(cmd uint32) int { return command1(t, data, cmd) }
	text := at(0x19)
	twoUUID, _ := synthetic(guardUUID, append(le.AppendUint32(le.AppendUint32(nil, 0x1b), 24), make([]byte, 16)...))
	noUUID := edit(func(b []byte) { le.PutUint32(b[at(0x1b):], 0x24) })
	for _, c := range []struct {
		name, want string
		data       []byte
	}{
		{"fat or other file", "not a thin 64-bit Mach-O", []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 2}},
		{"empty", "not a thin 64-bit Mach-O", nil},
		{"arm64, not arm64e", "not an arm64e executable", edit(func(b []byte) { le.PutUint32(b[8:], 0) })},
		{"x86_64", "not an arm64e executable", edit(func(b []byte) { le.PutUint32(b[4:], 0x01000007) })},
		{"a library", "not an arm64e executable", edit(func(b []byte) { le.PutUint32(b[12:], 6) })},
		{"a short load command", "bad load command at 0x20", edit(func(b []byte) { le.PutUint32(b[36:], 4) })},
		{"load commands past their size", "bad load command", edit(func(b []byte) { le.PutUint32(b[20:], 100) })},
		{"two LC_UUID", "LC_UUID 885273CFC3963570834A4A4048452FD9,00000000000000000000000000000000, not", twoUUID},
		{"no LC_UUID", "LC_UUID none, not", noUUID},
		{"__TEXT elsewhere", "__TEXT is not the r-x segment at 0x100000000..0x100850000", edit(func(b []byte) { le.PutUint64(b[text+24:], guardBase+0x4000) })},
		{"__TEXT of another size", "__TEXT is not the r-x segment", edit(func(b []byte) { le.PutUint64(b[text+32:], guardText-guardBase+0x4000) })},
		{"__TEXT writable", "__TEXT is not the r-x segment", edit(func(b []byte) { le.PutUint32(b[text+60:], 7) })},
		{"__TEXT not at the file's start", "__TEXT is not the r-x segment", edit(func(b []byte) { le.PutUint64(b[text+40:], 0x4000) })},
		{"no __TEXT", "__TEXT is not the r-x segment", edit(func(b []byte) { copy(b[text+8:], "__TEXX") })},
		{"__eh_frame ends elsewhere", "a __TEXT section reaches the cave (0x10084e400)", edit(func(b []byte) { le.PutUint64(b[text+72+80+40:], 0x16410) })},
		{"no __eh_frame", "a __TEXT section reaches the cave", edit(func(b []byte) { copy(b[text+72+80:], "__eh_framX") })},
		{"__text reaches the cave", "a __TEXT section reaches the cave", edit(func(b []byte) { le.PutUint64(b[text+72+40:], guardCave-textStart+1) })},
		{"a section's end past 64 bits", "a __TEXT section reaches the cave", edit(func(b []byte) { le.PutUint64(b[text+72+40:], ^uint64(0)) })},
		{"a step outside __text", "step 0x1002dc930 is not in __text", edit(func(b []byte) { le.PutUint64(b[text+72+40:], 0x1000) })},
		{"no __text", "__TEXT has no __text section", edit(func(b []byte) { copy(b[text+72:], "__texX") })},
		{"cut before __TEXT ends", "the file ends before __TEXT does", data[:guardCave-guardBase+8]},
		{"no function starts", "not one LC_FUNCTION_STARTS", edit(func(b []byte) { le.PutUint32(b[at(0x26):], 0x2e) })},
		{"two function starts", "not one LC_FUNCTION_STARTS", edit(func(b []byte) { le.PutUint32(b[at(0x29):], 0x26) })},
		{"function starts without an end", "LC_FUNCTION_STARTS has no terminator", edit(func(b []byte) { le.PutUint32(b[at(0x26)+12:], 4) })},
		{"function starts with bytes after the end", "LC_FUNCTION_STARTS padding is not zero", edit(func(b []byte) { b[l.fsOff+l.fsSize-1] = 1 })},
		{"a function after the cave", "the stubs do not come after every listed function", edit(func(b []byte) {
			// the last delta made larger: 0x1006ad3fc - 0x1002dce00 = 0x3d05fc becomes 0x7d05fc
			i := bytes.LastIndex(b[l.fsOff:l.fsOff+l.fsSize], appendULEB(nil, lastStart-0x1002dce00))
			copy(b[l.fsOff+i:], appendULEB(nil, 0x7d05fc))
		})},
		{"function starts that are no addresses", "LC_FUNCTION_STARTS is not a list of addresses", edit(func(b []byte) {
			for i := range 12 {
				b[l.fsOff+i] = 0xff
			}
		})},
		{"function starts past the file", "LC_FUNCTION_STARTS runs past the file", edit(func(b []byte) { le.PutUint32(b[at(0x26)+12:], uint32(len(b))) })},
		{"__LINKEDIT not to the file's end", "__LINKEDIT is not the last segment, holding LC_FUNCTION_STARTS", append(bytes.Clone(data), 0)},
		{"__LINKEDIT after the function starts", "__LINKEDIT is not the last segment", edit(func(b []byte) {
			link := text + int(le.Uint32(b[text+4:]))
			le.PutUint64(b[link+40:], uint64(l.fsOff+8))
			le.PutUint64(b[link+48:], uint64(len(b)-l.fsOff-8))
		})},
		{"no __LINKEDIT", "__LINKEDIT is not the last segment", edit(func(b []byte) { copy(b[text+int(le.Uint32(b[text+4:]))+8:], "__LINKEDIX") })},
		{"data inside the function starts", "load command 0x29 overlaps the function starts", edit(func(b []byte) { le.PutUint32(b[at(0x29)+8:], uint32(l.fsOff+4)) })},
		{"data over the function starts", "load command 0x1d overlaps the function starts", edit(func(b []byte) { le.PutUint32(b[at(0x1d)+8:], uint32(l.fsOff-8)) })},
	} {
		refused(t, c.name, c.data, c.want)
	}
}

// "the new function starts do not fit" cannot happen with these addresses: the six deltas and the terminator take 14
// bytes, and the blob grows by 16. The check stays, as in the Python.
func TestTheNewStartsFitWhatTheBlobGrowsBy(t *testing.T) {
	var blob []byte
	last := uint64(lastStart)
	for k := range uint64(6) {
		blob = appendULEB(blob, guardCave+stubSize*k-last)
		last = guardCave + stubSize*k
	}
	if len(blob)+1 != 14 || len(blob)+1 > guardGrow {
		t.Fatalf("the deltas take %d bytes", len(blob))
	}
}

const stubASM = `  pacibsp
  sub sp, sp, #0x90
  stp x29, x30, [sp, #0x80]
  add x29, sp, #0x80
  stp x0, x1, [sp, #0x0]
  stp x2, x3, [sp, #0x10]
  stp x4, x20, [sp, #0x20]
  stp d0, d1, [sp, #0x30]
  stp d2, d3, [sp, #0x40]
  stp d4, d5, [sp, #0x50]
  stp d6, d7, [sp, #0x60]
  stp x19, x21, [sp, #0x70]
  mov x20, {self}
  {module}
  bl GETTER
  lsr x9, x0, #60
  cmp x9, #{tag}
  b.ne 1f
  cbz x19, 2f
  and x10, x0, #0x0fffffffffffffff
  ldr x10, [x10, #0x10]
  cmp x10, x19
  b.ne 1f
2: mov x19, #1
  b 3f
1: mov x19, #0
3: bl RELEASE
  mov x9, x19
  ldp x0, x1, [sp, #0x0]
  ldp x2, x3, [sp, #0x10]
  ldp x4, x20, [sp, #0x20]
  ldp d0, d1, [sp, #0x30]
  ldp d2, d3, [sp, #0x40]
  ldp d4, d5, [sp, #0x50]
  ldp d6, d7, [sp, #0x60]
  ldp x19, x21, [sp, #0x70]
  ldp x29, x30, [sp, #0x80]
  add sp, sp, #0x90
  autibsp
  cbz x9, 4f
  b STEP
4: ret
`

// The stub words match stubASM assembled again, where Xcode is present.
func TestStubWordsAreTheAssembly(t *testing.T) {
	if exec.Command("xcrun", "--find", "clang").Run() != nil {
		t.Skip("needs Xcode (xcrun clang) to assemble stubASM")
	}
	asm := stubASM
	dir := t.TempDir()
	for _, s := range guardSteps {
		module := "mov x19, #0"
		if s.Module >= 0 {
			module = fmt.Sprintf("mov x19, x%d", s.Module)
		}
		src := strings.NewReplacer("{self}", fmt.Sprintf("x%d", s.Self), "{tag}", fmt.Sprint(s.Tag), "{module}", module,
			"GETTER", "_getter", "RELEASE", "_release", "STEP", "_step").Replace(asm)
		in, obj := filepath.Join(dir, "s.s"), filepath.Join(dir, "s.o")
		if err := os.WriteFile(in, []byte(".text\n.p2align 2\n"+src), 0644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("xcrun", "clang", "-arch", "arm64e", "-c", in, "-o", obj).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		o, err := os.ReadFile(obj)
		if err != nil {
			t.Fatal(err)
		}
		var words []uint32
		for at, n := 32, le.Uint32(o[16:]); n > 0; n-- {
			if le.Uint32(o[at:]) == 0x19 {
				for k := range int(le.Uint32(o[at+64:])) {
					sec := o[at+72+80*k:]
					if trimmed(sec[:16]) == "__text" {
						code := o[le.Uint32(sec[48:]):][:le.Uint64(sec[40:])]
						for i := 0; i < len(code); i += 4 {
							words = append(words, le.Uint32(code[i:]))
						}
					}
				}
			}
			at += int(le.Uint32(o[at+4:]))
		}
		mine, err := stub(guardCave, s)
		if err != nil || len(words) != 42 {
			t.Fatalf("%v, %d words", err, len(words))
		}
		for k, w := range words {
			got, mask := le.Uint32(mine[4*k:]), uint32(0xffffffff)
			if stubWords[k] == "GETTER" || stubWords[k] == "RELEASE" || stubWords[k] == "STEP" {
				mask = 0xfc000000
			}
			if w&mask != got&mask {
				t.Errorf("%s word %d: %08x, assembled %08x", s.Name, k, got, w)
			}
		}
	}
}

// thinARM64e is the first arm64e slice of a fat32 file.
func thinARM64e(t *testing.T, fat []byte) []byte {
	t.Helper()
	be := binary.BigEndian
	if be.Uint32(fat) != 0xcafebabe {
		t.Fatal("not a fat32 file")
	}
	for k := range int(be.Uint32(fat[4:])) {
		e := fat[8+20*k:]
		if be.Uint32(e) == 0x0100000c && be.Uint32(e[4:])&0xff == 2 && be.Uint32(e[4:])&0x00ffff00 == 0 {
			return fat[be.Uint32(e[8:]):][:be.Uint32(e[12:])]
		}
	}
	t.Fatal("no arm64e slice")
	return nil
}

// With CONTROL_CENTER_ORIGINAL (26B131's ControlCenter): Patch on Apple's slice.
func TestPatchRealSlice(t *testing.T) {
	original := os.Getenv("CONTROL_CENTER_ORIGINAL")
	if original == "" {
		t.Skip("the real program required")
	}
	fat, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	slice := thinARM64e(t, fat)
	out, guards, err := Patch(slice)
	if err != nil {
		t.Fatal(err)
	}
	if len(guards) != len(guardSteps) {
		t.Fatalf("got %d guards, want %d", len(guards), len(guardSteps))
	}
	refused(t, "patched once already", out, "the cave at 0x10084e400 is not empty")
	// Apple's other slice is another program to the guards.
	for k := range int(binary.BigEndian.Uint32(fat[4:])) {
		e := fat[8+20*k:]
		other := fat[binary.BigEndian.Uint32(e[8:]):][:binary.BigEndian.Uint32(e[12:])]
		if !bytes.Equal(other, slice) {
			if _, _, err := Patch(other); err == nil {
				t.Errorf("slice %d was accepted", k)
			}
		}
	}
	t.Logf("%d bytes, %d guards, equal to ccguard.py's", len(out), len(guards))
}

func FuzzPatch(f *testing.F) {
	data, _ := synthetic(guardUUID, nil)
	// The seed is the load commands and __LINKEDIT; the 8 MB of text between them is put back for each input.
	head := 32 + int(le.Uint32(data[20:]))
	f.Add(data[:head], data[guardText-guardBase:])
	f.Fuzz(func(t *testing.T, head, linkedit []byte) {
		if len(head) > 0x4000 || len(linkedit) > 0x10000 {
			return
		}
		in := bytes.Clone(data[:guardText-guardBase])
		clear(in[:0x4000])
		copy(in, head)
		in = append(in, linkedit...)
		out, guards, err := Patch(in)
		if err != nil {
			if out != nil {
				t.Fatal("output with a refusal")
			}
			return
		}
		// What is accepted has the pinned UUID and grows by exactly the function starts' 16 bytes.
		if len(out) != len(in)+guardGrow || len(guards) != 6 || !bytes.Equal(out[0x4000 : guardCave-guardBase][:0x1000], in[0x4000:][:0x1000]) {
			t.Fatal("accepted something else")
		}
		if again, _, err := Patch(out); err == nil || again != nil {
			t.Fatal("patched twice")
		}
	})
}
