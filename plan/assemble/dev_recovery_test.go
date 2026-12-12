package assemble

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lythka/hao/core/delta"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/schema3"
	"howett.net/plist"
)

func makeFakeKext(t *testing.T, dir, bundleID, execName string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	info := map[string]any{
		"CFBundleIdentifier": bundleID,
		"CFBundleExecutable": execName,
	}
	raw, err := plist.MarshalIndent(info, plist.XMLFormat, "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Contents", "Info.plist"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if execName != "" {
		if err := os.WriteFile(filepath.Join(dir, "Contents", "MacOS", execName), []byte("macho-"+execName), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// AppleDouble file that must not be copied to FAT ESP.
	if err := os.WriteFile(filepath.Join(dir, "Contents", "._Info.plist"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeMinimalOpenCoreConfig(t *testing.T) []byte {
	t.Helper()
	cfg := map[string]any{
		"Misc": map[string]any{
			"Boot":     map[string]any{"HideAuxiliary": true, "ShowPicker": false},
			"Security": map[string]any{"DmgLoading": "Signed", "ScanPolicy": 0},
		},
		"Kernel": map[string]any{
			"Add": []any{
				map[string]any{
					"Arch": "Any", "BundlePath": "Lilu.kext", "Enabled": true,
					"ExecutablePath": "Contents/MacOS/Lilu", "MinKernel": "8.0.0", "MaxKernel": "",
					"PlistPath": "Contents/Info.plist",
				},
			},
		},
	}
	raw, err := plist.MarshalIndent(cfg, plist.XMLFormat, "\t")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeTestPatch(t *testing.T, path string, p *schema3.Patch) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocalOverlayPatchesTreeInstallAndEFICheckpoint(t *testing.T) {
	ctx := context.Background()
	esp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(esp, "EFI", "OC", "Kexts"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(esp, "EFI", "OC", "config.plist")
	if err := os.WriteFile(cfgPath, makeMinimalOpenCoreConfig(t), 0o644); err != nil {
		t.Fatal(err)
	}

	stock, err := delta.SnapshotRoot(ctx, delta.PartEFI, "26B131", esp, delta.DefaultIgnorePrefixes)
	if err != nil {
		t.Fatalf("SnapshotRoot: %v", err)
	}

	oclp := t.TempDir()
	ivb := filepath.Join(oclp, "payload", "11.7.10-23.4", "System", "Library", "Extensions")
	makeFakeKext(t, filepath.Join(ivb, "AppleIntelFramebufferCapri.kext"), "com.apple.driver.AppleIntelFramebufferCapri", "AppleIntelFramebufferCapri")
	kdk := t.TempDir()
	sle := filepath.Join(kdk, "System", "Library", "Extensions")
	makeFakeKext(t, filepath.Join(sle, "IOHIDFamily.kext", "Contents", "PlugIns", "IOHIDEventDriver.kext"), "com.apple.driver.IOHIDEventDriver", "")
	makeFakeKext(t, filepath.Join(sle, "AppleHIDKeyboard.kext"), "com.apple.driver.AppleHIDKeyboard", "AppleHIDKeyboard")

	// Stage local schema3 patches in a separate overlay root and verify DiscoverDirs loads them.
	basePatches := t.TempDir()
	localPatches := t.TempDir()
	anyReq := schema3.Requires{
		OS: schema3.Constraint{Any: true}, Donor: schema3.Constraint{Any: true},
		CPU: schema3.Constraint{Any: true}, GPU: schema3.Constraint{Any: true}, Firmware: schema3.Constraint{Any: true},
	}
	writeTestPatch(t, filepath.Join(localPatches, "efi", "local-rec-ssh.patch.json"), &schema3.Patch{
		Schema: 3, ID: "local-rec-ssh", Version: 1, Summary: "local recovery ssh", Status: delta.StatusDev,
		Pack: "dev", Stage: schema3.StageEFI, Part: delta.PartEFI, OrderGroup: "image", OrderRank: 485,
		Requires: anyReq,
		Edit: []schema3.EditTarget{{
			Path: "EFI/OC/config.plist", Origin: schema3.Origin{Kind: "opencore", Name: "OpenCore config.plist"},
			Ops: []schema3.EditOp{
				{ID: "dmg-any", Op: "opencore.set", Args: json.RawMessage(`{"key":["Misc","Security","DmgLoading"],"value":"Any"}`), Reason: "allow modified BaseSystem.dmg"},
				{ID: "show-aux", Op: "opencore.set", Args: json.RawMessage(`{"key":["Misc","Boot","HideAuxiliary"],"value":false}`), Reason: "show local recovery"},
			},
		}},
		Late: []schema3.LateOp{{ID: "basesystem", Op: schema3.LateRecoveryDevSSH, Path: "BaseSystem.dmg", Args: map[string]any{}, Reason: "overlay ssh"}},
	})
	writeTestPatch(t, filepath.Join(localPatches, "efi", "local-rec-drivers.patch.json"), &schema3.Patch{
		Schema: 3, ID: "local-rec-drivers", Version: 1, Summary: "local recovery kexts", Status: delta.StatusDev,
		Pack: "dev", Stage: schema3.StageEFI, Part: delta.PartEFI, OrderGroup: "image", OrderRank: 486,
		Requires: anyReq,
		Install: []schema3.InstallItem{
			{To: "EFI/OC/Kexts/AppleIntelFramebufferCapri.kext", From: "oclp:payload/11.7.10-23.4/System/Library/Extensions/AppleIntelFramebufferCapri.kext", Origin: schema3.Origin{Kind: "oclp"}, Tree: true},
			{To: "EFI/OC/Kexts/IOHIDEventDriver.kext", From: "donor:kdk/System/Library/Extensions/IOHIDFamily.kext/Contents/PlugIns/IOHIDEventDriver.kext", Origin: schema3.Origin{Kind: "tahoe"}, Tree: true},
			{To: "EFI/OC/Kexts/AppleHIDKeyboard.kext", From: "donor:kdk/System/Library/Extensions/AppleHIDKeyboard.kext", Origin: schema3.Origin{Kind: "tahoe"}, Tree: true},
		},
		Edit: []schema3.EditTarget{{
			Path: "EFI/OC/config.plist", Origin: schema3.Origin{Kind: "opencore", Name: "OpenCore config.plist"},
			Ops: []schema3.EditOp{
				{ID: "add-capri", Op: "opencore.kernel-add", Args: json.RawMessage(`{"bundles":["AppleIntelFramebufferCapri.kext"],"entry":{"Arch":"x86_64","Enabled":true,"ExecutablePath":"Contents/MacOS/AppleIntelFramebufferCapri","MinKernel":"25.0.0","MaxKernel":"25.99.99","PlistPath":"Contents/Info.plist"}}`), Reason: "display"},
				{ID: "add-hid", Op: "opencore.kernel-add", Args: json.RawMessage(`{"bundles":["IOHIDEventDriver.kext"],"entry":{"Arch":"x86_64","Enabled":true,"ExecutablePath":"","MinKernel":"25.0.0","MaxKernel":"25.99.99","PlistPath":"Contents/Info.plist"}}`), Reason: "hid"},
				{ID: "add-kbd", Op: "opencore.kernel-add", Args: json.RawMessage(`{"bundles":["AppleHIDKeyboard.kext"],"entry":{"Arch":"x86_64","Enabled":true,"ExecutablePath":"Contents/MacOS/AppleHIDKeyboard","MinKernel":"25.0.0","MaxKernel":"25.99.99","PlistPath":"Contents/Info.plist"}}`), Reason: "kbd"},
			},
		}},
	})

	discovered, err := schema3.DiscoverDirs(basePatches, localPatches, filepath.Join(t.TempDir(), "missing-optional"))
	if err != nil {
		t.Fatalf("DiscoverDirs: %v", err)
	}
	if len(discovered) != 2 {
		t.Fatalf("DiscoverDirs got %d patches, want 2", len(discovered))
	}

	ledger := delta.NewLedger("26B131", "25G342", "MacBookPro9,2")
	ledger.AttachStock(stock)

	a := &assembler{
		config: &Config{
			KDK:      kdk,
			Hardware: &Hardware{Artifact: oclp},
			Schema3:  &Schema3Config{},
		},
		mounts: map[string]string{"esp": esp},
		deltas: ledger,
		cmd:    &commands{say: func(string) {}},
	}

	for _, p := range discovered {
		if err := a.applySchema3Patch(ctx, nil, p); err != nil {
			t.Fatalf("apply %s: %v", p.ID, err)
		}
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if _, err := plist.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	misc := cfg["Misc"].(map[string]any)
	if got := misc["Security"].(map[string]any)["DmgLoading"]; got != "Any" {
		t.Fatalf("DmgLoading = %v, want Any", got)
	}
	if got := misc["Boot"].(map[string]any)["HideAuxiliary"]; got != false {
		t.Fatalf("HideAuxiliary = %v, want false", got)
	}
	adds := cfg["Kernel"].(map[string]any)["Add"].([]any)
	if len(adds) != 4 {
		t.Fatalf("Kernel.Add count = %d, want 4 (Lilu + 3 Darwin 25 kexts)", len(adds))
	}
	for _, entry := range adds[1:] {
		m := entry.(map[string]any)
		if m["MinKernel"] != "25.0.0" || m["MaxKernel"] != "25.99.99" || m["Enabled"] != true {
			t.Fatalf("unexpected kext entry bounds: %+v", m)
		}
	}
	if _, err := os.Stat(filepath.Join(esp, "EFI/OC/Kexts/AppleHIDKeyboard.kext/Contents/._Info.plist")); !os.IsNotExist(err) {
		t.Fatal("AppleDouble ._Info.plist must not be copied onto FAT ESP")
	}

	rep, err := diskimg.VerifyPartCheckpoint(ctx, stock, esp, ledger)
	if err != nil {
		t.Fatalf("VerifyPartCheckpoint(PartEFI): %v", err)
	}
	if rep.Declared.Added != 5 || rep.Declared.Modified != 1 {
		t.Fatalf("unexpected EFI checkpoint counts: %+v", rep.Declared)
	}
}

func TestDevRecoveryCollectFilesAndCacheKey(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	hostKey := filepath.Join(tmp, "host_key")
	authKey := filepath.Join(tmp, "auth_key")
	flBin := filepath.Join(tmp, "fl")
	baseDmg := filepath.Join(tmp, "BaseSystem.dmg")
	for p, body := range map[string]string{
		hostKey: "ssh-private",
		authKey: "ssh-ed25519 AAAA",
		flBin:   "fl-macho",
		baseDmg: "fake-basesystem-bytes",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &assembler{
		config: &Config{
			FL: flBin,
			Schema3: &Schema3Config{
				Artifacts: map[string]string{
					"test_host_key":       hostKey,
					"test_authorized_key": authKey,
				},
			},
		},
		schema3ByID: map[string]*schema3.Patch{"dev-recovery-ssh": {ID: "dev-recovery-ssh"}},
	}
	files, err := a.collectDevRecoveryFiles()
	if err != nil {
		t.Fatalf("collectDevRecoveryFiles: %v", err)
	}
	if len(files) != 5 {
		t.Fatalf("expected 5 dev recovery files (4 ssh + fl), got %d", len(files))
	}
	k1, err := devRecoveryCacheKey(ctx, baseDmg, files)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := devRecoveryCacheKey(ctx, baseDmg, files)
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 || len(k1) != 64 {
		t.Fatalf("non-deterministic cache key: %q vs %q", k1, k2)
	}
	files[0].data = []byte("rotated-key")
	k3, err := devRecoveryCacheKey(ctx, baseDmg, files)
	if err != nil {
		t.Fatal(err)
	}
	if k3 == k1 {
		t.Fatal("cache key must change when an overlay file changes")
	}
}
