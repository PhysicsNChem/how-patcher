package controlcenter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
)

const schema3Patch = "../../../patches/system/golden-gate-control-center-guards.patch.json"

// test_ccguard.py, class Fat.
func TestFatLayoutRoundTrip(t *testing.T) {
	parts := []part{{cpuARM64, 0x80000002, bytes.Repeat([]byte("a"), 20000)}, {cpuARM64, 0x80000003, bytes.Repeat([]byte("b"), 100)}, {cpuX8664, 3, bytes.Repeat([]byte("c"), 5000)}}
	data, err := fatBuild(parts)
	if err != nil {
		t.Fatal(err)
	}
	back, err := fatSlices(data)
	if err != nil || len(back) != 3 {
		t.Fatal(err)
	}
	for i := range parts {
		if !samePart(parts[i], back[i]) {
			t.Fatalf("slice %d", i)
		}
	}
	if be.Uint32(data[16:]) != 1<<14 || len(data) != int(be.Uint32(data[8+40+8:]))+5000 {
		t.Fatal("not 16 KiB aligned, or padded after the last slice")
	}
	for _, c := range []struct {
		want string
		data []byte
	}{
		{"not a fat32 file", []byte{0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0}},
		{"not a fat32 file", nil},
		{"bad fat header", []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0}},
		{"bad fat header", []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 9}},
		{"bad fat header", data[:20]},
		{"a slice runs past the file", data[:len(data)-1]},
	} {
		if _, err := fatSlices(c.data); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.want, err)
		}
	}
}

func TestTheStepWritesWhatPatchJSONDeclares(t *testing.T) {
	b, err := os.ReadFile(schema3Patch)
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		ID      string
		Install []struct{ To string }
	}
	if err = json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.ID != "golden-gate-control-center-guards" || len(p.Install) != 2 || p.Install[0].To != Path || p.Install[1].To != Record {
		t.Fatalf("%+v", p)
	}
	b, err = os.ReadFile("../identity/programs.txt")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, Path+"  ") {
			n++
			if !strings.Contains(line, "  golden-gate-control-center-guards  @arm64e  ") {
				t.Fatal(line)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d lines for the program", n)
	}
}

func TestStubUUIDIsAVersion5UUID(t *testing.T) {
	// uuid.uuid5(UUID('6c1f2a4e-9b0d-5e2f-8a51-3d7c0e94b6a1'), 'arm64-uuid:' + '00'*16 + ';x86_64-sections:' + sha256(b'').hexdigest())
	mo := make([]byte, 32+24)
	copy(mo, []byte{0xcf, 0xfa, 0xed, 0xfe})
	le.PutUint32(mo[16:], 1)
	le.PutUint32(mo[20:], 24)
	le.PutUint32(mo[32:], lcUUID)
	le.PutUint32(mo[36:], 24)
	got, err := stubUUID(mo, mo)
	if err != nil {
		t.Fatal(err)
	}
	if got[6]>>4 != 5 || got[8]>>6 != 2 {
		t.Fatalf("%x is not a version 5 UUID", got)
	}
	if python := os.Getenv("HAO_TEST_PYTHON"); python != "" {
		out, err := exec.Command(python, "-I", "-B", "-c", "import uuid,hashlib;print(uuid.uuid5(uuid.UUID('6c1f2a4e-9b0d-5e2f-8a51-3d7c0e94b6a1'), 'arm64-uuid:'+'00'*16+';x86_64-sections:'+hashlib.sha256(b'').hexdigest()).hex)").Output()
		if err != nil || strings.TrimSpace(string(out)) != strings.ToLower(strings.ReplaceAll(strings.TrimSpace(string(out)), "-", "")) {
			t.Fatal(err)
		}
		if want := strings.TrimSpace(string(out)); want != hexOf(got) {
			t.Fatalf("%s, Python %s", hexOf(got), want)
		}
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	var s strings.Builder
	for _, c := range b {
		s.WriteByte(digits[c>>4])
		s.WriteByte(digits[c&15])
	}
	return s.String()
}

// Without the pinned original nothing is made, whatever else is given.
func TestMakeRefusesAnotherOriginal(t *testing.T) {
	data, _ := synthetic(guardUUID, nil)
	fat, err := fatBuild([]part{{cpuARM64, 0x80000002, data}})
	if err != nil {
		t.Fatal(err)
	}
	out, facts, err := Make(context.Background(), fat, fat, nil, nil, t.TempDir())
	var refused Refused
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "sha256 "+work.SHA256(fat)+" does not match guard spec") || out != nil || facts != nil {
		t.Fatal(err)
	}
	if already(fat, fat) {
		t.Fatal("another original counts as guarded")
	}
}

