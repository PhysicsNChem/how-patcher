package assemble

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/delta"
	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/schema3"
)

func checkpointFixture(t *testing.T, volume, target string, stock *delta.StockManifest, src schema3.MapSource) *assembler {
	t.Helper()
	return &assembler{
		build: &Build{Schema3Source: src, StockManifests: map[delta.Part]*delta.StockManifest{stock.Part: stock}},
		cmd:   &commands{say: func(string) {}}, work: t.TempDir(),
		mounts: map[string]string{volume: target},
		deltas: delta.NewLedger("26B131", "25G342", "MacBookPro9,2"),
	}
}

func TestAssemblerOpenCoreCheckpoint(t *testing.T) {
	ctx := context.Background()
	repoRoot := filepath.Join("..", "..")

	ocBase, err := schema3.LoadFile(filepath.Join(repoRoot, "patches", "efi", "opencore-base.patch.json"))
	if err != nil {
		t.Fatalf("load opencore-base: %v", err)
	}
	haoOC, err := schema3.LoadFile(filepath.Join(repoRoot, "patches", "efi", "hao-opencore.patch.json"))
	if err != nil {
		t.Fatalf("load hao-opencore: %v", err)
	}

	env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	plan, err := schema3.Plan([]*schema3.Patch{haoOC, ocBase}, env, schema3.SelectOptions{Release: true})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	espRoot := t.TempDir()
	stock, err := delta.SnapshotRoot(ctx, delta.PartEFI, "26B131", espRoot, nil)
	if err != nil {
		t.Fatalf("SnapshotRoot: %v", err)
	}

	baseConfig := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Kernel</key><dict><key>Add</key><array>
		<dict><key>BundlePath</key><string>RSRHelper.kext</string><key>Enabled</key><true/></dict>
		<dict><key>BundlePath</key><string>KDKlessWorkaround.kext</string><key>Enabled</key><true/></dict>
		<dict><key>BundlePath</key><string>CatalinaIntelI210Ethernet.kext</string><key>Enabled</key><true/></dict>
	</array><key>Patch</key><array/></dict>
	<key>Misc</key><dict><key>Debug</key><dict><key>AppleDebug</key><true/><key>Target</key><integer>3</integer></dict></dict>
	<key>NVRAM</key><dict>
		<key>Add</key><dict><key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key><dict><key>boot-args</key><string></string></dict></dict>
		<key>Delete</key><dict><key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key><array/></dict>
	</dict>
</dict>
</plist>
`
	src := schema3.MapSource{
		"opencore:X64/EFI/BOOT/BOOTx64.efi":                      []byte("bootx64"),
		"opencore:X64/EFI/OC/OpenCore.efi":                       []byte("opencore"),
		"opencore:X64/EFI/OC/Drivers/OpenRuntime.efi":            []byte("openruntime"),
		"opencore:X64/EFI/OC/Drivers/OpenHfsPlus.efi":            []byte("openhfsplus"),
		"opencore:base/config.plist":                             []byte(baseConfig),
		"generated:hao-opencore/EFI/OC/Kexts/IntelCommpage.kext": []byte("ic-kext"),
		"artifact:hao_runtime":                                   []byte("haoexec-kext"),
	}

	a := checkpointFixture(t, "esp", espRoot, stock, src)
	if len(plan.Selected) != 2 {
		t.Fatalf("expected 2 EFI patches, got %d", len(plan.Selected))
	}
	var late []string
	for _, entry := range plan.Selected {
		must(t, a.applySchema3Patch(ctx, nil, entry.Patch))
		for _, op := range entry.Patch.Late {
			late = append(late, op.Op)
		}
	}
	if strings.Join(late, ",") != "oc.bind-kernel-repairs,hao.stamp" {
		t.Fatalf("unexpected late operations: %v", late)
	}
	must(t, a.verifyStageCheckpoint(ctx, "esp", delta.PartEFI))
	gotCfg, err := os.ReadFile(filepath.Join(espRoot, "EFI", "OC", "config.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotCfg), "HaoExec.kext") {
		t.Fatalf("expected HaoExec.kext in applied config.plist:\n%s", string(gotCfg))
	}
}

func TestAssemblerSchema3DirectRecipesAndPosts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sysDir := filepath.Join(dir, "mnt/system")
	dataDir := filepath.Join(dir, "mnt/data")
	espDir := filepath.Join(dir, "mnt/esp")
	for _, d := range []string{sysDir, dataDir, espDir} {
		must(t, os.MkdirAll(d, 0o755))
	}
	must(t, os.MkdirAll(filepath.Join(sysDir, "System/Library"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, "System/Library/Keep.dylib"), []byte("stock"), 0o644))

	sysStock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysDir, delta.DefaultIgnorePrefixes)
	must(t, err)
	espStock, err := delta.SnapshotRoot(ctx, delta.PartEFI, "26B131", espDir, delta.DefaultIgnorePrefixes)
	must(t, err)

	anyReq := schema3.Requires{
		OS:       schema3.Constraint{Any: true},
		Donor:    schema3.Constraint{Any: true},
		CPU:      schema3.Constraint{Any: true},
		GPU:      schema3.Constraint{Any: true},
		Firmware: schema3.Constraint{Any: true},
	}
	plan, err := schema3.Plan([]*schema3.Patch{
		{
			Schema: schema3.SchemaVersion, ID: "sys-shim", Version: 1, Summary: "install system shim",
			Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Part: delta.PartSystem, Requires: anyReq,
			Install: []schema3.InstallItem{{
				To: "usr/lib/libshim.dylib", From: "artifact:shim", Mode: "0755",
				Origin: schema3.Origin{Kind: "hao", Name: "shim"}, Reason: "test shim",
			}},
		},
		{
			Schema: schema3.SchemaVersion, ID: "efi-boot", Version: 1, Summary: "install efi file",
			Status: delta.StatusTested, Pack: "base", Stage: schema3.StageEFI, Part: delta.PartEFI, Requires: anyReq,
			Install: []schema3.InstallItem{{
				To: "EFI/BOOT/BOOTx64.efi", From: "opencore:BOOTx64.efi", Mode: "0644",
				Origin: schema3.Origin{Kind: "opencore", Name: "boot"}, Reason: "test boot",
			}},
		},
	}, schema3.TargetEnv{OS: "26B131", Donor: "25G342"}, schema3.SelectOptions{})
	must(t, err)
	planFile := filepath.Join(dir, "schema3-plan.json")
	must(t, schema3.WritePlanFile(planFile, plan))

	c := fixtureConfig(t, dir).
		with("hooks", []any{}).
		with("posts", []any{}).
		with("schema3", pyjson.New().Set("plan", planFile))

	b := &Build{
		Config:   c,
		Runner:   &imageFake{},
		CheckKit: Unchecked("schema3 test"),
		VolGroup: "/staged/volgroup",
		Schema3Source: schema3.MapSource{
			"artifact:shim":        []byte("shim-bytes"),
			"opencore:BOOTx64.efi": []byte("boot-bytes"),
		},
		StockManifests: map[delta.Part]*delta.StockManifest{
			delta.PartSystem: sysStock,
			delta.PartEFI:    espStock,
		},
	}
	a, _, err := b.prepare()
	must(t, err)
	a.mounts["system"] = sysDir
	a.mounts["data"] = dataDir
	a.mounts["esp"] = espDir
	a.mounted = []string{"system", "data", "esp"}
	must(t, os.MkdirAll(a.work, 0o755))
	a.cmd = &commands{runner: b.Runner, work: a.work, now: b.now, say: func(string) {}}

	// Execute recipes stage (direct schema3 apply + Zero Unexplained Diffs checkpoint).
	must(t, inStep(t, func(ctx context.Context, _ *work.Report) error {
		a.run = &jobs.Run{}
		if err := a.applySchema3Patch(ctx, nil, a.schema3Patch("sys-shim")); err != nil {
			return err
		}
		if err := a.verifyStageCheckpoint(ctx, "system", delta.PartSystem); err != nil {
			return err
		}
		if err := a.applySchema3Patch(ctx, nil, a.schema3Patch("efi-boot")); err != nil {
			return err
		}
		return a.verifyStageCheckpoint(ctx, "esp", delta.PartEFI)
	}))

	// Verify both delta files were written cleanly to work/deltas/.
	sysDelta, err := delta.ReadFile(filepath.Join(a.work, "deltas", "system.delta.json"))
	must(t, err)
	if len(sysDelta.Entries) != 1 || sysDelta.Entries[0].Path != "usr/lib/libshim.dylib" {
		t.Fatalf("unexpected system delta: %+v", sysDelta.Entries)
	}
	efiDelta, err := delta.ReadFile(filepath.Join(a.work, "deltas", "efi.delta.json"))
	must(t, err)
	if len(efiDelta.Entries) != 1 || efiDelta.Entries[0].Path != "EFI/BOOT/BOOTx64.efi" {
		t.Fatalf("unexpected efi delta: %+v", efiDelta.Entries)
	}
}

type fnRunner func(context.Context, Call) ([]byte, error)

func (f fnRunner) Run(ctx context.Context, c Call) ([]byte, error) { return f(ctx, c) }

var testKernelLinkHook func(producer.KernelLinkSettings, string)

func TestKernelLinkCoalescing(t *testing.T) {
	ctx := context.Background()
	var calls []string
	testKernelLinkHook = func(ks producer.KernelLinkSettings, recipe string) {
		if ks.Group == "" {
			t.Errorf("OpKernelLink missing Preboot group")
		}
		calls = append(calls, recipe)
	}
	t.Cleanup(func() { testKernelLinkHook = nil })

	makeAssembler := func(patches []*schema3.Patch, items []item) *assembler {
		byID := map[string]*schema3.Patch{}
		for _, p := range patches {
			byID[p.ID] = p
		}
		sysDir := t.TempDir()
		preDir := t.TempDir()
		runner := fnRunner(func(_ context.Context, c Call) ([]byte, error) {
			if len(c.Argv) >= 2 && c.Argv[0] == "diskutil" && c.Argv[1] == "info" {
				target := c.Argv[len(c.Argv)-1]
				if target == "disk9s1" || target == sysDir {
					return coreplist.Encode(map[string]any{"MountPoint": sysDir, "DeviceIdentifier": "disk9s1", "VolumeUUID": "sys-u"}), nil
				}
				return coreplist.Encode(map[string]any{"MountPoint": preDir, "DeviceIdentifier": "disk9s2", "VolumeUUID": "pre-u"}), nil
			}
			return nil, nil
		})
		return &assembler{
			build: &Build{
				Runner: runner,
				enter:  func(mount, _ string) (*os.Root, error) { return os.OpenRoot(mount) },
			},
			config:      &Config{},
			cmd:         &commands{runner: runner, now: time.Now, say: func(string) {}},
			work:        t.TempDir(),
			group:       "test-group",
			mounts:      map[string]string{"system": sysDir, "preboot": preDir},
			roots:       map[string]*os.Root{},
			devices:     map[string]string{"system": "disk9s1", "preboot": "disk9s2"},
			uuids:       map[string]string{"system": "sys-u", "preboot": "pre-u"},
			items:       map[string][]item{"recipes": items},
			schema3ByID: byID,
		}
	}

	// Case 1: single patch declaring TWO kc.link late ops (boot-kc + system-kc) runs OpKernelLink ONCE.
	calls = nil
	pSingle := &schema3.Patch{
		ID: "custom-kernel-patch",
		Late: []schema3.LateOp{
			{ID: "boot-kc", Op: schema3.LateKCLink, Path: "System/Library/KernelCollections/BootKernelExtensions.kc"},
			{ID: "system-kc", Op: schema3.LateKCLink, Path: "System/Library/KernelCollections/SystemKernelExtensions.kc"},
		},
	}
	mkFolder := func(id string) string {
		d := filepath.Join(t.TempDir(), id)
		must(t, os.MkdirAll(d, 0o755))
		return d
	}
	itSingle := item{step: "recipe custom-kernel-patch", recipe: pSingle.ID, kind: "schema3-late", folder: mkFolder(pSingle.ID)}
	a1 := makeAssembler([]*schema3.Patch{pSingle}, []item{itSingle})
	must(t, a1.dispatchSchema3Late(ctx, nil, itSingle, nil))
	if len(calls) != 1 || calls[0] != "custom-kernel-patch" {
		t.Fatalf("Case 1 (two kc.link ops in one patch): got calls=%v, want [custom-kernel-patch]", calls)
	}

	// Case 2: two separate kext patches in recipes both declaring kc.link coalesce into ONE OpKernelLink call on the final patch.
	calls = nil
	pA := &schema3.Patch{
		ID:   "kext-pack-a",
		Late: []schema3.LateOp{{ID: "link-a", Op: schema3.LateKCLink}},
	}
	pB := &schema3.Patch{
		ID:   "kext-pack-b",
		Late: []schema3.LateOp{{ID: "link-b", Op: schema3.LateKCLink}},
	}
	itA := item{step: "recipe kext-pack-a", recipe: pA.ID, kind: "schema3-late", folder: mkFolder(pA.ID)}
	itB := item{step: "recipe kext-pack-b", recipe: pB.ID, kind: "schema3-late", folder: mkFolder(pB.ID)}
	a2 := makeAssembler([]*schema3.Patch{pA, pB}, []item{itA, itB})
	must(t, a2.dispatchSchema3Late(ctx, nil, itA, nil))
	must(t, a2.dispatchSchema3Late(ctx, nil, itB, nil))
	if len(calls) != 1 || calls[0] != "kext-pack-b" {
		t.Fatalf("Case 2 (two patches declaring kc.link): got calls=%v, want [kext-pack-b]", calls)
	}
}

func TestFilterDirectUserspacePatchFiltersTests(t *testing.T) {
	p, err := schema3.LoadFile(filepath.Join("..", "..", "patches", "system", "golden-gate-userspace.patch.json"))
	must(t, err)
	direct, artifacts := filterDirectUserspacePatch(p, "/tmp/inputs")
	if len(direct.Late) != 0 {
		t.Fatalf("expected direct.Late cleared, got %d", len(direct.Late))
	}
	if len(direct.Edit) == 0 || len(artifacts) == 0 {
		t.Fatalf("expected direct edits and artifacts, got edits=%d artifacts=%d", len(direct.Edit), len(artifacts))
	}
	// Filtered patch must satisfy EvaluateTests with zero DSC/producer mismatches.
	if err := schema3.EvaluateTests(t.Context(), &direct, schema3.TestContext{}); err != nil {
		t.Fatalf("EvaluateTests(filtered userspace patch) failed: %v", err)
	}
	// Direct bytes tests must still be retained and fail against an empty/incompatible target root.
	badRoot := t.TempDir()
	if err := schema3.EvaluateTests(t.Context(), &direct, schema3.TestContext{TargetRoot: badRoot}); err == nil {
		t.Fatalf("negative control FAILED: filtered userspace patch must still enforce direct bytes tests on TargetRoot")
	}
}

func TestPreflightSchema3CatchesUnresolvableSourcesAndAOTDigest(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "good.plist"), []byte("ok"), 0o644))
	artFile := filepath.Join(t.TempDir(), "key.pem")
	must(t, os.WriteFile(artFile, []byte("secret"), 0o600))

	// Negative control: unresolvable generated: and missing file: sources are both reported in one pass.
	badPatch := &schema3.Patch{
		Schema: 3, ID: "dev-access-bad", Version: 1, Summary: "bad generated dir install",
		Status: delta.StatusDev, Pack: "dev", Stage: schema3.StagePost,
		Requires: schema3.Requires{
			OS: schema3.Constraint{Any: true}, Donor: schema3.Constraint{Any: true},
			CPU: schema3.Constraint{Any: true}, GPU: schema3.Constraint{Any: true}, Firmware: schema3.Constraint{Any: true},
		},
		Install: []schema3.InstallItem{
			{To: "private/var/root/.testssh", From: "generated:dev-access/private/var/root/.testssh", Origin: schema3.Origin{Kind: "hao"}},
			{To: "Library/LaunchDaemons/missing.plist", From: "file:missing.plist", Origin: schema3.Origin{Kind: "hao"}},
		},
	}
	aBad := &assembler{
		config: &Config{
			Schema3: &Schema3Config{
				RepoRoot:  repoDir,
				Artifacts: map[string]string{"test_host_key": artFile},
			},
		},
		items:       map[string][]item{"posts": {{step: "schema3 dev-access-bad", recipe: "dev-access-bad", kind: "schema3"}}},
		schema3ByID: map[string]*schema3.Patch{"dev-access-bad": badPatch},
	}
	_, err := aBad.preflightSchema3(t.Context())
	if err == nil {
		t.Fatalf("negative control FAILED: preflightSchema3 should fail on unresolvable generated/file sources")
	}
	if !strings.Contains(err.Error(), "generated:dev-access/private/var/root/.testssh") || !strings.Contains(err.Error(), "missing.plist") {
		t.Fatalf("preflightSchema3 should report all failing sources in one pass, got: %v", err)
	}

	// Positive control: mkdir + valid file:/artifact: sources pass preflight cleanly.
	goodPatch := &schema3.Patch{
		Schema: 3, ID: "dev-access-good", Version: 1, Summary: "good mkdir + installs",
		Status: delta.StatusDev, Pack: "dev", Stage: schema3.StagePost,
		Requires: badPatch.Requires,
		Mkdir:    []schema3.MkdirItem{{Path: "private/var/root/.testssh", Mode: "0700", Owner: "root:wheel", Reason: "ssh dir"}},
		Install: []schema3.InstallItem{
			{To: "private/var/root/.testssh/ssh_host_ed25519_key", From: "artifact:test_host_key", Origin: schema3.Origin{Kind: "hao"}},
			{To: "Library/LaunchDaemons/good.plist", From: "file:good.plist", Origin: schema3.Origin{Kind: "hao"}},
		},
	}
	aGood := &assembler{
		config:      aBad.config,
		items:       map[string][]item{"posts": {{step: "schema3 dev-access-good", recipe: "dev-access-good", kind: "schema3"}}},
		schema3ByID: map[string]*schema3.Patch{"dev-access-good": goodPatch},
	}
	if ok, err := aGood.preflightSchema3(t.Context()); err != nil || !ok {
		t.Fatalf("preflightSchema3(good): ok=%v err=%v", ok, err)
	}

	// Negative control: preflightAOT catches mismatched AOTWorkerSHA256 before touching disk.
	workerBin := filepath.Join(t.TempDir(), "aot-worker")
	must(t, os.WriteFile(workerBin, []byte("#!/bin/sh\n"), 0o755))
	aWorker := &assembler{
		config: &Config{
			Hooks:           []Hook{{Name: "hao-runtime"}},
			AOTWorkerPath:   workerBin,
			AOTWorkerSHA256: strings.Repeat("0", 64),
		},
	}
	if _, err := aWorker.preflightAOT(t.Context()); err == nil || !strings.Contains(err.Error(), "digest does not match") {
		t.Fatalf("negative control FAILED: preflightAOT should reject mismatched AOTWorkerSHA256, got: %v", err)
	}
}
