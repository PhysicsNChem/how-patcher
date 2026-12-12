package opencore

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/work"
	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/pyjson"
	"howett.net/plist"
)

// testdata/binder is one synthetic case of the recipe's Python tests (testdata/kc_bind_cases.py, case "binder"): a
// small collection, the row recorded from it, and in out/ what src/kc_bind.py wrote for it.

// IntelCommpage.kext of the case is kept once, in commpage/ (the repository ignores folders named *.kext): binderCase
// puts it into the row, the bound row and Python's result, where the case has it.
func binderCase(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/binder")); err != nil {
		t.Fatal(err)
	}
	for _, tree := range []string{"row", "bound", "out"} {
		for from, to := range map[string]string{"Info.plist": "Contents/Info.plist", "IntelCommpage": commpageBinary} {
			b, err := os.ReadFile(filepath.Join(dir, "commpage", from))
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, tree, commpageKext, to)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

const siteByte = 8225 // a byte of the early-VM initializer in testdata/binder/kc

var baseConfig = []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Kernel</key>
	<dict>
		<key>Add</key>
		<array/>
		<key>Patch</key>
		<array/>
	</dict>
	<key>Misc</key>
	<dict>
		<key>Debug</key>
		<dict/>
	</dict>
	<key>NVRAM</key>
	<dict>
		<key>Add</key>
		<dict>
			<key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key>
			<dict>
				<key>boot-args</key>
				<string>-v</string>
			</dict>
		</dict>
	</dict>
</dict>
</plist>
`)

type call struct {
	argv  []string
	stdin string
}

type tree struct {
	t         *testing.T
	dir       string
	calls     []call
	failAt    int  // the call that fails, from 1; 0: none
	amfiFails bool // AMFI's part refuses the collection
}

func (tr *tree) path(parts ...string) string {
	return filepath.Join(append([]string{tr.dir}, parts...)...)
}

func (tr *tree) put(content []byte, parts ...string) {
	tr.t.Helper()
	p := tr.path(parts...)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) read(parts ...string) []byte {
	tr.t.Helper()
	b, err := os.ReadFile(tr.path(parts...))
	if err != nil {
		tr.t.Fatal(err)
	}
	return b
}

// newTree is a System, an EFI partition and the recipe's folder as the kit has it, from the synthetic case.
func newTree(t *testing.T) *tree {
	t.Helper()
	tr := &tree{t: t, dir: t.TempDir()}
	// The synthetic collection has no kernel identity and no AMFI: the two parts that read them are stood in for.
	stamp, amfi := stampHaoExec, amfiDyld
	t.Cleanup(func() { stampHaoExec, amfiDyld = stamp, amfi })
	stampHaoExec = func(_, exe []byte, kext string) ([]byte, string, error) {
		return append(exe, " stamped"...), "stamped " + kext, nil
	}
	amfiDyld = func(_ []byte, _ string, config []byte) ([]byte, *AMFIPolicy, error) {
		if tr.amfiFails {
			return nil, nil, &work.Stop{What: "AMFI refused", Why: "the test's"}
		}
		var parsed map[string]any
		if _, err := plist.Unmarshal(config, &parsed); err != nil {
			return nil, nil, err
		}
		if err := amfiInstall(parsed, amfiPatch([]byte{1}, []byte{2}, "27.2.0")); err != nil {
			return nil, nil, err
		}
		written, err := coreplist.WritePlist(parsed, false)
		return written, &AMFIPolicy{Record: []byte("{}"), Line: "amfi"}, err
	}
	source := binderCase(t)
	data := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, d := range []string{"out", "tmp"} {
		if err := os.MkdirAll(tr.path(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tr.put(data("kc"), "sys", bootCollection)
	edit, _ := hex.DecodeString(internalInstall)
	tr.put(append([]byte("dyld "), edit...), "sys/usr/lib/dyld")
	tr.put(baseConfig, "esp", Config)
	for _, pair := range [][2]string{{"row", "recipe/inputs/kernel_repair_efi"}, {"stage", "recipe/build"}} {
		if err := os.CopyFS(tr.path(pair[1]), os.DirFS(filepath.Join(source, pair[0]))); err != nil {
			t.Fatal(err)
		}
	}
	tr.put(data("profile.json"), "recipe/inputs/kernel_repair_binding/profile.json")
	tr.put(data("header.hpp"), "recipe/inputs/intel_commpage_abi")
	tr.put([]byte("executable"), "recipe/inputs/hao_runtime/HaoExec.kext", haoExecBinary)
	tr.put([]byte("# the profile's producer\n"), "recipe", bindingSource)
	reasons := pyjson.New().Set("kext:IntelCommpage.kext", "the test's").Set("kext:HaoExec.kext", "the test's").Set("nvram-add:"+apple+":boot-args", "the test's").Set("nvram:WriteFlash=None", "the test's")
	for _, comment := range repairComments {
		reasons.Set("kernel-patch:"+comment, "the test's")
	}
	reasons.Set("kernel-patch:"+amfiComment, "the test's")
	tr.put(pyjson.Dumps(reasons, 1, false), "recipe/src/config-reasons.json")
	tr.put([]byte(`{"IntelCommpage.kext": {"kind": "hao", "source": "hao"}, "HaoExec.kext": {"kind": "hao", "source": "hao"}}`), "recipe/src/kext-provenance.json")
	return tr
}

func (tr *tree) apply() error {
	tr.t.Helper()
	open := func(name string) *os.Root {
		r, err := os.OpenRoot(tr.path(name))
		if err != nil {
			tr.t.Fatal(err)
		}
		tr.t.Cleanup(func() { r.Close() })
		return r
	}
	tr.calls = nil
	run := func(_ context.Context, argv ...string) error {
		tr.calls = append(tr.calls, call{argv, ""})
		if len(tr.calls) == tr.failAt {
			return errors.New("the program failed")
		}
		return nil
	}
	esp := open("esp")
	s := Step{System: open("sys"), ESP: esp, SystemPath: tr.path("sys"), ESPPath: tr.path("esp"),
		RecipePath: tr.path("recipe"), Output: tr.path("out"), Scratch: tr.path("tmp"), Run: run,
		Now: func() time.Time { return time.Unix(0, 0) }}
	stageDir := tr.t.TempDir()
	stageOut, err := os.OpenRoot(stageDir)
	if err != nil {
		tr.t.Fatal(err)
	}
	defer stageOut.Close()
	records, err := s.stageTo(context.Background(), stageOut)
	if err != nil {
		return err
	}
	if err := fs.WalkDir(stageOut.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || p == "." {
			return werr
		}
		if d.IsDir() {
			return esp.MkdirAll(p, 0o755)
		}
		b, err := stageOut.ReadFile(p)
		if err != nil {
			return err
		}
		if err := esp.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return esp.WriteFile(p, b, 0o644)
	}); err != nil {
		return err
	}
	for name, body := range records {
		if err := os.WriteFile(filepath.Join(s.Output, name), body, 0o644); err != nil {
			return err
		}
	}
	if err := s.Run(context.Background(), "plutil", "-lint", filepath.Join(s.ESPPath, Config)); err != nil {
		return err
	}
	if err := DropAppleDouble(context.Background(), esp); err != nil {
		return err
	}
	recipeRoot := open("recipe")
	reasons, err := recipeRoot.OpenRoot("src")
	if err != nil {
		return err
	}
	defer reasons.Close()
	return Audit(context.Background(), esp, reasons, s.Target)
}

func (tr *tree) scratchEmpty() {
	tr.t.Helper()
	if left, _ := os.ReadDir(tr.path("tmp")); len(left) != 0 {
		tr.t.Fatalf("the folder of the bound repairs was left behind: %v", left)
	}
}

func TestStepBindsInstallsAndStartsTheScripts(t *testing.T) {
	tr := newTree(t)
	if err := tr.apply(); err != nil {
		t.Fatal(err)
	}
	tr.scratchEmpty()
	// the synthetic profile names no producer, so the recorded repairs do not bind and the binder binds alone
	record, err := pyjson.Decode(tr.read("out/kc-binder.json"))
	if err != nil || record.(*pyjson.Object).Str("mode") != "binder-only" {
		t.Fatal("not bound by the binder alone", err)
	}
	if _, err := os.Stat(tr.path("out/kernel-repair-binding.json")); err == nil {
		t.Fatal("a record of recorded repairs that did not bind")
	}
	config := string(tr.read("esp", Config))
	for _, comment := range repairComments {
		if strings.Count(config, comment) != 1 {
			t.Fatalf("the configuration lacks the repair %q", comment)
		}
	}
	if !strings.Contains(config, "<string>IntelCommpage.kext</string>") {
		t.Fatal("the configuration lacks IntelCommpage's entry")
	}
	want, _ := os.ReadFile("testdata/binder/commpage/IntelCommpage")
	if !bytes.Equal(tr.read("esp", commpageKext, commpageBinary), want) {
		t.Fatal("the kexts on the EFI partition are not the rows'")
	}
	if string(tr.read("esp", haoExec, haoExecBinary)) != "executable stamped" {
		t.Fatal("HaoExec was not stamped")
	}
	if !strings.Contains(config, amfiComment) || !strings.Contains(config, "<string>HaoExec.kext</string>") {
		t.Fatal("the configuration lacks AMFI's patch or HaoExec's entry")
	}
	if string(tr.read("out/amfi-dyld.json")) != "{}" {
		t.Fatal("the AMFI record was not written")
	}
	if len(tr.calls) != 1 || strings.Join(tr.calls[0].argv, " ") != "plutil -lint "+tr.path("esp", Config) {
		t.Fatalf("programs started: %v", tr.calls)
	}
	// a second run on its own result changes nothing
	if err := tr.apply(); err != nil || string(tr.read("esp", Config)) != config {
		t.Fatal("a second run changed the configuration", err)
	}
}

func TestARefusedCollectionLeavesTheEFIPartitionAsItWas(t *testing.T) {
	for name, spoil := range map[string]func(tr *tree){
		"the initializer's code differs": func(tr *tree) {
			kc := tr.read("sys", bootCollection)
			kc[siteByte] ^= 1
			tr.put(kc, "sys", bootCollection)
		},
		"dyld lacks its edit":       func(tr *tree) { tr.put([]byte("dyld"), "sys/usr/lib/dyld") },
		"the staged binder changed": func(tr *tree) { tr.put([]byte("{}"), "recipe/build/fixture/pv-alias.json") },
		"the header is not pinned":  func(tr *tree) { tr.put([]byte("// other\n"), "recipe/inputs/intel_commpage_abi") },
		"the kext is not the row's": func(tr *tree) {
			tr.put([]byte("other"), "recipe/inputs/kernel_repair_efi", commpageKext, commpageBinary)
		},
		"AMFI refuses the collection": func(tr *tree) { tr.amfiFails = true },
		"the configuration is empty":  func(tr *tree) { tr.put([]byte("<plist version=\"1.0\"><dict/></plist>"), "esp", Config) },
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTree(t)
			spoil(tr)
			before := tr.read("esp", Config)
			err := tr.apply()
			if err == nil {
				t.Fatal("accepted")
			}
			t.Log(err)
			if !bytes.Equal(tr.read("esp", Config), before) || len(tr.calls) != 0 {
				t.Fatal("the configuration changed or a program was started")
			}
			if _, err := os.Stat(tr.path("esp/EFI/OC/Kexts")); err == nil {
				t.Fatal("a kext was copied to the EFI partition")
			}
			tr.scratchEmpty()
		})
	}
}

func TestAStopLeavesAWholeConfiguration(t *testing.T) {
	tr := newTree(t)
	tr.failAt = 1 // plutil, after the configuration was replaced whole
	if err := tr.apply(); err == nil {
		t.Fatal("plutil failed and the step did not")
	}
	tr.scratchEmpty()
	if !strings.Contains(string(tr.read("esp", Config)), amfiComment) {
		t.Fatal("the configuration is not the finished one")
	}
	if _, err := os.Stat(tr.path("esp", Config+".new")); err == nil {
		t.Fatal("a half-written configuration was left")
	}
	tr.failAt = 0
	if err := tr.apply(); err != nil {
		t.Fatalf("the step cannot be run again: %v", err)
	}
}

func TestBindingEqualsPythonsOnTheSyntheticCase(t *testing.T) {
	source := binderCase(t)
	open := func(name string) *os.Root {
		r, err := os.OpenRoot(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	out := filepath.Join(t.TempDir(), "out")
	_, mode, err := Binding{Stage: open("stage"), Collection: read("kc"), Row: open("row"), Profile: read("profile.json"),
		Header: read("header.hpp"), RowBound: filepath.Join(source, "bound"), Out: out, Now: func() time.Time { return time.Unix(0, 0) }}.Bind()
	if err != nil || mode != "binder" {
		t.Fatal(mode, err)
	}
	mine, err := os.OpenRoot(out)
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Close()
	names, want, _ := filesBelow(open("out"), ".")
	mineNames, have, _ := filesBelow(mine, ".")
	if len(names) != 6 || strings.Join(names, "\n") != strings.Join(mineNames, "\n") {
		t.Fatalf("files %v, Python wrote %v", mineNames, names)
	}
	for _, name := range names {
		if want[name] != have[name] {
			t.Errorf("%s differs from what Python wrote", name)
		}
	}
	kc := read("kc")
	kc[siteByte] ^= 1
	_, _, err = Binding{Stage: open("stage"), Collection: kc, Row: open("row"), Profile: read("profile.json"), Header: read("header.hpp"),
		Out: filepath.Join(t.TempDir(), "out"), Now: time.Now}.Bind()
	if err == nil || !strings.Contains(err.Error(), "site: bytes at") {
		t.Fatalf("a changed initializer: %v", err)
	}
}

func TestSmallRules(t *testing.T) {
	big := func(s string) any { v, _ := pyjson.Decode([]byte(s)); return v }
	if pyjson.Equal(big("18446743523953737728"), big("18446743523953737729")) {
		t.Error("two addresses one apart are the same number")
	}
	if !pyjson.Equal(big(`{"a": 1, "b": [2]}`), big(`{"b": [2], "a": 1}`)) || pyjson.Equal(big(`{"a": 1}`), big(`{"a": 1, "b": null}`)) {
		t.Error("objects are not compared as Python compares them")
	}
	if comparePaths("a.b/x", "a/x") <= 0 || comparePaths("EFI/OC/Kexts/x", "EFI/OC/config.plist") >= 0 {
		t.Error("paths are not ordered name by name")
	}
	if got := pyTime(time.Date(2026, 12, 8, 1, 2, 3, 4000, time.UTC)); got != "2026-12-08T01:02:03.000004+00:00" {
		t.Error(got)
	}
	if got := pyTime(time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC)); got != "2026-12-08T01:02:03+00:00" {
		t.Error(got)
	}
	if _, err := userTrapPrologue(make([]byte, 64)); err == nil {
		t.Error("a user_trap without the saved-state accesses was taken")
	}
	if _, _, err := csrLayout(make([]byte, 40), 0, 0); err == nil {
		t.Error("another csr_get_active_config was taken")
	}
	if _, err := loadCommands([]byte{0xcf, 0xfa, 0xed, 0xfe}, 0, false); err == nil {
		t.Error("a file of four bytes was read as a Mach-O")
	}
}
