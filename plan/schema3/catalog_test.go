package schema3_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/plan/schema3"
)

const baselineOpenCoreConfig = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Kernel</key>
	<dict>
		<key>Add</key>
		<array>
			<dict>
				<key>BundlePath</key>
				<string>RSRHelper.kext</string>
				<key>Enabled</key>
				<true/>
			</dict>
			<dict>
				<key>BundlePath</key>
				<string>KDKlessWorkaround.kext</string>
				<key>Enabled</key>
				<true/>
			</dict>
			<dict>
				<key>BundlePath</key>
				<string>CatalinaIntelI210Ethernet.kext</string>
				<key>Enabled</key>
				<true/>
			</dict>
		</array>
		<key>Patch</key>
		<array/>
	</dict>
	<key>Misc</key>
	<dict>
		<key>Debug</key>
		<dict>
			<key>AppleDebug</key>
			<true/>
			<key>DisplayLevel</key>
			<integer>0</integer>
			<key>Target</key>
			<integer>3</integer>
		</dict>
	</dict>
	<key>NVRAM</key>
	<dict>
		<key>Add</key>
		<dict>
			<key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key>
			<dict>
				<key>boot-args</key>
				<string></string>
				<key>csr-active-config</key>
				<data>AwgAAA==</data>
			</dict>
		</dict>
		<key>Delete</key>
		<dict>
			<key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key>
			<array/>
		</dict>
	</dict>
