package assemble

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lythka/hao/core/delta"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/schema3"
)

func TestPartForVolumePath(t *testing.T) {
	cases := []struct {
		vol, path string
		want      delta.Part
	}{
		{"system", "usr/lib/libhd4000-planes.dylib", delta.PartSystem},
		{"system", "System/Library/Kernels/kernel", delta.PartKernel},
		{"system", "System/Library/KernelCollections/BootKernelExtensions.kc", delta.PartKernel},
		{"system", "System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld/dyld_shared_cache_x86_64", delta.PartCryptex},
		{"data", "private/var/db/hao/install-record.json", delta.PartData},
		{"preboot", "UUID/System/Library/CoreServices/boot.efi", delta.PartPreboot},
		{"recovery", "UUID/BaseSystem.dmg", delta.PartRecovery},
		{"esp", "EFI/OC/config.plist", delta.PartEFI},
		{"efi", "EFI/OC/config.plist", delta.PartEFI},
	}
	for _, tc := range cases {
		if got := diskimg.PartForVolumePath(tc.vol, tc.path); got != tc.want {
			t.Errorf("diskimg.PartForVolumePath(%q, %q) = %q, want %q", tc.vol, tc.path, got, tc.want)
		}
	}
}

func TestSchema3InstallDeltaCheckpoint(t *testing.T) {
	ctx := context.Background()
	target := t.TempDir()

	// 1. Seed a pristine "stock" System tree and capture its StockManifest.
	seed := func(rel, content string) string {
		full := filepath.Join(target, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		return hex.EncodeToString(sum[:])
	}
	seed("System/Library/Keep.dylib", "stock-keep")
	seed("System/Library/Driver.dylib", "stock-driver")

	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", target, delta.DefaultIgnorePrefixes)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Build a schema: 3 patch installing one new shim and replacing Driver.dylib (zero overlays).
	anyReq := schema3.Requires{
		OS:       schema3.Constraint{Any: true},
		Donor:    schema3.Constraint{Any: true},
		CPU:      schema3.Constraint{Any: true},
		GPU:      schema3.Constraint{Any: true},
		Firmware: schema3.Constraint{Any: true},
	}
	p := &schema3.Patch{
		Schema:   schema3.SchemaVersion,
		ID:       "hd4000-planes",
		Version:  1,
		Summary:  "install shim and replace driver",
		Status:   delta.StatusTested,
		Pack:     "intel-hd4000",
		Stage:    schema3.StageOCLPHook,
		Part:     delta.PartSystem,
		Requires: anyReq,
		Install: []schema3.InstallItem{
			{
				To:     "usr/lib/libhd4000-planes.dylib",
				From:   "artifact:hd4000_planes",
				Mode:   "755",
				Origin: schema3.Origin{Kind: "hao", Name: "hd4000-planes"},
				Reason: "install HD4000 planes shim",
			},
			{
				To:     "System/Library/Driver.dylib",
				From:   "artifact:driver",
				Mode:   "0755",
				Origin: schema3.Origin{Kind: "hao", Name: "driver"},
				Reason: "replace stock driver",
			},
		},
	}
	plan, err := schema3.Plan([]*schema3.Patch{p}, schema3.TargetEnv{OS: "26B131", Donor: "25G342"}, schema3.SelectOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	src := schema3.MapSource{
		"artifact:hd4000_planes": []byte("hd4000-shim-bytes"),
		"artifact:driver":        []byte("patched-driver-bytes"),
	}

	a := checkpointFixture(t, "system", target, stock, src)
	if len(plan.Selected) != 1 {
		t.Fatalf("expected the driver patch, got %v", plan.Selected)
	}
	must(t, a.applySchema3Patch(ctx, nil, plan.Selected[0].Patch))
	must(t, a.verifyStageCheckpoint(ctx, "system", delta.PartSystem))
	d, err := delta.ReadFile(filepath.Join(a.work, "deltas", "system.delta.json"))
	must(t, err)
	if d.Summary() != (delta.Counts{Added: 1, Replaced: 1, Total: 2}) {
		t.Fatalf("unexpected delta counts: %+v", d.Summary())
	}

	// Tamper with permissions without changing bytes on a new, replaced and untouched file.
	for _, rel := range []string{"usr/lib/libhd4000-planes.dylib", "System/Library/Driver.dylib", "System/Library/Keep.dylib"} {
		full := filepath.Join(target, rel)
		st, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		must(t, os.Chmod(full, 0600))
		err = a.verifyStageCheckpoint(ctx, "system", delta.PartSystem)
		var drift *delta.DriftError
		if !errors.As(err, &drift) || len(drift.Report.Findings) != 1 || drift.Report.Findings[0].Kind != delta.FindingModeMismatch || drift.Report.Findings[0].Path != rel {
			t.Fatalf("expected mode drift at %s, got %v", rel, err)
		}
		must(t, os.Chmod(full, st.Mode().Perm()))
	}

	// The assembler must also reject undeclared files.
	seed("usr/local/unexplained.bin", "sneaky")
	err = a.verifyStageCheckpoint(ctx, "system", delta.PartSystem)
	var drift *delta.DriftError
	if !errors.As(err, &drift) || len(drift.Report.Findings) != 1 || drift.Report.Findings[0].Kind != delta.FindingUnexplainedAdded {
		t.Fatalf("expected unexplained_added drift error, got: %v", err)
	}
}

func TestStockBaselineMandatoryNoSilentSkip(t *testing.T) {
	ctx := context.Background()

	// 1. Corrupt manifest in StockDir MUST fail (never silently skip).
	t.Run("corrupt-manifest", func(t *testing.T) {
		stockDir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(stockDir, "system.json"), []byte("{corrupt"), 0o644))
		a := &assembler{
			config: &Config{Schema3: &Schema3Config{StockDir: stockDir}},
			mounts: map[string]string{"system": t.TempDir()},
			deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
		}
		err := a.verifyStageCheckpoint(ctx, "system", delta.PartSystem)
		if err == nil || !errors.Is(err, err) || err.Error() == "" {
			t.Fatal("expected error for corrupt stock manifest")
		}
		if got := err.Error(); !containsAll(got, "system", "system.json") {
			t.Fatalf("error %q should name part and manifest path", got)
		}
	})

	// 2. Missing manifest in StockDir MUST fail (never silently skip).
	t.Run("missing-manifest", func(t *testing.T) {
		a := &assembler{
			config: &Config{Schema3: &Schema3Config{StockDir: t.TempDir()}},
			mounts: map[string]string{"data": t.TempDir()},
			deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
		}
		err := a.verifyStageCheckpoint(ctx, "data", delta.PartData)
		if err == nil || !containsAll(err.Error(), "data", "data.json") {
			t.Fatalf("expected missing-manifest error naming data/data.json, got: %v", err)
		}
	})

	// 3. Mismatched part inside manifest MUST fail.
	t.Run("mismatched-part", func(t *testing.T) {
		stockDir := t.TempDir()
		wrong, err := delta.SnapshotRoot(ctx, delta.PartData, "26B131", t.TempDir(), nil)
		must(t, err)
		must(t, wrong.WriteStockFile(filepath.Join(stockDir, "efi.json")))
		a := &assembler{
			config: &Config{Schema3: &Schema3Config{StockDir: stockDir}},
			mounts: map[string]string{"esp": t.TempDir()},
			deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
		}
		err = a.verifyStageCheckpoint(ctx, "esp", delta.PartEFI)
		if err == nil || !containsAll(err.Error(), "efi", "mismatched") {
			t.Fatalf("expected mismatched-part error naming efi, got: %v", err)
		}
	})

	// 4. Missing required mount MUST fail (never silently skip).
	t.Run("missing-mount", func(t *testing.T) {
		a := &assembler{
			config: &Config{Schema3: &Schema3Config{}},
			mounts: map[string]string{},
			deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
		}
		err := a.verifyStageCheckpoint(ctx, "esp", delta.PartEFI)
		if err == nil || !containsAll(err.Error(), "efi", "esp") {
			t.Fatalf("expected missing-mount error naming efi/esp, got: %v", err)
		}
	})

	// 5. Auto-captured pre-mutation baseline detects undeclared content and mode drift on System, Data, and EFI.
	for _, tc := range []struct {
		vol  string
		part delta.Part
		file string
	}{
		{"system", delta.PartSystem, "System/Library/Core.dylib"},
		{"data", delta.PartData, "Library/Preferences/stock.plist"},
		{"esp", delta.PartEFI, "EFI/OC/config.plist"},
	} {
		t.Run("live-baseline-drift/"+string(tc.part), func(t *testing.T) {
			mnt := t.TempDir()
			full := filepath.Join(mnt, filepath.FromSlash(tc.file))
			must(t, os.MkdirAll(filepath.Dir(full), 0o755))
			must(t, os.WriteFile(full, []byte("pristine"), 0o644))
			a := &assembler{
				config: &Config{Schema3: &Schema3Config{}},
				cmd:    &commands{say: func(string) {}},
				mounts: map[string]string{tc.vol: mnt},
				deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
			}
			must(t, a.ensureStockBaseline(ctx, tc.vol, tc.part))
			must(t, a.verifyStageCheckpoint(ctx, tc.vol, tc.part))

			// Mode drift on untouched file MUST fail naming part and path.
			must(t, os.Chmod(full, 0o600))
			err := a.verifyStageCheckpoint(ctx, tc.vol, tc.part)
			if err == nil || !containsAll(err.Error(), string(tc.part), tc.file) {
				t.Fatalf("mode drift on %s/%s: got %v", tc.part, tc.file, err)
			}
			must(t, os.Chmod(full, 0o644))

			// Undeclared content drift MUST fail naming part and path.
			rogue := "rogue-undeclared.dat"
			must(t, os.WriteFile(filepath.Join(mnt, rogue), []byte("sneaky"), 0o644))
			err = a.verifyStageCheckpoint(ctx, tc.vol, tc.part)
			if err == nil || !containsAll(err.Error(), string(tc.part), rogue) {
				t.Fatalf("undeclared file on %s/%s: got %v", tc.part, rogue, err)
			}
		})
	}
}

