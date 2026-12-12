package assemble

import (
	"context"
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

func TestDevRecoveryESPAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	esp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(esp, "EFI", "OC", "Kexts"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(esp, "EFI", "OC", "config.plist")
	if err := os.WriteFile(cfgPath, makeMinimalOpenCoreConfig(t), 0o644); err != nil {
		t.Fatal(err)
	}

	// Capture pristine ESP stock baseline BEFORE applyDevRecovery runs.
	stock, err := delta.SnapshotRoot(ctx, delta.PartEFI, "26B131", esp, delta.DefaultIgnorePrefixes)
	if err != nil {
		t.Fatalf("SnapshotRoot: %v", err)
	}

	oclp := t.TempDir()
	ivb := filepath.Join(oclp, "payload", "11.7.10-23.4", "System", "Library", "Extensions")
	makeFakeKext(t, filepath.Join(ivb, "AppleIntelFramebufferCapri.kext"), "com.apple.driver.AppleIntelFramebufferCapri", "AppleIntelFramebufferCapri")
	makeFakeKext(t, filepath.Join(ivb, "AppleIntelHD4000Graphics.kext"), "com.apple.driver.AppleIntelHD4000Graphics", "AppleIntelHD4000Graphics")

	kdk := t.TempDir()
	sle := filepath.Join(kdk, "System", "Library", "Extensions")
	makeFakeKext(t, filepath.Join(sle, "IONetworkingFamily.kext", "Contents", "PlugIns", "AppleBCM5701Ethernet.kext"), "com.apple.iokit.AppleBCM5701Ethernet", "AppleBCM5701Ethernet")
	makeFakeKext(t, filepath.Join(sle, "IOHIDFamily.kext", "Contents", "PlugIns", "IOHIDEventDriver.kext"), "com.apple.driver.IOHIDEventDriver", "IOHIDEventDriver")
	makeFakeKext(t, filepath.Join(sle, "AppleHIDKeyboard.kext"), "com.apple.driver.AppleHIDKeyboard", "AppleHIDKeyboard")
	makeFakeKext(t, filepath.Join(sle, "AppleHIDMouse.kext"), "com.apple.driver.AppleHIDMouse", "AppleHIDMouse")
	makeFakeKext(t, filepath.Join(sle, "IOBluetoothHIDDriver.kext"), "com.apple.driver.IOBluetoothHIDDriver", "IOBluetoothHIDDriver")
	makeFakeKext(t, filepath.Join(sle, "AppleMultitouchDriver.kext"), "com.apple.driver.AppleMultitouchDriver", "AppleMultitouchDriver")
	makeFakeKext(t, filepath.Join(sle, "AppleBluetoothMultitouch.kext"), "com.apple.driver.AppleBluetoothMultitouch", "AppleBluetoothMultitouch")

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
		items:  map[string][]item{"posts": {{recipe: "dev-access"}}},
		cmd:    &commands{say: func(string) {}},
	}
	if err := a.applyDevRecovery(ctx); err != nil {
		t.Fatalf("applyDevRecovery: %v", err)
	}

	// Verify config.plist edits.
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
	if len(adds) != 1+9 {
		t.Fatalf("Kernel.Add count = %d, want 10 (Lilu + 9 Darwin 25 Recovery kexts)", len(adds))
	}
	for _, entry := range adds[1:] {
		m := entry.(map[string]any)
		if m["MinKernel"] != "25.0.0" || m["MaxKernel"] != "25.99.99" || m["Enabled"] != true {
			t.Fatalf("unexpected kext entry bounds: %+v", m)
		}
	}

	// Verify AppleDouble files were skipped.
	if _, err := os.Stat(filepath.Join(esp, "EFI/OC/Kexts/AppleHIDKeyboard.kext/Contents/._Info.plist")); !os.IsNotExist(err) {
		t.Fatal("AppleDouble ._Info.plist must not be copied onto FAT ESP")
	}

	// Verify PartEFI delta checkpoint passes with 0 unexplained files.
	rep, err := diskimg.VerifyPartCheckpoint(ctx, stock, esp, ledger)
	if err != nil {
		t.Fatalf("VerifyPartCheckpoint(PartEFI): %v", err)
	}
	if rep.Declared.Added != 18 || rep.Declared.Modified != 1 {
		t.Fatalf("unexpected EFI checkpoint counts: %+v", rep.Declared)
	}
}

func TestDevRecoverySkippedWithoutDevAccess(t *testing.T) {
	ctx := context.Background()
	esp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(esp, "EFI", "OC"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := makeMinimalOpenCoreConfig(t)
	cfgPath := filepath.Join(esp, "EFI", "OC", "config.plist")
	if err := os.WriteFile(cfgPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	a := &assembler{
		config: &Config{Schema3: &Schema3Config{}},
		mounts: map[string]string{"esp": esp},
		items:  map[string][]item{"posts": {{recipe: "hao-opencore"}}},
		cmd:    &commands{say: func(string) {}},
	}
	if err := a.applyDevRecovery(ctx); err != nil {
		t.Fatalf("applyDevRecovery: %v", err)
	}
	got, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(orig) {
		t.Fatal("release build without dev-access must not modify EFI/OC/config.plist")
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
		schema3ByID: map[string]*schema3.Patch{"dev-access": {ID: "dev-access"}},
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