</dict>
</plist>
`

// TestEFIOpenCoreBaseAndDeclarativeConfigDelta verifies the full EFI stack from a pristine empty
// stock ESP: opencore-base (empty ESP -> standard OpenCore) -> hao-opencore declarative config.plist
// ops -> dev-diagnostics declarative config.plist ops, asserting both plist mutations AND
// delta.VerifyRoot with 0 unexplained diffs from stock empty ESP.
func TestEFIOpenCoreBaseAndDeclarativeConfigDelta(t *testing.T) {
	ctx := context.Background()
	repoRoot := filepath.Join("..", "..")

	ocBase, err := schema3.LoadFile(filepath.Join(repoRoot, "patches", "efi", "opencore-base.patch.json"))
	if err != nil {
		t.Fatalf("LoadFile opencore-base: %v", err)
	}
	haoOC, err := schema3.LoadFile(filepath.Join(repoRoot, "patches", "efi", "hao-opencore.patch.json"))
	if err != nil {
		t.Fatalf("LoadFile hao-opencore: %v", err)
	}
	devDiag, err := schema3.LoadFile(filepath.Join(repoRoot, "patches", "system", "dev-diagnostics.patch.json"))
	if err != nil {
		t.Fatalf("LoadFile dev-diagnostics: %v", err)
	}

	// Start from a pristine empty stock ESP.
	espRoot := t.TempDir()
	stock, err := delta.SnapshotRoot(ctx, delta.PartEFI, "26B131", espRoot, nil)
	if err != nil {
		t.Fatalf("SnapshotRoot empty ESP: %v", err)
	}
	ledger := delta.NewLedger("26B131", "25G342", "MacBookPro9,2")
	ledger.AttachStock(stock)

	src := schema3.MapSource{
		"opencore:X64/EFI/BOOT/BOOTx64.efi":              []byte("BOOTX64-EFI"),
		"opencore:X64/EFI/OC/OpenCore.efi":               []byte("OPENCORE-EFI"),
		"opencore:X64/EFI/OC/Drivers/OpenRuntime.efi":    []byte("OPENRUNTIME-EFI"),
		"opencore:X64/EFI/OC/Drivers/OpenHfsPlus.efi":    []byte("OPENHFSPLUS-EFI"),
		"opencore:base/config.plist":                     []byte(baselineOpenCoreConfig),
		"generated:hao-opencore/EFI/OC/Kexts/IntelCommpage.kext": []byte("IC-KEXT"),
		"artifact:hao_runtime":                           []byte("HAOEXEC-KEXT"),
	}

	// 1. Apply opencore-base onto empty stock ESP.
	if _, err := schema3.ApplyToRoot(ctx, ocBase, espRoot, src, ledger, stock); err != nil {
		t.Fatalf("ApplyToRoot opencore-base: %v", err)
	}
	// 2. Apply hao-opencore (installs kexts + runs static declarative config.plist ops; returns BootKC + HaoExec late ops).
	rep, err := schema3.ApplyToRoot(ctx, haoOC, espRoot, src, ledger, stock)
	if err != nil {
		t.Fatalf("ApplyToRoot hao-opencore: %v", err)
	}
	if len(rep.LateOps) != 2 {
		t.Fatalf("expected 2 Group 2 late ops on hao-opencore (oc.bind-kernel-repairs + hao.stamp), got %+v", rep.LateOps)
	}

	cfgBytes, err := os.ReadFile(filepath.Join(espRoot, "EFI", "OC", "config.plist"))
	if err != nil {
		t.Fatalf("read config.plist: %v", err)
	}
	cfg := string(cfgBytes)
	for _, want := range []string{"HaoExec.kext", "auxKCAtBoot=false", "amfi_force_policy=8", "csr-active-config"} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("expected %q in patched EFI/OC/config.plist:\n%s", want, cfg)
		}
	}

	// Verify 0 unexplained diffs from empty stock ESP after opencore-base + hao-opencore!
	efiDelta, err := ledger.Build(delta.PartEFI)
	if err != nil {
		t.Fatalf("ledger.Build(efi): %v", err)
	}
	if _, err := delta.VerifyRoot(ctx, stock, espRoot, nil, efiDelta); err != nil {
		t.Fatalf("VerifyRoot(efi) failed after hao-opencore: %v", err)
	}

	// 3. Apply dev-diagnostics declaratively (replaces legacy apply.sh) and re-verify 0 unexplained diffs!
	if _, err := schema3.ApplyToRoot(ctx, devDiag, espRoot, src, ledger, stock); err != nil {
		t.Fatalf("ApplyToRoot dev-diagnostics: %v", err)
	}
	cfgBytes2, _ := os.ReadFile(filepath.Join(espRoot, "EFI", "OC", "config.plist"))
	if !strings.Contains(string(cfgBytes2), "<integer>65</integer>") { // 0x41 = 65
		t.Fatalf("expected Misc.Debug.Target=65 (0x41) after dev-diagnostics:\n%s", string(cfgBytes2))
	}
	efiDelta2, err := ledger.Build(delta.PartEFI)
	if err != nil {
		t.Fatalf("ledger.Build(efi) after dev-diagnostics: %v", err)
	}
	if _, err := delta.VerifyRoot(ctx, stock, espRoot, nil, efiDelta2); err != nil {
		t.Fatalf("VerifyRoot(efi) failed after dev-diagnostics: %v", err)
	}
}

// TestAllSchema3PatchesParityAndPlan verifies all 66 categorized *.patch.json files across
// patches/{system,kernel,cryptex,metal,intel,efi,recovery}/: every edit spec valid, every late
// op typed, proven_on traces present, and clean MacBookPro9,2 plans with zero cycles or stage inversions.
func TestAllSchema3PatchesParityAndPlan(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	patchesDir := filepath.Join(repoRoot, "patches")

	all, err := schema3.Discover(patchesDir)
	if err != nil {
		t.Fatalf("Discover(%s): %v", patchesDir, err)
	}
	if len(all) != 66 {
		t.Fatalf("expected 66 schema 3 patches, got %d", len(all))
	}

	byID := make(map[string]*schema3.Patch, len(all))
	provenCount := 0
	for _, p := range all {
		byID[p.ID] = p
		if len(p.ProvenOn) > 0 {
			provenCount++
		}
		for _, ed := range p.Edit {
			if _, err := schema3.ConvertEditToMakeSpec(p, ed); err != nil {
				t.Errorf("%s edit %s: ConvertEditToMakeSpec failed: %v", p.ID, ed.Path, err)
			}
		}
		for _, lo := range p.Late {
			if err := schema3.ValidateLateOp(lo); err != nil {
				t.Errorf("%s late %s: ValidateLateOp failed: %v", p.ID, lo.ID, err)
			}
		}
	}
	for _, required := range []string{"opencore-base", "hao-opencore", "opencore-mbp92", "hd4000-planes"} {
		if _, ok := byID[required]; !ok {
			t.Errorf("required schema 3 patch %q missing", required)
		}
	}
	if provenCount < 25 {
		t.Errorf("expected >= 25 patches with proven_on records, got %d", provenCount)
	}

	// Verify release plan for MacBookPro9,2 resolves cleanly with zero cycles/inversions.
	env := schema3.TargetEnv{OS: "26B131", Donor: "25G342", CPU: "x86_64", GPU: "intel-ivb", Firmware: "none"}
	plan, err := schema3.Plan(all, env, schema3.SelectOptions{Release: true})
	if err != nil {
		t.Fatalf("Plan(MacBookPro9,2, release): %v", err)
	}
	if len(plan.Selected) < 40 {
		t.Fatalf("expected >= 40 tested patches selected for MacBookPro9,2 release plan, got %d", len(plan.Selected))
	}
	// Ensure opencore-base comes before opencore-mbp92, and opencore-mbp92 before hao-opencore.
	pos := map[string]int{}
	for i, s := range plan.Selected {
		pos[s.Patch.ID] = i
		if s.Patch.Status != delta.StatusTested {
			t.Errorf("release plan without --experimental selected non-tested patch %s (%s)", s.Patch.ID, s.Patch.Status)
		}
	}
	if !(pos["opencore-base"] < pos["opencore-mbp92"] && pos["opencore-mbp92"] < pos["hao-opencore"]) {
		t.Fatalf("EFI ordering wrong: opencore-base=%d opencore-mbp92=%d hao-opencore=%d",
			pos["opencore-base"], pos["opencore-mbp92"], pos["hao-opencore"])
	}
}