func TestRecordProducerDeltaAndCatchUndeclaredDrift(t *testing.T) {
	ctx := context.Background()
	sysDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(sysDir, "System/Applications/Calc.app/Contents/MacOS"), 0o755))
	must(t, os.MkdirAll(filepath.Join(sysDir, "usr/lib/hao"), 0o755))
	calcRel := "System/Applications/Calc.app/Contents/MacOS/Calc"
	staleRel := "usr/lib/hao/stale.aot"
	addedRel := "usr/lib/hao/install.json"
	must(t, os.WriteFile(filepath.Join(sysDir, calcRel), []byte("stock-arm64"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, staleRel), []byte("old-aot"), 0o644))

	a := &assembler{
		config: &Config{Schema3: &Schema3Config{}},
		cmd:    &commands{say: func(string) {}},
		work:   t.TempDir(),
		mounts: map[string]string{"system": sysDir},
		deltas: delta.NewLedger("26B131", "25G342", "mbp92"),
	}
	must(t, a.ensureStockBaseline(ctx, "system", delta.PartSystem))

	// Stage pure producer outputs into private StageDir and apply via disk/image.ApplyDelta.
	stageDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(stageDir, filepath.Dir(calcRel)), 0o755))
	must(t, os.MkdirAll(filepath.Join(stageDir, filepath.Dir(addedRel)), 0o755))
	must(t, os.WriteFile(filepath.Join(stageDir, calcRel), []byte("stubbed-fat"), 0o755))
	must(t, os.WriteFile(filepath.Join(stageDir, addedRel), []byte(`{"embedded":1}`), 0o644))
	if stock, err := a.schema3Stock(delta.PartSystem); err == nil && stock != nil {
		a.deltas.AttachStock(stock)
	}
	must(t, diskimg.ApplyDelta(ctx, stageDir, sysDir, &delta.Delta{
		Part: delta.PartSystem,
		Entries: []delta.Entry{
			{Path: calcRel, Mode: "0755", Reason: "embedded launcher stub"},
			{Path: addedRel, Mode: "0644", Reason: "install record"},
			{Path: staleRel, Verb: delta.VerbRemoved, Reason: "stale AOT cache removed"},
		},
	}, a.deltas, "hao-runtime-fold-catalog"))
	must(t, a.writeDeltas())

	// Checkpoint MUST pass when every mutation is declared.
	must(t, a.verifyStageCheckpoint(ctx, "system", delta.PartSystem))

	// An undeclared side-effect file MUST still fail the checkpoint hard.
	rogue := "System/Library/CoreServices/undeclared.bin"
	must(t, os.MkdirAll(filepath.Join(sysDir, filepath.Dir(rogue)), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, rogue), []byte("oops"), 0o644))
	if err := a.verifyStageCheckpoint(ctx, "system", delta.PartSystem); err == nil || !containsAll(err.Error(), rogue) {
		t.Fatalf("expected undeclared mutation to fail checkpoint, got %v", err)
	}
}