func TestPatchWithCustomSpec(t *testing.T) {
	sp := DefaultSpec()
	sp.UUID = "11223344556677889900AABBCCDDEEFF"
	data, _ := synthetic(sp.UUID, nil)
	if _, _, err := Patch(data); err == nil {
		t.Fatal("default spec unexpectedly accepted custom UUID")
	}
	out, guards, err := PatchWithSpec(data, sp)
	if err != nil || len(guards) != len(sp.Steps) || len(out) != len(data)+guardGrow {
		t.Fatalf("PatchWithSpec failed for custom UUID: err=%v guards=%d", err, len(guards))
	}
}

func TestBuilderLayoutRefillsSlackFromBefore(t *testing.T) {
	// Thin 64-bit Mach-O with one LC_CODE_SIGNATURE holding a 1-blob SuperBlob of 28 bytes and 36 bytes of slack.
	dataoff, datasize := 32+16, 64
	signed := make([]byte, dataoff+datasize)
	copy(signed, []byte{0xcf, 0xfa, 0xed, 0xfe})
	le.PutUint32(signed[16:], 1)
	le.PutUint32(signed[20:], 16)
	le.PutUint32(signed[32:], lcCodeSignature)
	le.PutUint32(signed[36:], 16)
	le.PutUint32(signed[40:], uint32(dataoff))
	le.PutUint32(signed[44:], uint32(datasize))
	blob := signed[dataoff:]
	be.PutUint32(blob[0:], 0xfade0cc0)
	be.PutUint32(blob[4:], 28)
	be.PutUint32(blob[8:], 1)
	be.PutUint32(blob[12:], 0)
	be.PutUint32(blob[16:], 20)
	be.PutUint32(blob[20:], 0xfade0c02)
	be.PutUint32(blob[24:], 8)
	for i := 28; i < datasize; i++ {
		blob[i] = 0xee // overwritten slack
	}
	before := bytes.Repeat([]byte{0x5a}, dataoff+40) // ends 24 bytes before signed ends
	out, err := builderLayout(signed, before)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out[:dataoff+28], signed[:dataoff+28]) {
		t.Fatal("builderLayout modified bytes inside the SuperBlob")
	}
	if !bytes.Equal(out[dataoff+28:dataoff+40], bytes.Repeat([]byte{0x5a}, 12)) {
		t.Fatal("builderLayout did not refill slack from before")
	}
	if !bytes.Equal(out[dataoff+40:], make([]byte, datasize-40)) {
		t.Fatal("builderLayout did not zero slack past before's end")
	}
}

type real struct {
	original, embedded, info, seal []byte
	contents, python               string
}

