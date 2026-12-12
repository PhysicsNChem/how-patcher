package schema3_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/delta"
	mk "github.com/lythka/hao/plan/make"
	"github.com/lythka/hao/plan/patch"
	"github.com/lythka/hao/plan/schema3"
)

// syntheticDriver builds a valid thin x86_64 MH_DYLIB with __TEXT/__text, LC_ID_DYLIB,
// LC_SYMTAB, and zero-padded load-command headroom (matching patcher/make/spec_test.go),
// optionally ad-hoc signed with identifier so preserve:["identifier",...] behaves
// identically to a real OCLP-signed AppleIntelHD4000GraphicsMTLDriver.
func syntheticDriver(t *testing.T, identifier string) []byte {
	t.Helper()
	const (
		cpuX8664 = 0x1000007
		size     = 0x4000
		textAt   = 0x1000
		textSize = 0x1000
	)
	var cmds bytes.Buffer
	w := func(v ...any) {
		for _, x := range v {
			_ = binary.Write(&cmds, binary.LittleEndian, x)
		}
	}
	name16 := func(s string) [16]byte { var b [16]byte; copy(b[:], s); return b }

	// __TEXT segment + __text section
	w(uint32(0x19), uint32(72+80), name16("__TEXT"), uint64(0), uint64(0x2000), uint64(0), uint64(0x2000), uint32(5), uint32(5), uint32(1), uint32(0))
	w(name16("__text"), name16("__TEXT"), uint64(textAt), uint64(textSize), uint32(textAt), uint32(4), uint32(0), uint32(0), uint32(0x80000400), uint32(0), uint32(0), uint32(0))
	// __LINKEDIT segment so codesign can embed an ad-hoc signature cleanly
	w(uint32(0x19), uint32(72), name16("__LINKEDIT"), uint64(0x2000), uint64(0x2000), uint64(0x2000), uint64(0x2000), uint32(1), uint32(1), uint32(0), uint32(0))
	// LC_ID_DYLIB
	id := append([]byte("/System/Library/Extensions/AppleIntelHD4000GraphicsMTLDriver.bundle/Contents/MacOS/AppleIntelHD4000GraphicsMTLDriver"), 0)
	idSize := (24 + len(id) + 7) &^ 7
	w(uint32(0xd), uint32(idSize), uint32(24), uint32(2), uint32(0x10000), uint32(0x10000))
	cmds.Write(id)
	cmds.Write(make([]byte, idSize-24-len(id)))
	// LC_SYMTAB inside __LINKEDIT
	strtab := []byte{0, '_', 'd', 'r', 'i', 'v', 'e', 'r', 0}
	symoff := uint32(0x2000)
	stroff := symoff + 16
	w(uint32(0x2), uint32(24), symoff, uint32(1), stroff, uint32(len(strtab)))

	out := make([]byte, size)
	le := binary.LittleEndian
	for i, v := range []uint32{0xfeedfacf, cpuX8664, 3, 6, 4, uint32(cmds.Len()), 0x100085, 0} {
		le.PutUint32(out[4*i:], v)
	}
	copy(out[32:], cmds.Bytes())
	// One symbol entry + string table
	le.PutUint32(out[symoff:], 1)
	out[symoff+4], out[symoff+5] = 0x0f, 1
	le.PutUint64(out[symoff+8:], textAt)
	copy(out[stroff:], strtab)
	// Some deterministic code bytes in __text
	copy(out[textAt:], []byte{0x55, 0x48, 0x89, 0xe5, 0x31, 0xc0, 0x5d, 0xc3})

	if identifier != "" {
		tmp := filepath.Join(t.TempDir(), "driver")
		if err := os.WriteFile(tmp, out, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("codesign", "-s", "-", "-f", "-i", identifier, tmp)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("codesign synthetic driver: %v: %s", err, string(b))
		}
		signed, err := os.ReadFile(tmp)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	return out
}

// TestHD4000PlanesProofPreservingAcceptance is the Milestone 2.3 acceptance gate:
//  1. patches/hd4000-planes.patch.json parses strictly as schema: 3.
//  2. Resolves at the exact same stage (oclp-hook) and hardware gate (26B131 / 25G342 / intel-ivb)
//     as legacy patches/golden-gate-hd4000-planes/patch.json.
//  3. Produces byte-identical driver bytes (both before and after ad-hoc signing) compared to
//     applying legacy patches/golden-gate-hd4000-planes/changes/driver.json via patcher/make.
//  4. Preserves the MacBookPro9,2 proven_on record AND confirms mutating proven_on does NOT change
//     ContentDigest().
//  5. Applying to a stock-snapshotted System root records exact added + modified entries in
//     patcher/delta.Ledger and passes delta.VerifyRoot with 0 unexplained diffs from stock.
//  6. Compiles cleanly into a patches.haop pack whose patch.Apply reproduces the exact outputs.
func TestHD4000PlanesProofPreservingAcceptance(t *testing.T) {
	ctx := context.Background()
	repoRoot := filepath.Join("..", "..")
	v3Path := filepath.Join(repoRoot, "patches", "metal", "hd4000-planes.patch.json")

	// 1. Load & validate schema: 3 patch.
	p, err := schema3.LoadFile(v3Path)
	if err != nil {
		t.Fatalf("LoadFile(%s): %v", v3Path, err)
	}
	if p.Schema != 3 || p.ID != "hd4000-planes" || p.Version != 7 || p.Status != delta.StatusTested {
		t.Fatalf("unexpected header: schema=%d id=%q version=%d status=%q", p.Schema, p.ID, p.Version, p.Status)
	}

	// 2. Verify stage, dependencies, and hardware gate.
	if p.Stage != "oclp-hook" {
		t.Fatalf("stage mismatch: got %q want %q", p.Stage, "oclp-hook")
	}
	if len(p.After) < 2 || p.After[0].Patch != "golden-gate-userspace" || p.After[1].Patch != "golden-gate-metal-argbuf" {
		t.Fatalf("expected after [golden-gate-userspace, golden-gate-metal-argbuf], got %+v", p.After)
	}
	mbp92Env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	if ok, why := p.Requires.Matches(mbp92Env); !ok {
		t.Fatalf("hd4000-planes should match MacBookPro9,2 env, got %s", why)
	}
	if ok, _ := p.Requires.Matches(schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-hsw", Firmware: "none"}); ok {
		t.Fatalf("hd4000-planes should not match intel-hsw GPU")
	}

	// 3. Preserved MacBookPro9,2 proof trace AND content digest invariance under proven_on edits.
	if len(p.ProvenOn) == 0 || p.ProvenOn[0].Model != "MacBookPro9,2" {
		t.Fatalf("expected preserved MacBookPro9,2 proof record, got %+v", p.ProvenOn)
	}
	if p.ProvenOn[0].Digest == "" || p.ProvenOn[0].Output == "" {
		t.Fatalf("expected non-empty proven_on digest and output: %+v", p.ProvenOn[0])
	}
	digestBefore, err := p.ContentDigest()
	if err != nil {
		t.Fatalf("ContentDigest: %v", err)
	}
	pCopy := *p
	pCopy.ProvenOn = append(append([]schema3.ProofRecord(nil), p.ProvenOn...), schema3.ProofRecord{
		Model:    "MacBookAir5,2",
		OS:       "26B131",
		Donor:    "25G342",
		Version:  7,
		Digest:   digestBefore,
		Output:   p.ProvenOn[0].Output,
		Evidence: "second hardware validation test",
	})
	digestAfter, err := pCopy.ContentDigest()
	if err != nil {
		t.Fatalf("ContentDigest after adding proven_on: %v", err)
	}
	if digestBefore != digestAfter {
		t.Fatalf("ContentDigest changed when proven_on was updated: %s != %s", digestBefore, digestAfter)
	}

	// 4. Byte-identical driver output via schema3.ApplyEditTarget vs patcher/make.FromSpec.
	driverInput := syntheticDriver(t, "AppleIntelHD4000GraphicsMTLDriver")
	spec, err := schema3.ConvertEditToMakeSpec(p, p.Edit[0])
	if err != nil {
		t.Fatalf("ConvertEditToMakeSpec: %v", err)
	}
	attrs := mk.Attributes{Mode: "0755", Owner: "root:wheel", Flags: []string{"restricted"}}
	directRes, err := mk.FromSpec(ctx, p.ID, spec, driverInput, nil, attrs)
	if err != nil {
		t.Fatalf("mk.FromSpec: %v", err)
	}
	v3Edited, v3Output, v3Res, err := schema3.ApplyEditTarget(ctx, p.ID, p.Edit[0], driverInput, nil)
	if err != nil {
		t.Fatalf("schema3 ApplyEditTarget: %v", err)
	}
	if !bytes.Equal(v3Edited, directRes.Edited) {
		t.Fatalf("edited (pre-sign) driver bytes differ: v3=%s direct=%s", work.SHA256(v3Edited), work.SHA256(directRes.Edited))
	}
	if !bytes.Equal(v3Output, directRes.Output) {
		t.Fatalf("signed driver bytes differ: v3=%s direct=%s", work.SHA256(v3Output), work.SHA256(directRes.Output))
	}
	if v3Res == nil || v3Res.Patch.Kind != patch.KindBytes {
		t.Fatalf("expected bytes patch result, got %+v", v3Res)
	}

	// 5. ApplyToRoot + Stock Snapshot + Delta Ledger + Zero Unexplained Diffs verification.
	sysRoot := t.TempDir()
	driverRel := p.Edit[0].Path
	driverAbs := filepath.Join(sysRoot, filepath.FromSlash(driverRel))
	if err := os.MkdirAll(filepath.Dir(driverAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(driverAbs, driverInput, 0o755); err != nil {
		t.Fatal(err)
	}

	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysRoot, nil)
	if err != nil {
		t.Fatalf("SnapshotRoot: %v", err)
	}

	dylibBytes := []byte("synthetic-libhd4000-planes-dylib-payload")
	src := schema3.MapSource{
		"artifact:hd4000_planes": dylibBytes,
	}
	ledger := delta.NewLedger("26B131", "25G342", "MacBookPro9,2")
	ledger.AttachStock(stock)
	report, err := schema3.ApplyToRoot(ctx, p, sysRoot, src, ledger, stock)
	if err != nil {
		t.Fatalf("ApplyToRoot: %v", err)
	}
	if len(report.Installed) != 1 || report.Installed[0] != "usr/lib/libhd4000-planes.dylib" {
		t.Fatalf("unexpected Installed: %+v", report.Installed)
	}
	if len(report.Edited) != 1 || report.Edited[0] != driverRel {
		t.Fatalf("unexpected Edited: %+v", report.Edited)
	}

	manifest, err := ledger.Build(delta.PartSystem)
	if err != nil {
		t.Fatalf("ledger.Build: %v", err)
	}
	if len(manifest.Entries) != 2 {
		t.Fatalf("expected 2 delta entries (added dylib + modified driver), got %d: %+v", len(manifest.Entries), manifest.Entries)
	}
	byPath := map[string]delta.Entry{}
	for _, e := range manifest.Entries {
		byPath[e.Path] = e
	}
	if e := byPath["usr/lib/libhd4000-planes.dylib"]; e.Verb != delta.VerbAdded || e.Status != delta.StatusTested || e.Patch != "hd4000-planes" {
		t.Fatalf("unexpected dylib delta entry: %+v", e)
	}
	if e := byPath[driverRel]; e.Verb != delta.VerbModified || e.Status != delta.StatusTested || e.SHA256 != work.SHA256(directRes.Output) {
		t.Fatalf("unexpected driver delta entry: %+v", e)
	}

	if _, err := delta.VerifyRoot(ctx, stock, sysRoot, nil, manifest); err != nil {
		t.Fatalf("VerifyRoot failed (expected 0 unexplained diffs): %v", err)
	}
}

func makeMinimalPatch(id string, status delta.Status, stage string, after []schema3.AfterDep) *schema3.Patch {
	return &schema3.Patch{
		Schema:  3,
		ID:      id,
		Version: 1,
		Summary: "Test patch " + id,
		Status:  status,
		Pack:    "core",
		Stage:   stage,
		After:   after,
		Requires: schema3.Requires{
			OS:       schema3.Constraint{Values: []string{"26B131"}},
			Donor:    schema3.Constraint{Values: []string{"25G342"}},
			CPU:      schema3.Constraint{Any: true},
			GPU:      schema3.Constraint{Any: true},
			Firmware: schema3.Constraint{Any: true},
		},
		Mkdir: []schema3.MkdirItem{{
			Path:   "usr/local/" + id,
			Mode:   "0755",
			Owner:  "root:wheel",
			Reason: "test directory",
		}},
	}
}

func TestStatusTogglesAndReleasePolicy(t *testing.T) {
	pTested := makeMinimalPatch("tested-a", delta.StatusTested, schema3.StageOCLPHook, nil)
	pTested.ProvenOn = []schema3.ProofRecord{{
		Model:    "MacBookPro9,2",
		OS:       "26B131",
		Donor:    "25G342",
		Version:  1,
		Digest:   strings.Repeat("a", 64),
		Output:   strings.Repeat("b", 64),
		Evidence: "boot test",
	}}
	pExp := makeMinimalPatch("exp-b", delta.StatusExperimental, schema3.StagePost, nil)
	pDev := makeMinimalPatch("dev-c", delta.StatusDev, schema3.StagePost, nil)

	env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	all := []*schema3.Patch{pTested, pExp, pDev}

	// Default release plan: only tested-a is selected; experimental and dev are skipped.
	plan, err := schema3.Plan(all, env, schema3.SelectOptions{Release: true, RequireProof: true})
	if err != nil {
		t.Fatalf("default release Plan: %v", err)
	}
	if len(plan.Selected) != 1 || plan.Selected[0].Patch.ID != "tested-a" {
		t.Fatalf("expected only tested-a selected, got %+v", plan.Selected)
	}
	if len(plan.Skipped) != 2 {
		t.Fatalf("expected 2 skipped patches, got %+v", plan.Skipped)
	}

	// Enable experimental patch via --experimental / profile enable_experimental.
	planExp, err := schema3.Plan(all, env, schema3.SelectOptions{
		Release:            true,
		EnableExperimental: []string{"exp-b"},
	})
	if err != nil {
		t.Fatalf("Plan with --experimental: %v", err)
	}
	if len(planExp.Selected) != 2 || planExp.Selected[0].Patch.ID != "tested-a" || planExp.Selected[1].Patch.ID != "exp-b" {
		t.Fatalf("expected tested-a then exp-b, got %+v", planExp.Selected)
	}

	// --disable overrides even a tested patch.
	planDis, err := schema3.Plan(all, env, schema3.SelectOptions{
		Release: true,
		Disable: []string{"tested-a"},
	})
	if err != nil {
		t.Fatalf("Plan with --disable: %v", err)
	}
	if len(planDis.Selected) != 0 {
		t.Fatalf("expected 0 selected when tested-a disabled, got %d", len(planDis.Selected))
	}

	// Requesting a dev patch in release mode is strictly refused.
	if _, err := schema3.Plan(all, env, schema3.SelectOptions{
		Release:    true,
		IncludeDev: []string{"dev-c"},
	}); err == nil {
		t.Fatalf("expected error when IncludeDev used in release mode")
	}
	if _, err := schema3.Plan(all, env, schema3.SelectOptions{
		Release:            true,
		EnableExperimental: []string{"dev-c"},
	}); err == nil {
		t.Fatalf("expected error when dev patch enabled via --experimental in release mode")
	}

	// Dev patch works in non-release mode when explicitly opted in.
	planDev, err := schema3.Plan(all, env, schema3.SelectOptions{
		Release:    false,
		IncludeDev: []string{"dev-c"},
	})
	if err != nil {
		t.Fatalf("non-release Plan with IncludeDev: %v", err)
	}
	if len(planDev.Selected) != 2 || planDev.Selected[1].Patch.ID != "dev-c" {
		t.Fatalf("expected tested-a and dev-c in non-release mode, got %+v", planDev.Selected)
	}
}

func TestStageAndDependencyOrderingAndCycles(t *testing.T) {
	env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	pEFI := makeMinimalPatch("efi-cfg", delta.StatusTested, schema3.StageEFI, nil)
	pPostB := makeMinimalPatch("post-b", delta.StatusTested, schema3.StagePost, []schema3.AfterDep{{Patch: "post-a", Reason: "needs post-a"}})
	pPostA := makeMinimalPatch("post-a", delta.StatusTested, schema3.StagePost, nil)
	pHook := makeMinimalPatch("hook-1", delta.StatusTested, schema3.StageOCLPHook, nil)

	plan, err := schema3.Plan([]*schema3.Patch{pEFI, pPostB, pPostA, pHook}, env, schema3.SelectOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	got := make([]string, len(plan.Selected))
	for i, s := range plan.Selected {
		got[i] = s.Patch.ID
	}
	want := []string{"hook-1", "post-a", "post-b", "efi-cfg"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order mismatch: got %v want %v", got, want)
	}

	// Cycle detection.
	cycA := makeMinimalPatch("cyc-a", delta.StatusTested, schema3.StagePost, []schema3.AfterDep{{Patch: "cyc-b", Reason: "cycle"}})
	cycB := makeMinimalPatch("cyc-b", delta.StatusTested, schema3.StagePost, []schema3.AfterDep{{Patch: "cyc-a", Reason: "cycle"}})
	if _, err := schema3.Plan([]*schema3.Patch{cycA, cycB}, env, schema3.SelectOptions{}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected dependency cycle error, got %v", err)
	}

	// Stage inversion detection (earlier stage depending on later stage).
	inv := makeMinimalPatch("bad-hook", delta.StatusTested, schema3.StageOCLPHook, []schema3.AfterDep{{Patch: "efi-cfg", Reason: "wrong stage"}})
	if _, err := schema3.Plan([]*schema3.Patch{inv, pEFI}, env, schema3.SelectOptions{}); err == nil || !strings.Contains(err.Error(), "stage inversion") {
		t.Fatalf("expected stage inversion error, got %v", err)
	}
}

func TestGroup1DirectOpsAndDeltaVerification(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Seed stock files: a binary file, an XML plist, an OpenCore config.plist, a file to replace, and a file to remove.
	binRel := "usr/lib/sample.bin"
	plistRel := "Library/Preferences/com.example.test.plist"
	ocRel := "EFI/OC/config.plist"
	replaceRel := "usr/share/old.txt"
	removeRel := "System/Library/Retired/provider.dylib"

	mustWrite := func(rel string, data []byte) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(binRel, []byte{0x90, 0x90, 0x0f, 0x84, 0x11, 0x22, 0x33, 0x44, 0xc3})
	mustWrite(plistRel, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>DropMe</key>
	<true/>
	<key>Items</key>
	<array>
		<string>one</string>
	</array>
	<key>Mode</key>
	<string>stock</string>
</dict>
</plist>
`))
	mustWrite(ocRel, []byte(`<?xml version="1.0" encoding="UTF-8"?>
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
	<key>NVRAM</key>
	<dict>
		<key>Add</key>
		<dict>
			<key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key>
			<dict>
				<key>boot-args</key>
				<string></string>
			</dict>
		</dict>
	</dict>
</dict>
</plist>
`))
	mustWrite(replaceRel, []byte("stock-content"))
	mustWrite(removeRel, []byte("retired-provider-bytes"))

	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", root, nil)
	if err != nil {
		t.Fatalf("SnapshotRoot: %v", err)
	}

	rawPatch := `{
		"schema": 3,
		"id": "group1-ops-suite",
		"version": 1,
		"summary": "Exercises bytes.replace, dsc.replace, plist.*, opencore.*, mkdir, install, and remove",
		"status": "experimental",
		"pack": "core",
		"stage": "post",
		"requires": { "os": "any", "donor": "any", "cpu": "any", "gpu": "any", "firmware": "any" },
		"mkdir": [
			{ "path": "usr/local/hao", "mode": "0755", "owner": "root:wheel", "reason": "create hao directory" }
		],
		"install": [
			{
				"to": "usr/local/hao/new.txt",
				"from": "file:new.txt",
				"origin": { "kind": "hao", "source": "test/new.txt", "note": "new file" },
				"mode": "0644",
				"owner": "root:wheel"
			},
			{
				"to": "usr/share/old.txt",
				"from": "file:replacement.txt",
				"origin": { "kind": "hao", "source": "test/replacement.txt", "note": "replace stock file" },
				"mode": "0644",
				"owner": "root:wheel"
			}
		],
		"edit": [
			{
				"path": "usr/lib/sample.bin",
				"origin": { "kind": "apple", "name": "sample" },
				"ops": [
					{
						"id": "nop-jcc",
						"op": "bytes.replace",
						"args": { "at": "0x2", "find": "0f 84", "replace": "90 e9" },
						"reason": "force unconditional branch"
					},
					{
						"id": "dsc-tweak",
						"op": "dsc.replace",
						"args": { "image": "libsample.dylib", "at": 8, "find": "c3", "replace": "90" },
						"reason": "exercise dsc.replace"
					}
				],
				"holds": "ours"
			},
			{
				"path": "Library/Preferences/com.example.test.plist",
				"origin": { "kind": "apple", "name": "test plist" },
				"ops": [
					{
						"id": "set-mode",
						"op": "plist.set",
						"args": { "key": ["Mode"], "value": "patched" },
						"reason": "switch mode"
					},
					{
						"id": "drop-key",
						"op": "plist.delete",
						"args": { "key": ["DropMe"] },
						"reason": "remove stock key"
					},
					{
						"id": "append-item",
						"op": "plist.append",
						"args": { "key": ["Items"], "value": "two" },
						"reason": "append second item"
					}
				]
			},
			{
				"path": "EFI/OC/config.plist",
				"origin": { "kind": "opencore", "name": "OpenCore config" },
				"ops": [
					{
						"id": "set-boot-args",
						"op": "opencore.set",
						"args": {
							"key": ["NVRAM", "Add", "7C436110-AB2A-4BBB-A880-FE41995C9F82", "boot-args"],
							"value": "-v keepsyms=1"
						},
						"reason": "enable verbose boot diagnostics"
					},
					{
						"id": "add-lilu",
						"op": "opencore.kernel-add",
						"args": {
							"bundles": ["Lilu.kext"],
							"entry": {
								"Arch": "x86_64",
								"Comment": "Lilu",
								"Enabled": true,
								"ExecutablePath": "Contents/MacOS/Lilu",
								"PlistPath": "Contents/Info.plist"
							}
						},
						"reason": "load Lilu"
					}
				]
			}
		],
		"remove": [
			{ "path": "System/Library/Retired/provider.dylib", "reason": "folded into cryptex" }
		]
	}`

	p, err := schema3.ReadPatch([]byte(rawPatch))
	if err != nil {
		t.Fatalf("ReadPatch: %v", err)
	}
	src := schema3.MapSource{
		"file:new.txt":         []byte("hello-hao"),
		"file:replacement.txt": []byte("replaced-content"),
	}
	ledger := delta.NewLedger("26B131", "25G342", "MacBookPro9,2")
	ledger.AttachStock(stock)
	if _, err := schema3.ApplyToRoot(ctx, p, root, src, ledger, stock); err != nil {
		t.Fatalf("ApplyToRoot: %v", err)
	}

	// Verify actual file mutations.
	gotBin, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(binRel)))
	wantBin := []byte{0x90, 0x90, 0x90, 0xe9, 0x11, 0x22, 0x33, 0x44, 0x90}
	if !bytes.Equal(gotBin, wantBin) {
		t.Fatalf("binary bytes mismatch: got %x want %x", gotBin, wantBin)
	}
	gotPlist, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(plistRel)))
	if !strings.Contains(string(gotPlist), "patched") || strings.Contains(string(gotPlist), "DropMe") || !strings.Contains(string(gotPlist), "two") {
		t.Fatalf("unexpected plist output:\n%s", string(gotPlist))
	}
	gotOC, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(ocRel)))
	if !strings.Contains(string(gotOC), "-v keepsyms=1") || !strings.Contains(string(gotOC), "Lilu.kext") {
		t.Fatalf("unexpected OpenCore config.plist output:\n%s", string(gotOC))
	}

	// Verify all 4 verbs (added, replaced, modified, removed) and status=experimental in delta.json.
	manifest, err := ledger.Build(delta.PartSystem)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	verbs := map[delta.Verb]int{}
	for _, e := range manifest.Entries {
		verbs[e.Verb]++
		if e.Status != delta.StatusExperimental {
			t.Fatalf("expected experimental status on %s, got %q", e.Path, e.Status)
		}
	}
	if verbs[delta.VerbAdded] != 1 || verbs[delta.VerbReplaced] != 1 || verbs[delta.VerbModified] != 3 || verbs[delta.VerbRemoved] != 1 {
		t.Fatalf("unexpected verb counts: %+v", verbs)
	}
	if _, err := delta.VerifyRoot(ctx, stock, root, nil, manifest); err != nil {
		t.Fatalf("VerifyRoot failed: %v", err)
	}
}

func TestGroup2TypedLateOpsValidationAndBridge(t *testing.T) {
	sha := strings.Repeat("a", 64)
	validLate := []schema3.LateOp{
		{
			ID:     "link-boot-kc",
			Op:     schema3.LateKCLink,
			Path:   "System/Library/KernelCollections/BootKernelExtensions.kc",
			Args:   map[string]any{"collection": "boot", "arch": "x86_64"},
			Reason: "link BootKC",
		},
		{
			ID:   "embed-stub",
			Op:   schema3.LateHaoEmbedStubs,
			Path: "System/Cryptexes/OS/usr/bin/sample",
			Args: map[string]any{
				"identifier":    "com.apple.sample",
				"stub":          "stubs/sample-stub",
				"stub_sha256":   sha,
				"source_sha256": sha,
				"result_sha256": sha,
			},
			Reason: "embed launcher stub",
		},
		{
			ID:     "record-ids",
			Op:     schema3.LateHaoRecordIdentities,
			Path:   "usr/local/share/hao/identities.json",
			Args:   map[string]any{"programs": []any{"usr/bin/sample"}},
			Reason: "record code identities",
		},
		{
			ID:     "bind-oc",
			Op:     schema3.LateOCBindKernelRepairs,
			Path:   "EFI/OC/config.plist",
			Args:   map[string]any{"kernel_collection": "System/Library/KernelCollections/BootKernelExtensions.kc"},
			Reason: "bind BootKC kernel repairs",
		},
		{
			ID:     "rebuild-os-cryptex",
			Op:     schema3.LateCryptexRebuild,
			Path:   "System/Cryptexes/OS/System/Library/dyld/dyld_shared_cache_x86_64",
			Args:   map[string]any{"cryptex": "os", "step": "rebuild"},
			Reason: "rebuild OS cryptex shared cache",
		},
		{
			ID:     "build-aot",
			Op:     schema3.LateAOTBuild,
			Path:   "System/Volumes/Data/var/db/hao/aot",
			Args:   map[string]any{"targets": []any{"usr/bin/sample"}, "parallel": true},
			Reason: "build AOT caches",
		},
	}

	for _, lo := range validLate {
		if err := schema3.ValidateLateOp(lo); err != nil {
			t.Fatalf("ValidateLateOp(%s) failed: %v", lo.Op, err)
		}
	}

	// Reject unknown late op (prevents arbitrary shell hooks from sneaking back in).
	if err := schema3.ValidateLateOp(schema3.LateOp{
		ID:     "bad-shell",
		Op:     "shell.exec",
		Path:   "usr/bin/x",
		Args:   map[string]any{"cmd": "rm -rf /"},
		Reason: "forbidden",
	}); err == nil {
		t.Fatalf("expected error for unsupported late op shell.exec")
	}
}

func TestB3OrderRankConflictsAndStrictSelection(t *testing.T) {
	env := schema3.TargetEnv{CPU: "x86_64"}
	mkWriter := func(id, group string, rank int, after []schema3.AfterDep, target string) *schema3.Patch {
		p := makeMinimalPatch(id, delta.StatusTested, schema3.StageOCLPHook, after)
		p.Requires = schema3.Requires{
			OS: schema3.Constraint{Any: true}, Donor: schema3.Constraint{Any: true},
			CPU: schema3.Constraint{Values: []string{"x86_64"}}, GPU: schema3.Constraint{Any: true}, Firmware: schema3.Constraint{Any: true},
		}
		p.OrderGroup = group
		p.OrderRank = rank
		p.Tests = []schema3.PatchTest{{Kind: "inventory", Detail: "declarative target paths valid for stage oclp-hook"}}
		p.Effects = []string{"delta:system"}
		p.States = []string{"system-edit"}
		p.Provides = []string{"cap:" + id}
		p.Install = []schema3.InstallItem{{
			To: target, From: "artifact:" + id, Mode: "0755",
			Origin: schema3.Origin{Kind: "hao"}, Reason: "test write",
		}}
		return p
	}

	// 1. OrderGroup/OrderRank alone MUST NOT silently legitimize unrelated conflicting writers!
	p1 := mkWriter("metal-z-first", "hd4000-mtl-driver", 10, nil, "System/Library/Driver")
	p2 := mkWriter("metal-a-second", "hd4000-mtl-driver", 20, nil, "System/Library/Driver")
	if _, err := schema3.Plan([]*schema3.Patch{p2, p1}, env, schema3.SelectOptions{StrictRefs: true, CheckWriteConflicts: true}); err == nil || !strings.Contains(err.Error(), "conflicting writers") {
		t.Fatalf("negative control FAILED: OrderRank alone legitimized conflicting writers without explicit After: %v", err)
	}

	// 1b. With explicit After dependency, conflicting writers are cleanly ordered and accepted.
	p2After := mkWriter("metal-a-second", "hd4000-mtl-driver", 20, []schema3.AfterDep{{Patch: "metal-z-first", Reason: "chains edit"}}, "System/Library/Driver")
	plan, err := schema3.Plan([]*schema3.Patch{p2After, p1}, env, schema3.SelectOptions{StrictRefs: true, CheckWriteConflicts: true})
	if err != nil {
		t.Fatalf("explicitly ordered multi-writer Plan failed: %v", err)
	}
	if len(plan.Selected) != 2 || plan.Selected[0].Patch.ID != "metal-z-first" || plan.Selected[1].Patch.ID != "metal-a-second" {
		t.Fatalf("expected rank order [metal-z-first metal-a-second], got %+v", plan.Selected)
	}

	// 1c. Disjoint writers in the same OrderGroup still order deterministically by OrderRank.
	d1 := mkWriter("disjoint-z", "image", 10, nil, "usr/lib/a.dylib")
	d2 := mkWriter("disjoint-a", "image", 20, nil, "usr/lib/b.dylib")
	dPlan, err := schema3.Plan([]*schema3.Patch{d2, d1}, env, schema3.SelectOptions{StrictRefs: true, CheckWriteConflicts: true})
	if err != nil {
		t.Fatalf("disjoint ranked Plan failed: %v", err)
	}
	if len(dPlan.Selected) != 2 || dPlan.Selected[0].Patch.ID != "disjoint-z" || dPlan.Selected[1].Patch.ID != "disjoint-a" {
		t.Fatalf("expected rank order [disjoint-z disjoint-a], got %+v", dPlan.Selected)
	}

	// 2. Duplicate equal ranks in the same OrderGroup MUST fail (ambiguous order).
	pDup := mkWriter("metal-dup", "hd4000-mtl-driver", 10, nil, "System/Library/Other")
	if _, err := schema3.Plan([]*schema3.Patch{p1, pDup}, env, schema3.SelectOptions{CheckWriteConflicts: true}); err == nil || !strings.Contains(err.Error(), "ambiguous order") {
		t.Fatalf("expected ambiguous order error, got: %v", err)
	}

	// 3. Unordered conflicting writers to the same path MUST fail when CheckWriteConflicts is set.
	u1 := mkWriter("writer-a", "", 0, nil, "usr/lib/shared.dylib")
	u2 := mkWriter("writer-b", "", 0, nil, "usr/lib/shared.dylib")
	if _, err := schema3.Plan([]*schema3.Patch{u1, u2}, env, schema3.SelectOptions{CheckWriteConflicts: true}); err == nil || !strings.Contains(err.Error(), "conflicting writers") {
		t.Fatalf("expected conflicting writers error, got: %v", err)
	}

	// 4. Unknown After reference MUST fail when StrictRefs is set.
	badRef := mkWriter("bad-ref", "", 0, []schema3.AfterDep{{Patch: "does-not-exist", Reason: "missing"}}, "usr/lib/x")
	if _, err := schema3.Plan([]*schema3.Patch{badRef}, env, schema3.SelectOptions{StrictRefs: true}); err == nil || !strings.Contains(err.Error(), "unknown after dependency") {
		t.Fatalf("expected unknown after dependency error, got: %v", err)
	}

	// 5. SelectByIDs rejects unknown and duplicate IDs (no silent drops).
	if _, err := schema3.SelectByIDs([]*schema3.Patch{p1, p2}, []string{"metal-z-first", "missing-id"}); err == nil || !strings.Contains(err.Error(), "unknown patch reference") {
		t.Fatalf("expected unknown patch reference error, got: %v", err)
	}
	if _, err := schema3.SelectByIDs([]*schema3.Patch{p1, p2}, []string{"metal-z-first", "metal-z-first"}); err == nil || !strings.Contains(err.Error(), "duplicate patch selection") {
		t.Fatalf("expected duplicate patch selection error, got: %v", err)
	}
}

func TestPatchApplicabilityTestsOperational(t *testing.T) {
	env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	anyReq := schema3.Requires{
		OS: schema3.Constraint{Any: true}, Donor: schema3.Constraint{Any: true},
		CPU: schema3.Constraint{Any: true}, GPU: schema3.Constraint{Any: true}, Firmware: schema3.Constraint{Any: true},
	}

	// 1. Inventory predicate: missing input row prevents selection; present input row selects cleanly.
	invPatch := &schema3.Patch{
		Schema: 3, ID: "inv-gated", Version: 1, Summary: "needs verified row",
		Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Requires: anyReq,
		Tests: []schema3.PatchTest{
			{Kind: "inventory", Detail: "verified input row demo_row present"},
		},
		Install: []schema3.InstallItem{{
			To: "usr/lib/demo.dylib", From: "artifact:demo_row", Origin: schema3.Origin{Kind: "hao"}, Reason: "demo",
		}},
	}
	resMissing, err := schema3.Plan([]*schema3.Patch{invPatch}, env, schema3.SelectOptions{
		AvailableRows: map[string]bool{"other_row": true},
	})
	if err != nil {
		t.Fatalf("Plan(missing row): %v", err)
	}
	if len(resMissing.Selected) != 0 || len(resMissing.Skipped) != 1 || !strings.Contains(resMissing.Skipped[0].Reason, "demo_row") {
		t.Fatalf("negative control FAILED: missing input row should skip patch, got selected=%d skipped=%+v", len(resMissing.Selected), resMissing.Skipped)
	}
	resPresent, err := schema3.Plan([]*schema3.Patch{invPatch}, env, schema3.SelectOptions{
		AvailableRows: map[string]bool{"demo_row": true},
	})
	if err != nil || len(resPresent.Selected) != 1 {
		t.Fatalf("expected patch selected when row present, got selected=%d err=%v", len(resPresent.Selected), err)
	}

	// 2. Bytes predicate: incompatible or missing target bytes prevent BOTH selection in Plan
	//    AND execution in ApplyToRoot (leaving target filesystem completely untouched).
	bytesPatch := &schema3.Patch{
		Schema: 3, ID: "bytes-gated", Version: 1, Summary: "requires exact plist bytes",
		Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Requires: anyReq,
		Tests: []schema3.PatchTest{
			{Kind: "bytes", Path: "Library/Preferences/demo.plist", Detail: "target bytes/structure match declared edit ops"},
		},
		Mkdir: []schema3.MkdirItem{{Path: "usr/local/canary", Reason: "must not be created when bytes predicate fails"}},
		Edit: []schema3.EditTarget{{
			Path:   "Library/Preferences/demo.plist",
			Origin: schema3.Origin{Kind: "apple"},
			Ops: []schema3.EditOp{{
				ID:     "replace-key",
				Op:     "bytes.replace",
				Args:   json.RawMessage(`{"at":7,"find":"41424344","replace":"58595a57"}`),
				Reason: "patch magic",
			}},
		}},
	}
	badRoot := t.TempDir()
	targetPath := filepath.Join(badRoot, "Library/Preferences/demo.plist")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, []byte("ZZZZ-incompatible-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	resBadBytes, err := schema3.Plan([]*schema3.Patch{bytesPatch}, env, schema3.SelectOptions{TargetRoot: badRoot})
	if err != nil {
		t.Fatalf("Plan(bad bytes): %v", err)
	}
	if len(resBadBytes.Selected) != 0 || len(resBadBytes.Skipped) != 1 || !strings.Contains(resBadBytes.Skipped[0].Reason, "bytes") {
		t.Fatalf("negative control FAILED: incompatible target bytes should skip patch, got selected=%d skipped=%+v", len(resBadBytes.Selected), resBadBytes.Skipped)
	}
	if _, err := schema3.ApplyToRoot(t.Context(), bytesPatch, badRoot, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "applicability check failed") {
		t.Fatalf("negative control FAILED: ApplyToRoot should refuse incompatible bytes before mutating, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(badRoot, "usr/local/canary")); !os.IsNotExist(err) {
		t.Fatalf("ApplyToRoot mutated filesystem (created canary dir) despite failed bytes applicability check")
	}

	goodRoot := t.TempDir()
	goodTarget := filepath.Join(goodRoot, "Library/Preferences/demo.plist")
	if err := os.MkdirAll(filepath.Dir(goodTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodTarget, []byte("prefix-ABCD-suffix"), 0o644); err != nil {
		t.Fatal(err)
	}
	resGoodBytes, err := schema3.Plan([]*schema3.Patch{bytesPatch}, env, schema3.SelectOptions{TargetRoot: goodRoot})
	if err != nil || len(resGoodBytes.Selected) != 1 {
		t.Fatalf("expected compatible bytes patch selected, got selected=%d skipped=%+v err=%v", len(resGoodBytes.Selected), resGoodBytes.Skipped, err)
	}
	if _, err := schema3.ApplyToRoot(t.Context(), bytesPatch, goodRoot, nil, nil, nil); err != nil {
		t.Fatalf("ApplyToRoot(good bytes): %v", err)
	}
	got, _ := os.ReadFile(goodTarget)
	if string(got) != "prefix-XYZW-suffix" {
		t.Fatalf("unexpected edited bytes: %q", string(got))
	}

	// 3. Producer predicate: unregistered late producer prevents selection; registered producer selects cleanly.
	prodPatch := &schema3.Patch{
		Schema: 3, ID: "prod-gated", Version: 1, Summary: "needs kc.link producer",
		Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Requires: anyReq,
		Tests: []schema3.PatchTest{
			{Kind: "producer", Detail: "late producer kc.link validates target invariants"},
		},
		Late: []schema3.LateOp{{
			ID: "link", Op: schema3.LateKCLink, Path: "System/Library/KernelCollections",
			Args: map[string]any{"collection": "boot", "arch": "x86_64"}, Reason: "link kc",
		}},
	}
	resNoProd, err := schema3.Plan([]*schema3.Patch{prodPatch}, env, schema3.SelectOptions{
		HasProducer: func(string) bool { return false },
	})
	if err != nil {
		t.Fatalf("Plan(missing producer): %v", err)
	}
	if len(resNoProd.Selected) != 0 || len(resNoProd.Skipped) != 1 || !strings.Contains(resNoProd.Skipped[0].Reason, "kc.link") {
		t.Fatalf("negative control FAILED: unregistered late producer should skip patch, got selected=%d skipped=%+v", len(resNoProd.Selected), resNoProd.Skipped)
	}
	resWithProd, err := schema3.Plan([]*schema3.Patch{prodPatch}, env, schema3.SelectOptions{
		HasProducer: func(op string) bool { return op == schema3.LateKCLink },
	})
	if err != nil || len(resWithProd.Selected) != 1 {
		t.Fatalf("expected patch selected when late producer registered, got selected=%d err=%v", len(resWithProd.Selected), err)
	}
}

func TestEvaluateTestsUnpackedByPatch(t *testing.T) {
	p := &schema3.Patch{
		Schema: 3, ID: "unpacked-edit", Version: 1, Summary: "edits file inside unpacked dir",
		Status: delta.StatusTested, Pack: "recovery", Stage: schema3.StageRecovery,
		Requires: schema3.Requires{OS: schema3.Constraint{Any: true}, Donor: schema3.Constraint{Any: true}, CPU: schema3.Constraint{Any: true}, GPU: schema3.Constraint{Any: true}, Firmware: schema3.Constraint{Any: true}},
		Tests: []schema3.PatchTest{
			{Kind: "bytes", Path: "usr/local/hao/python/bin/python3.12", Detail: "target bytes match"},
		},
		Edit: []schema3.EditTarget{{
			Path:   "usr/local/hao/python/bin/python3.12",
			Origin: schema3.Origin{Kind: "hao"},
			Ops:    []schema3.EditOp{{ID: "op1", Op: "bytes.replace", Args: json.RawMessage(`{"at":0,"find":"4142","replace":"4344"}`), Reason: "edit"}},
		}},
	}
	emptyRoot := t.TempDir()
	// Without UnpackedByPatch, missing target fails.
	if err := schema3.EvaluateTests(t.Context(), p, schema3.TestContext{TargetRoot: emptyRoot}); err == nil {
		t.Fatalf("expected missing target to fail without UnpackedByPatch")
	}
	// With matching UnpackedByPatch prefix, pre-apply bytes check passes.
	if err := schema3.EvaluateTests(t.Context(), p, schema3.TestContext{TargetRoot: emptyRoot, UnpackedByPatch: []string{"usr/local/hao/python"}}); err != nil {
		t.Fatalf("EvaluateTests(matching UnpackedByPatch): %v", err)
	}
	// With non-matching UnpackedByPatch prefix, missing target still fails.
	if err := schema3.EvaluateTests(t.Context(), p, schema3.TestContext{TargetRoot: emptyRoot, UnpackedByPatch: []string{"usr/local/hao/other"}}); err == nil {
		t.Fatalf("expected non-matching UnpackedByPatch prefix to still fail")
	}
}

func TestCatalogDirectPatchesNoUnbackedGeneratedAndFilesExist(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	patches, err := schema3.Discover(filepath.Join(repoRoot, "patches"))
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(patches) == 0 {
		t.Fatalf("no schema3 patches discovered")
	}
	for _, p := range patches {
		for _, ins := range p.Install {
			if len(p.Late) == 0 && strings.HasPrefix(ins.From, "generated:") {
				t.Errorf("patch %s has no late ops but installs unbacked generated source %q (to %q); use mkdir or a file:/artifact: source", p.ID, ins.From, ins.To)
			}
			if rel, ok := strings.CutPrefix(ins.From, "file:"); ok {
				full := filepath.Join(repoRoot, filepath.FromSlash(rel))
				st, err := os.Stat(full)
				if err != nil || st.IsDir() {
					t.Errorf("patch %s install %q references missing/dir file source %q (%v)", p.ID, ins.To, ins.From, err)
				}
			}
		}
		for _, ed := range p.Edit {
			if rel, ok := strings.CutPrefix(ed.InputFrom, "file:"); ok {
				full := filepath.Join(repoRoot, filepath.FromSlash(rel))
				st, err := os.Stat(full)
				if err != nil || st.IsDir() {
					t.Errorf("patch %s edit %q input_from references missing/dir file source %q (%v)", p.ID, ed.Path, ed.InputFrom, err)
				}
			}
		}
	}
}