func TestEditFromDonorAbsentInStockRecordsVerbAdded(t *testing.T) {
	ctx := context.Background()
	sysDir := t.TempDir()
	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysDir, delta.DefaultIgnorePrefixes)
	must(t, err)
	ledger := delta.NewLedger("26B131", "25G342", "mbp92")
	ledger.AttachStock(stock)

	p := &schema3.Patch{
		Schema:  schema3.SchemaVersion,
		ID:      "donor-edit-new",
		Version: 1,
		Summary: "edit donor file absent in stock",
		Status:  delta.StatusTested,
		Pack:    "base",
		Stage:   schema3.StageOCLPHook,
		Part:    delta.PartSystem,
		Requires: schema3.Requires{
			OS:       schema3.Constraint{Any: true},
			Donor:    schema3.Constraint{Any: true},
			CPU:      schema3.Constraint{Any: true},
			GPU:      schema3.Constraint{Any: true},
			Firmware: schema3.Constraint{Any: true},
		},
		Edit: []schema3.EditTarget{{
			Path:      "System/Library/PrivateFrameworks/CoreWiFiTahoe.plist",
			InputFrom: "donor:corewifi",
			Origin:    schema3.Origin{Kind: "tahoe", Name: "CoreWiFi"},
			Ops: []schema3.EditOp{{
				ID:     "set-flag",
				Op:     "plist.set",
				Args:   json.RawMessage(`{"key":["Patched"],"value":true}`),
				Reason: "test donor edit",
			}},
			Install: &schema3.InstallAttrs{Mode: "0644"},
		}},
	}
	stockPlist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Name</key><string>CoreWiFi</string></dict></plist>
`
	src := schema3.MapSource{"donor:corewifi": []byte(stockPlist)}
	_, err = schema3.ApplyToRoot(ctx, p, sysDir, src, ledger, stock)
	must(t, err)

	d, err := ledger.Build(delta.PartSystem)
	must(t, err)
	if len(d.Entries) != 1 || d.Entries[0].Verb != delta.VerbAdded {
		t.Fatalf("expected single VerbAdded entry, got %+v", d.Entries)
	}
	_, err = delta.VerifyRoot(ctx, stock, sysDir, delta.DefaultIgnorePrefixes, d)
	must(t, err)
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