func realInputs(t *testing.T) real {
	t.Helper()
	original, embedded, contents := os.Getenv("CONTROL_CENTER_ORIGINAL"), os.Getenv("CONTROL_CENTER_EMBEDDED"), os.Getenv("CONTROL_CENTER_CONTENTS")
	if original == "" || embedded == "" || contents == "" {
		t.Skip("set CONTROL_CENTER_ORIGINAL, CONTROL_CENTER_EMBEDDED and CONTROL_CENTER_CONTENTS")
	}
	read := func(p string) []byte {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return real{read(original), read(embedded), read(contents + "/Info.plist"), read(contents + "/_CodeSignature/CodeResources"), contents, os.Getenv("HAO_TEST_PYTHON")}
}

// test_ccguard.py, class RealProgram, and the same files through cc_guards.py make.
func TestMakeRealProgram(t *testing.T) {
	r := realInputs(t)
	ctx := context.Background()
	out, facts, err := Make(ctx, r.embedded, r.original, r.info, r.seal, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := Make(ctx, r.embedded, r.original, r.info, r.seal, t.TempDir())
	if err != nil || !bytes.Equal(out, again) {
		t.Fatal("not the same bytes every time", err)
	}
	if facts.AppleCDHash != "713f97c2c077480ef63e09d23d1538448524248f" {
		t.Fatal(facts.AppleCDHash)
	}
	slices, _ := fatSlices(out)
	orig, _ := fatSlices(r.original)
	patched, _, err := Patch(orig[0].data)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := codePart(slices[0].data)
	b, _ := codePart(patched)
	if !bytes.Equal(a, b) || !samePart(slices[1], orig[1]) || !already(out, r.original) || already(r.original, r.original) {
		t.Fatal("the result is not the guarded slice, Apple's other slice and a stub that names it")
	}
	// As in the Python, the embedded program without the guards also counts as "already": its stub names its arm
	// slice. Install asks this only after a refusal (TestInstallRefusalOfAnUnguardedProgramEndsAsAlready).
	if !already(r.embedded, r.original) {
		t.Fatal("the embedded program does not count as already, unlike cc_guards.py")
	}
	t.Logf("sha256 %s, %d bytes; arm64e %s, stub %s", facts.SHA256, len(out), facts.CDHash, facts.StubCDHash)
}

// Every refusal of make that needs the real files: each changes one thing.
func TestMakeRefusalsRealProgram(t *testing.T) {
	r := realInputs(t)
	inst, _ := fatSlices(r.embedded)
	rebuilt := func(change func(p []part)) []byte {
		p := make([]part, len(inst))
		for i := range inst {
			p[i] = part{inst[i].cpu, inst[i].sub, bytes.Clone(inst[i].data)}
		}
		change(p)
		b, err := fatBuild(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	stub := len(inst) - 1
	recOff, _, err := section(inst[stub].data, "__TEXT", "__hao_slice")
	if err != nil {
		t.Fatal(err)
	}
	uuidAt := func(mo []byte) int {
		cmds, _ := loadCommands(mo)
		for _, c := range cmds {
			if c.cmd == lcUUID {
				return c.at + 8
			}
		}
		return 0
	}
	ssig, _ := signature(inst[stub].data)
	for _, c := range []struct {
		name, want                     string
		embedded, original, info, seal []byte
	}{
		{name: "the original changed", want: "the original is not 26B131's ControlCenter", original: append(bytes.Clone(r.original), 0)},
		{name: "Apple's file itself, no stub", want: "the installed file is not Apple's slices followed by one x86_64 stub", embedded: r.original},
		{name: "a byte after the last slice", want: "the installed file is not laid out as hao-runtime lays out", embedded: append(bytes.Clone(r.embedded), 0)},
		{name: "not a fat file", want: "not a fat32 file", embedded: inst[0].data},
		{name: "an arm slice changed", want: "the installed file is not Apple's slices followed by one x86_64 stub", embedded: rebuilt(func(p []part) { p[1].data[len(p[1].data)/2] ^= 1 })},
		{name: "the stub first", want: "the installed file is not Apple's slices followed by one x86_64 stub", embedded: rebuilt(func(p []part) { p[0], p[1], p[2] = p[2], p[0], p[1] })},
		{name: "two stubs", want: "the installed file is not Apple's slices followed by one x86_64 stub", embedded: func() []byte {
			b, _ := fatBuild(append(append([]part{}, inst...), inst[stub]))
			return b
		}()},
		{name: "an Apple slice missing", want: "the installed file is not Apple's slices followed by one x86_64 stub", embedded: func() []byte {
			b, _ := fatBuild([]part{inst[0], inst[stub]})
			return b
		}()},
		{name: "another Info.plist", want: "the bundle file of special slot -1 is not the one Apple's signature binds", info: append(bytes.Clone(r.info), '\n')},
		{name: "another resource seal", want: "the bundle file of special slot -3 is not the one Apple's signature binds", seal: append(bytes.Clone(r.seal), '\n')},
		{name: "a stub that names another slice", want: "the installed stub does not name Apple's arm64e slice", embedded: rebuilt(func(p []part) { p[stub].data[recOff+12] ^= 1 })},
		{name: "a stub with another LC_UUID", want: "the installed stub's LC_UUID does not follow hao-embed's rule", embedded: rebuilt(func(p []part) { p[stub].data[uuidAt(p[stub].data)] ^= 1 })},
		{name: "a stub with other code", want: "the installed stub's LC_UUID does not follow hao-embed's rule", embedded: rebuilt(func(p []part) {
			off, _, _ := section(p[stub].data, "__TEXT", "__text")
			p[stub].data[off] ^= 1
		})},
		{name: "a stub signed with other flags", want: "the installed stub is not signed ad hoc as hao-embed signs it", embedded: rebuilt(func(p []part) {
			be.PutUint32(p[stub].data[ssig.directories[0].at+12:], csAdhoc|csRuntime|0x800)
		})},
		{name: "a stub that is not ad hoc", want: "the installed stub is not signed ad hoc as hao-embed signs it", embedded: rebuilt(func(p []part) {
			be.PutUint32(p[stub].data[ssig.directories[0].at+12:], csRuntime)
		})},
		{name: "a stub with another identifier", want: "the installed stub is not signed ad hoc as hao-embed signs it", embedded: rebuilt(func(p []part) {
			d := p[stub].data[ssig.directories[0].at:]
			d[be.Uint32(d[20:])] ^= 1
		})},
		{name: "a stub bound to another Info.plist", want: "the installed stub does not bind the bundle file of special slot -1", embedded: rebuilt(func(p []part) {
			d := ssig.directories[0]
			p[stub].data[d.at+int(d.hashOff)-int(d.hashSize)] ^= 1
		})},
		{name: "a stub bound to another seal", want: "the installed stub does not bind the bundle file of special slot -3", embedded: rebuilt(func(p []part) {
			d := ssig.directories[0]
			p[stub].data[d.at+int(d.hashOff)-3*int(d.hashSize)] ^= 1
		})},
		{name: "a stub without a signature", want: "not one LC_CODE_SIGNATURE", embedded: rebuilt(func(p []part) {
			cmds, _ := loadCommands(p[stub].data)
			for _, c := range cmds {
				if c.cmd == lcCodeSignature {
					le.PutUint32(p[stub].data[c.at:], 0x32)
				}
			}
		})},
	} {
		embedded, original, info, seal := r.embedded, r.original, r.info, r.seal
		if c.embedded != nil {
			embedded = c.embedded
		}
		if c.original != nil {
			original = c.original
		}
		if c.info != nil {
			info = c.info
		}
		if c.seal != nil {
			seal = c.seal
		}
		work := t.TempDir()
		out, facts, err := Make(context.Background(), embedded, original, info, seal, work)
		var refused Refused
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), c.want) || out != nil || facts != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if left, _ := os.ReadDir(work); len(left) != 0 {
			t.Errorf("%s: codesign was started before the refusal", c.name)
		}
	}
}

func copyTree(t *testing.T, r real, mode os.FileMode) (*os.Root, *os.Root) {
	t.Helper()
	open := func() *os.Root {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { root.Close() })
		return root
	}
	sys, pristine := open(), open()
	for _, root := range []*os.Root{sys, pristine} {
		if err := root.MkdirAll(Contents+"/MacOS", 0755); err != nil {
			t.Fatal(err)
		}
		if err := root.MkdirAll(Contents+"/_CodeSignature", 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string][]byte{Path: r.embedded, Contents + "/Info.plist": r.info, Contents + "/_CodeSignature/CodeResources": r.seal} {
		if err := sys.WriteFile(name, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := pristine.WriteFile(Path, r.original, 0755); err != nil {
		t.Fatal(err)
	}
	return sys, pristine
}

func inode(t *testing.T, root *os.Root, name string) (uint64, os.FileMode) {
	t.Helper()
	st, err := root.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino, st.Mode()
}

func runPureInstall(ctx context.Context, sys, pristine *os.Root, stage string) (producer.Result, error) {
	return Producer().Run(ctx, producer.Request{
		Views: map[string]artifact.View{
			"system":   artifact.WrapRoot("system", sys),
			"pristine": artifact.WrapRoot("pristine", pristine),
		},
		StageDir: stage,
	})
}

// install in a folder with copies of the real files via the pure B2 producer.
func TestInstallRealProgram(t *testing.T) {
	r := realInputs(t)
	ctx := context.Background()
	sys, pristine := copyTree(t, r, 0755)
	stage := t.TempDir()
	res, err := runPureInstall(ctx, sys, pristine, stage)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(stage, Path))
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(filepath.Join(stage, Record))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err = json.Unmarshal(record, &parsed); err != nil || parsed["path"] != Path || parsed["sha256"] != work.SHA256(got) {
		t.Fatalf("%s: %v", record, err)
	}
	if res.Delta == nil || len(res.Delta.Entries) != 2 {
		t.Fatalf("unexpected delta: %+v", res.Delta)
	}
	t.Logf("program %s, record %s", work.SHA256(got), work.SHA256(record))
	// A second run on the already-guarded program writes nothing.
	if err := sys.WriteFile(Path, got, 0755); err != nil {
		t.Fatal(err)
	}
	stage2 := t.TempDir()
	again, err := runPureInstall(ctx, sys, pristine, stage2)
	if err != nil || again.Delta != nil || len(again.Lines) != 1 || !strings.Contains(again.Lines[0], "already has the guards (the installed file is not Apple's slices followed by one x86_64 stub); nothing written") {
		t.Fatalf("%+v %v", again, err)
	}
	if entries, _ := os.ReadDir(stage2); len(entries) != 0 {
		t.Fatalf("second run staged files: %v", entries)
	}
	// Apple's codesign accepts both slices' signatures against their bytes.
	for _, arch := range []string{"arm64e", "x86_64"} {
		if out, err := exec.Command(codesignTool, "--verify", "--no-strict", "--arch", arch, filepath.Join(sys.Name(), Path)).CombinedOutput(); err != nil {
			t.Errorf("codesign --verify --arch %s: %s", arch, out)
		}
	}
}

// A refusal writes nothing: not the program, not the record.
func TestInstallRefusalsLeaveTheSystem(t *testing.T) {
	r := realInputs(t)
	ctx := context.Background()
	check := func(name string, sys, pristine *os.Root, want string, target []byte) {
		t.Helper()
		stage := t.TempDir()
		_, err := runPureInstall(ctx, sys, pristine, stage)
		var stop *work.Stop
		if !errors.As(err, &stop) || !strings.Contains(stop.Why, want) {
			t.Errorf("%s: %v", name, err)
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Errorf("%s: refusal staged files: %v", name, entries)
		}
		if target != nil {
			if now, _ := sys.ReadFile(Path); !bytes.Equal(now, target) {
				t.Errorf("%s: the program changed", name)
			}
		}
	}
	sys, pristine := copyTree(t, r, 0755)
	if err := pristine.WriteFile(Path, append(bytes.Clone(r.original), 0), 0755); err != nil {
		t.Fatal(err)
	}
	check("another original", sys, pristine, "cc-guards: refused: the original is not 26B131's ControlCenter", r.embedded)

	sys, pristine = copyTree(t, r, 0755)
	if err := sys.WriteFile(Path, r.original, 0755); err != nil {
		t.Fatal(err)
	}
	check("no stub embedded", sys, pristine, "cc-guards: refused: the installed file is not Apple's slices followed by one x86_64 stub; nothing written", r.original)

	sys, pristine = copyTree(t, r, 0755)
	sys.Remove(Contents + "/_CodeSignature/CodeResources")
	check("no resource seal", sys, pristine, "_CodeSignature/CodeResources is missing or a link; nothing written", r.embedded)

	sys, pristine = copyTree(t, r, 0755)
	sys.Rename(Path, Path+".real")
	if err := sys.Symlink("ControlCenter.real", Path); err != nil {
		t.Fatal(err)
	}
	check("the program is a link", sys, pristine, "ControlCenter is missing or a link; nothing written", nil)
	if b, _ := sys.ReadFile(Path + ".real"); !bytes.Equal(b, r.embedded) {
		t.Error("the link's target changed")
	}

	sys, pristine = copyTree(t, r, 0755)
	pristine.Remove(Path)
	check("no original", sys, pristine, "Apple's original Control Center cannot be read", r.embedded)

	sys, pristine = copyTree(t, r, 0755)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := runPureInstall(cancelled, sys, pristine, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if now, _ := sys.ReadFile(Path); !bytes.Equal(now, r.embedded) {
		t.Error("a cancelled run changed the program")
	}
}

// What the Python does and this keeps: when make refuses a program that hao-runtime embedded but that has no guards
// yet (here: the bundle's Info.plist is not the one Apple's signature binds), "already" is true for it, because its
// stub names its arm slice. The step then says the program already has the guards and ends well, with nothing written.
func TestInstallRefusalOfAnUnguardedProgramEndsAsAlready(t *testing.T) {
	r := realInputs(t)
	sys, pristine := copyTree(t, r, 0755)
	if err := sys.WriteFile(Contents+"/Info.plist", append(bytes.Clone(r.info), '\n'), 0644); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	done, err := runPureInstall(context.Background(), sys, pristine, stage)
	const line = "cc-guards: " + Path + " already has the guards (the bundle file of special slot -1 is not the one Apple's signature binds); nothing written"
	if err != nil || done.Delta != nil || len(done.Lines) != 1 || done.Lines[0] != line {
		t.Fatalf("%+v %v", done, err)
	}
	if entries, _ := os.ReadDir(stage); len(entries) != 0 {
		t.Fatalf("staged files: %v", entries)
	}
}

func FuzzReaders(f *testing.F) {
	data, _ := synthetic(guardUUID, nil)
	head := 32 + int(le.Uint32(data[20:]))
	f.Add(data[:head])
	fat, _ := fatBuild([]part{{cpuARM64, 0x80000002, data[:head]}, {cpuX8664, 3, data[:head]}})
	f.Add(fat[:1<<14+head])
	sigBlob := []byte{0xfa, 0xde, 0x0c, 0xc0, 0, 0, 0, 100, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 20, 0xfa, 0xde, 0x0c, 0x02, 0, 0, 0, 60}
	f.Add(append(sigBlob, make([]byte, 80)...))
	f.Fuzz(func(t *testing.T, b []byte) {
		// None of the readers may panic or read past what it was given, whatever the bytes.
		if parts, err := fatSlices(b); err == nil {
			for _, p := range parts {
				signature(p.data)
			}
		}
		// As a thin slice whose signature command points at the bytes themselves.
		mo := make([]byte, 32+16+72, 32+16+72+len(b))
		copy(mo, []byte{0xcf, 0xfa, 0xed, 0xfe})
		le.PutUint32(mo[16:], 2)
		le.PutUint32(mo[20:], 16+72)
		le.PutUint32(mo[32:], lcCodeSignature)
		le.PutUint32(mo[36:], 16)
		le.PutUint32(mo[40:], uint32(len(mo)))
		le.PutUint32(mo[44:], uint32(len(b)))
		le.PutUint32(mo[48:], lcSegment64)
		le.PutUint32(mo[52:], 72)
		copy(mo[56:], "__LINKEDIT")
		mo = append(mo, b...)
		if s, err := signature(mo); err == nil {
			codeValid(mo, s)
			sliceRecord(s)
			if _, err := bind(mo, [][]byte{infoSlot: nil, resourcesSlot: nil}); err == nil && len(s.directories) == 0 {
				t.Fatal("bound nothing")
			}
		}
		signature(b)
		section(b, "__TEXT", "__hao_slice")
		sectionsDigest(b)
		machoUUID(b)
		codePart(b)
		setUUID(b, make([]byte, 16))
		already(b, b)
	})
}
