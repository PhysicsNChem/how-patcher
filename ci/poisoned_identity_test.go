package ci_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/producer"
	diskimg "github.com/lythka/hao/disk/image"
	_ "github.com/lythka/hao/internal/register"
	"github.com/lythka/hao/plan/schema3"
)

// Poisoned-identity sentinel values mandated by Standard F:
// every pure producer and patch must produce identical applicability and
// canonical byte output when build numbers, product names, Mac models,
// timestamps, and volume UUIDs are replaced with nonsense.
const (
	poisonBuildVersion   = "99Z999"
	poisonProductVersion = "99.9.9"
	poisonProductName    = "SyntheticOS"
	poisonMacModel       = "SyntheticMac99,1"
	poisonBoardID        = "Mac-FFFFFFFFFFFFFFFF"
	poisonVolumeUUID     = "99999999-9999-4999-9999-999999999999"
)

var (
	baselineTime = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	poisonTime   = time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
)

func writeSystemVersion(t *testing.T, root, build, prodVer, prodName string) {
	t.Helper()
	p := filepath.Join(root, "System", "Library", "CoreServices", "SystemVersion.plist")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &coreplist.PlistDict{
		Keys: []string{"ProductBuildVersion", "ProductName", "ProductVersion"},
		Values: []any{
			build,
			prodName,
			prodVer,
		},
	}
	raw, err := coreplist.WritePlist(d, false)
	if err != nil {
		t.Fatalf("write SystemVersion.plist: %v", err)
	}
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func setAllMtimes(t *testing.T, root string, ts time.Time) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		return os.Chtimes(p, ts, ts)
	})
	if err != nil {
		t.Fatalf("walk %s for mtime scramble: %v", root, err)
	}
	// Apply directory mtimes bottom-up so parent mtimes stick.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Chtimes(dirs[i], ts, ts)
	}
}

func canonicalDirDigest(t *testing.T, root string, skipRel ...string) string {
	t.Helper()
	skip := map[string]bool{}
	for _, s := range skipRel {
		skip[s] = true
	}
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if skip[rel] {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("canonicalDirDigest %s: %v", root, err)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write([]byte(hex.EncodeToString(sum[:])))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func setPoisonEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HAO_TARGET_MODEL", poisonMacModel)
	t.Setenv("HAO_BOARD_ID", poisonBoardID)
	t.Setenv("PRODUCT_BUILD_VERSION", poisonBuildVersion)
	t.Setenv("HAO_VOLUME_UUID", poisonVolumeUUID)
}

// TestPoisonedIdentity_CoreProtocol verifies Standard B1/B2/F invariants on core protocol types:
// inventories refuse build/model strings, trees and deltas ignore timestamps/volume UUIDs,
// and build-time producer identity stamps are invariant under poisoned environment variables.
func TestPoisonedIdentity_CoreProtocol(t *testing.T) {
	// 1. Inventory must reject OS build versions, Mac model names, and board IDs.
	forbidden := []string{
		poisonBuildVersion,
		"26B131",
		"27A220",
		"MacBookPro9,2",
		poisonMacModel,
		poisonBoardID,
		"Mac-6F01561E16C75D06",
	}
	for _, bad := range forbidden {
		inv := artifact.Inventory{
			Schema:       artifact.InventorySchema,
			Subject:      "system",
			Capabilities: []string{bad},
		}
		if err := inv.Validate(); err == nil {
			t.Errorf("Inventory.Validate() accepted forbidden identity string %q", bad)
		}
	}

	// Clean capability/content inventory must pass.
	cleanInv := artifact.Inventory{
		Schema:       artifact.InventorySchema,
		Subject:      "system",
		Capabilities: []string{"arch:x86_64", "gpu_family:intel_ivybridge"},
		Entries: []artifact.InventoryEntry{
			{
				Path:   "System/Library/Kernels/kernel",
				Kind:   artifact.KindFile,
				Digest: artifact.DigestBytes([]byte("kernel")),
				Size:   6,
				Archs:  []string{"x86_64"},
			},
		},
	}
	cleanInv.Canonicalize()
	if err := cleanInv.Validate(); err != nil {
		t.Fatalf("clean Inventory.Validate() failed: %v", err)
	}

	// 2. Tree digest is invariant under insertion order and filesystem metadata outside canonical fields.
	treeA := &artifact.Tree{
		Entries: []artifact.TreeEntry{
			{Path: "usr/lib/b.dylib", Kind: artifact.KindFile, Mode: 0o644, Digest: artifact.DigestBytes([]byte("b")), Size: 1},
			{Path: "usr/lib/a.dylib", Kind: artifact.KindFile, Mode: 0o644, Digest: artifact.DigestBytes([]byte("a")), Size: 1},
		},
	}
	treeB := &artifact.Tree{
		Entries: []artifact.TreeEntry{
			{Path: "usr/lib/a.dylib", Kind: artifact.KindFile, Mode: 0o644, Digest: artifact.DigestBytes([]byte("a")), Size: 1},
			{Path: "usr/lib/b.dylib", Kind: artifact.KindFile, Mode: 0o644, Digest: artifact.DigestBytes([]byte("b")), Size: 1},
		},
	}
	treeA.Canonicalize()
	treeB.Canonicalize()
	if treeA.Digest != treeB.Digest {
		t.Fatalf("Tree canonical digest depends on entry order: %s != %s", treeA.Digest, treeB.Digest)
	}

	// 3. In-process producer registry build-time stamps are invariant under poisoned env vars.
	baselineStamps := map[string]artifact.Digest{}
	for _, sp := range producer.Default().All() {
		if sp.Kind != producer.KindInProcess {
			continue
		}
		d, ok := producer.Default().Identity(sp.Name)
		if !ok || !d.Valid() {
			t.Fatalf("producer %q missing valid build-time stamp", sp.Name)
		}
		baselineStamps[sp.Name] = d
	}
	setPoisonEnv(t)
	for _, sp := range producer.Default().All() {
		if sp.Kind != producer.KindInProcess {
			continue
		}
		d, ok := producer.Default().Identity(sp.Name)
		if !ok || d != baselineStamps[sp.Name] {
			t.Fatalf("producer %q stamp drifted under poisoned env: %s != %s", sp.Name, d, baselineStamps[sp.Name])
		}
	}
}

// TestPoisonedIdentity_OpenCore verifies OpenCore user merge & AppleDouble hygiene
// produce byte-for-byte identical results under poisoned build version, model, mtime, and UUID.
func TestPoisonedIdentity_OpenCore(t *testing.T) {
	ctx := context.Background()

	makeESP := func(poison bool) string {
		dir := t.TempDir()
		ocDir := filepath.Join(dir, "EFI", "OC")
		if err := os.MkdirAll(ocDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := func(bootArgs string) []byte {
			d := &coreplist.PlistDict{
				Keys: []string{"ACPI", "Booter", "DeviceProperties", "Kernel", "NVRAM", "PlatformInfo", "UEFI"},
				Values: []any{
					&coreplist.PlistDict{},
					&coreplist.PlistDict{},
					&coreplist.PlistDict{},
					&coreplist.PlistDict{
						Keys:   []string{"Block", "Emulate", "Force"},
						Values: []any{&coreplist.PlistArray{}, &coreplist.PlistDict{}, &coreplist.PlistArray{}},
					},
					&coreplist.PlistDict{
						Keys: []string{"Add", "Delete"},
						Values: []any{
							&coreplist.PlistDict{
								Keys: []string{"7C436110-AB2A-4BBB-A880-FE41995C9F82"},
								Values: []any{
									&coreplist.PlistDict{
										Keys:   []string{"boot-args"},
										Values: []any{bootArgs},
									},
								},
							},
							&coreplist.PlistDict{
								Keys:   []string{"7C436110-AB2A-4BBB-A880-FE41995C9F82"},
								Values: []any{&coreplist.PlistArray{Items: []any{"boot-args"}}},
							},
						},
					},
					&coreplist.PlistDict{},
					&coreplist.PlistDict{},
				},
			}
			b, err := coreplist.WritePlist(d, false)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		if err := os.WriteFile(filepath.Join(ocDir, "config.plist"), cfg("-v keepsyms=1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocDir, "config-yours.plist"), cfg("debug=0x100"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocDir, "._config.plist"), []byte("appledouble-junk"), 0o644); err != nil {
			t.Fatal(err)
		}
		if poison {
			setAllMtimes(t, dir, poisonTime)
		} else {
			setAllMtimes(t, dir, baselineTime)
		}
		return dir
	}

	runMerge := func(espDir string, poison bool) ([]byte, string) {
		espView, err := diskimg.OpenReadOnlyView("esp", espDir)
		if err != nil {
			t.Fatal(err)
		}
		defer espView.Close()

		stageDir := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpOpenCoreMergeBack, producer.Request{
			Views:    map[string]artifact.View{"esp": espView},
			StageDir: stageDir,
		})
		if err != nil {
			t.Fatalf("OpOpenCoreMergeBack(poison=%v): %v", poison, err)
		}
		if err := diskimg.ApplyDelta(ctx, stageDir, espDir, res.Delta, nil, "opencore-user"); err != nil {
			t.Fatalf("ApplyDelta MergeBack(poison=%v): %v", poison, err)
		}
		dropRes, err := producer.Default().Run(ctx, producer.OpOpenCoreDropAppleDbl, producer.Request{
			Views: map[string]artifact.View{"esp": espView},
		})
		if err != nil {
			t.Fatalf("OpOpenCoreDropAppleDbl(poison=%v): %v", poison, err)
		}
		if err := diskimg.ApplyDelta(ctx, "", espDir, dropRes.Delta, nil, "efi.opencore.drop_appledouble"); err != nil {
			t.Fatalf("ApplyDelta DropAppleDouble(poison=%v): %v", poison, err)
		}
		cfg, err := os.ReadFile(filepath.Join(espDir, "EFI", "OC", "config.plist"))
		if err != nil {
			t.Fatal(err)
		}
		return cfg, canonicalDirDigest(t, espDir)
	}

	baseCfg, baseDig := runMerge(makeESP(false), false)
	setPoisonEnv(t)
	poisonCfg, poisonDig := runMerge(makeESP(true), true)

	if !bytes.Equal(baseCfg, poisonCfg) {
		t.Fatalf("OpenCore MergeBack config.plist differed under poisoned identity:\nbase:\n%s\npoison:\n%s", baseCfg, poisonCfg)
	}
	if baseDig != poisonDig {
		t.Fatalf("OpenCore ESP canonical digest differed under poisoned identity: %s != %s", baseDig, poisonDig)
	}
}

// TestPoisonedIdentity_Schema3AndEditEngine verifies schema: 3 direct edits, installs,
// mkdirs, removals, and delta ledgers produce byte-identical outputs regardless of
// SystemVersion.plist, mtimes, model, or volume UUID.
func TestPoisonedIdentity_Schema3AndEditEngine(t *testing.T) {
	ctx := context.Background()

	anyReq := schema3.Constraint{Any: true}
	patchSpec := &schema3.Patch{
		Schema:  3,
		ID:      "poison-identity-probe",
		Version: 1,
		Status:  delta.StatusTested,
		Pack:    "poison-probe",
		Stage:   schema3.StageOCLPHook,
		Part:    delta.PartSystem,
		Summary: "synthetic direct-apply probe for poisoned-identity CI check",
		Requires: schema3.Requires{
			OS:       anyReq,
			Donor:    anyReq,
			CPU:      anyReq,
			GPU:      anyReq,
			Firmware: anyReq,
		},
		Mkdir: []schema3.MkdirItem{{Path: "usr/local/share/hao-probe", Mode: "0755", Reason: "probe dir"}},
		Install: []schema3.InstallItem{
			{
				From:   "file:payload.txt",
				To:     "usr/local/share/hao-probe/payload.txt",
				Mode:   "0644",
				Origin: schema3.Origin{Kind: "hao"},
				Reason: "install probe payload",
			},
		},
		Edit: []schema3.EditTarget{
			{
				Path:   "Library/Preferences/com.example.probe.plist",
				Origin: schema3.Origin{Kind: "hao"},
				Ops: []schema3.EditOp{
					{
						ID:     "enable-probe",
						Op:     "plist.set",
						Args:   json.RawMessage(`{"key":["EnableFeature"],"value":true}`),
						Reason: "enable probe flag",
					},
				},
			},
		},
		Remove: []schema3.RemoveItem{{Path: "Library/Preferences/obsolete.txt", Reason: "remove obsolete file"}},
	}

	runApply := func(poison bool) (string, []byte) {
		root := t.TempDir()
		if poison {
			writeSystemVersion(t, root, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, root, "27A220", "27.0", "macOS")
		}
		prefsDir := filepath.Join(root, "Library", "Preferences")
		if err := os.MkdirAll(prefsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		initPlist, err := coreplist.WritePlist(&coreplist.PlistDict{
			Keys:   []string{"EnableFeature", "Keep"},
			Values: []any{false, "value"},
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prefsDir, "com.example.probe.plist"), initPlist, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prefsDir, "obsolete.txt"), []byte("remove-me"), 0o644); err != nil {
			t.Fatal(err)
		}
		if poison {
			setAllMtimes(t, root, poisonTime)
		} else {
			setAllMtimes(t, root, baselineTime)
		}

		ledger := delta.NewLedger("27A220", "26B131", "mbp92")
		if poison {
			ledger = delta.NewLedger(poisonBuildVersion, "99Y888", poisonMacModel)
		}
		src := schema3.MapSource{"file:payload.txt": []byte("canonical-payload\n")}
		if _, err := schema3.ApplyToRoot(ctx, patchSpec, root, src, ledger, nil); err != nil {
			t.Fatalf("ApplyToRoot(poison=%v): %v", poison, err)
		}
		d, err := ledger.Build(delta.PartSystem)
		if err != nil {
			t.Fatalf("ledger.Build(poison=%v): %v", poison, err)
		}
		entriesBytes, err := json.Marshal(d.Entries)
		if err != nil {
			t.Fatal(err)
		}
		dig := canonicalDirDigest(t, root, "System/Library/CoreServices/SystemVersion.plist")
		return dig, entriesBytes
	}

	baseDig, baseLedger := runApply(false)
	setPoisonEnv(t)
	poisonDig, poisonLedger := runApply(true)

	if baseDig != poisonDig {
		t.Fatalf("schema3 ApplyToRoot tree digest differed under poisoned identity: %s != %s", baseDig, poisonDig)
	}
	if !bytes.Equal(baseLedger, poisonLedger) {
		t.Fatalf("schema3 delta ledger differed under poisoned identity:\nbase:\n%s\npoison:\n%s", baseLedger, poisonLedger)
	}
}

func syntheticX86Kernel() []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint32(b[0:4], 0xfeedfacf) // MH_MAGIC_64
	binary.LittleEndian.PutUint32(b[4:8], 0x01000007) // CPU_TYPE_X86_64
	copy(b[16:], "synthetic-x86-kernel")
	return b
}

// Exercise each registered producer directly. Check the staged files against
// the producer's delta before comparing results under two host identities.
func checkStagedIdentity(t *testing.T, reg *producer.Registry, op string, settings any, part delta.Part, count int) error {
	t.Helper()
	var baseline producer.Result
	for _, poison := range []bool{false, true} {
		if poison {
			setPoisonEnv(t)
		} else {
			t.Setenv("HAO_TARGET_MODEL", "MacBookPro9,2")
			t.Setenv("HAO_BOARD_ID", "Mac-6F01561E16C75D06")
			t.Setenv("PRODUCT_BUILD_VERSION", "27A220")
			t.Setenv("HAO_VOLUME_UUID", "11111111-1111-4111-8111-111111111111")
		}
		sysDir := t.TempDir()
		if poison {
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "27A220", "27.0", "macOS")
		}
		d := &coreplist.PlistDict{Keys: []string{"Flag"}, Values: []any{false}}
		rawPlist, err := coreplist.WritePlist(d, false)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{
			"System/Library/CoreServices/Feature.plist":                                            rawPlist,
			"System/Library/CoreServices/Finder.app/Contents/Resources/Finder.icns":                []byte("finder-icns"),
			"System/Library/Fonts/SFNS.ttf":                                                        []byte("sfns-ttf"),
			"System/Library/Frameworks/QuartzCore.framework/Versions/A/Resources/default.metallib": []byte("qc-metallib"),
		}
		for rel, b := range files {
			p := filepath.Join(sysDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		sys, err := artifact.OpenDirView("system", sysDir)
		if err != nil {
			t.Fatal(err)
		}
		defer sys.Close()
		views := map[string]artifact.View{"system": sys}
		if part == delta.PartData {
			req, err := artifact.OpenDirView("requests", filepath.Join("..", "release", "cache-requests"))
			if err != nil {
				t.Fatal(err)
			}
			defer req.Close()
			views["requests"] = req
		}
		stage := t.TempDir()
		res, err := reg.Run(t.Context(), op, producer.Request{Settings: settings, Views: views, StageDir: stage})
		if err != nil {
			t.Fatal(err)
		}
		if res.Delta == nil || res.Delta.Part != part || len(res.Artifacts) != count || len(res.Delta.Entries) != count {
			t.Fatalf("%s: expected %d staged files for %s, got %+v", op, count, part, res)
		}

		// Staging holds only changed files. Compare with their original System entries.
		stock := &delta.StockManifest{Part: part}
		if part == delta.PartSystem {
			before, err := delta.SnapshotRoot(t.Context(), part, "", sysDir, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range res.Delta.Entries {
				if st, ok := before.Lookup(e.Path); ok {
					stock.Entries = append(stock.Entries, st)
				}
			}
		}
		actual, err := delta.SnapshotRoot(t.Context(), part, "", stage, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := delta.VerifyCheckpoint(stock, actual, res.Delta); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, a := range res.Artifacts {
			got, ok := actual.Lookup(a.Path)
			if !ok || seen[a.Path] || got.SHA256 != string(a.Digest) || got.Size != a.Size {
				t.Fatalf("missing, duplicate or inconsistent staged artifact %q", a.Path)
			}
			seen[a.Path] = true
			raw, err := os.ReadFile(filepath.Join(stage, a.Path))
			if err != nil {
				t.Fatal(err)
			}
			if artifact.ContainsIdentityString(string(raw)) {
				return fmt.Errorf("%s contains a forbidden identity", a.Path)
			}
			for _, token := range []string{poisonBuildVersion, poisonMacModel, poisonBoardID, poisonVolumeUUID, poisonProductName} {
				if bytes.Contains(raw, []byte(token)) {
					return fmt.Errorf("%s leaked %s", a.Path, token)
				}
			}
		}
		if poison && !reflect.DeepEqual(baseline, res) {
			return fmt.Errorf("%s changed its artifacts or delta under poisoned identity", op)
		}
		baseline = res
	}
	return nil
}

func TestPoisonedIdentity_AutoDiscoveredProducers(t *testing.T) {
	fixtures := map[string]func(t *testing.T){
		producer.OpHelperShaderCache:    func(t *testing.T) { /* covered in TestHelperConformance_ShaderCacheWorker */ },
		producer.OpHelperIconCache:      func(t *testing.T) { /* covered in TestHelperConformance_IconCacheWorker */ },
		producer.OpHelperSeeds:          func(t *testing.T) { /* covered in TestHelperConformance_SeedsWorker */ },
		producer.OpHelperAOT:            func(t *testing.T) { /* covered in TestProductionHelperDispatchConformance */ },
		// Covered by dedicated tests in this file / helper_conformance_test.go:
		producer.OpOpenCoreMergeBack:    func(t *testing.T) { /* covered in TestPoisonedIdentity_OpenCore */ },
		producer.OpOpenCoreDropAppleDbl: func(t *testing.T) { /* covered in TestPoisonedIdentity_OpenCore */ },
		producer.OpOpenCoreLiveText:     testPoisonedOpenCoreLiveText,
		producer.OpOpenCoreEarlyKexts:   testPoisonedOpenCoreEarlyKexts,
		producer.OpOpenCoreAudit:        testPoisonedOpenCoreAudit,
		producer.OpOpenCoreGeneric:      testPoisonedOpenCoreGeneric,
		producer.OpOpenCoreBindRepairs:  testPoisonedOpenCoreBindRepairs,
		producer.OpEFIMake:              testPoisonedEFIMake,
		producer.OpEFIQEMUReference:     testPoisonedEFIQEMUReference,
		producer.OpControlCenterGuards:  testPoisonedControlCenterGuards,
		producer.OpAOTLook:              testPoisonedAOTLook,
		producer.OpAOTInstall:           testPoisonedAOTInstall,
		producer.OpNativeIdentities:     testPoisonedNativeIdentities,
		producer.OpCryptexPreflight:     testPoisonedCryptexPreflight,
		producer.OpDonorKDKCheck:        testPoisonedDonorKDKCheck,
		producer.OpHardwareIntelKDK:     testPoisonedHardwareIntelKDK,
		producer.OpDonorCompilerService: testPoisonedDonorCompilerService,
		producer.OpMetalQuad:            testPoisonedMetalQuad,
		producer.OpDonorKCBuilder:       testPoisonedDonorKCBuilder,
		producer.OpRuntimeArchive:       testPoisonedRuntimeArchive,
		producer.OpDonorKDKExpand:       testPoisonedDonorKDKExpand,
		producer.OpDonorLiveText:        testPoisonedDonorLiveText,
		producer.OpDonorMetal27:         testPoisonedDonorMetal27,
		producer.OpMetalMetallib:        testPoisonedMetalMetallib,
		producer.OpDonorOCLP:            testPoisonedDonorOCLP,
		producer.OpDonorApple27:         testPoisonedDonorApple27,
		producer.OpDonorTahoe:           testPoisonedDonorTahoe,
		producer.OpTahoeInstall:         testPoisonedTahoeInstall,
		producer.OpHardwareApply:        testPoisonedHardwareApply,
		producer.OpKernelLink:           testPoisonedKernelLink,
		producer.OpRuntimeEmbed:         testPoisonedRuntimeEmbed,
		producer.OpCryptexSeal:          testPoisonedCryptexSeal,
		producer.OpHelperCacheRebuild:   func(t *testing.T) { /* covered in TestHelperConformance_CacheRebuild */ },
		producer.OpHelperShaderRepair:   func(t *testing.T) { /* covered in TestHelperConformance_ShaderRepair */ },
	}

	// Explicit, non-growing, zero-stale transitional ledger for legacy host-image/DMG
	// producers (driven to zero in Step 7).
	// ANY NEW producer added to the registry MUST have a fixture in `fixtures` above!
	legacyHostImageProducers := map[string]bool{}

	seenLegacy := map[string]bool{}
	for _, sp := range producer.Default().All() {
		if fn, ok := fixtures[sp.Name]; ok {
			t.Run("fixture/"+sp.Name, fn)
			continue
		}
		if sp.Pure || sp.Kind == producer.KindHelper {
			t.Errorf("pure/helper producer %q has NO poisoned-identity execution fixture in TestPoisonedIdentity_AutoDiscoveredProducers", sp.Name)
			continue
		}
		if !legacyHostImageProducers[sp.Name] {
			t.Errorf("NEW producer %q has NO poisoned-identity execution fixture (add a fixture; legacy list cannot grow)", sp.Name)
			continue
		}
		seenLegacy[sp.Name] = true
	}
	for name := range legacyHostImageProducers {
		if !seenLegacy[name] {
			t.Errorf("stale entry %q in legacyHostImageProducers: remove it from the transitional ledger", name)
		}
	}
}

// TestPoisonedIdentity_AutoDiscoveredPatches auto-discovers EVERY *.patch.json
// under patches/ and verifies validation, digest invariance under poisoned
// env/ProvenOn, capability-gated applicability invariance, and direct-apply
// invariance — while explicitly locking the shrinking transitional ledger of
// legacy build-allowlisted patches (Step 6 drives it to zero).
func TestPoisonedIdentity_AutoDiscoveredPatches(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	patches, err := schema3.Discover(filepath.Join(root, "patches"))
	if err != nil {
		t.Fatalf("schema3.Discover(patches): %v", err)
	}
	if len(patches) == 0 {
		t.Fatal("expected to auto-discover patches under patches/")
	}

	baseEnv := schema3.TargetEnv{OS: "27A220", Donor: "26B131", CPU: "x86_64", GPU: "intel-hd4000", Firmware: "efi"}
	poisonEnv := schema3.TargetEnv{OS: poisonBuildVersion, Donor: "99Y888", CPU: "x86_64", GPU: "intel-hd4000", Firmware: "efi"}

	for _, p := range patches {
		if err := p.Validate(); err != nil {
			t.Errorf("patch %q failed Validate: %v", p.ID, err)
			continue
		}
		if len(p.Tests) == 0 || len(p.Effects) == 0 || len(p.States) == 0 || len(p.Provides) == 0 {
			t.Errorf("patch %q missing required B3 declarations (tests=%d effects=%d states=%d provides=%d)",
				p.ID, len(p.Tests), len(p.Effects), len(p.States), len(p.Provides))
		}
		// 1. ContentDigest must be invariant under poisoned env AND poisoned ProvenOn metadata.
		baseDig, err := p.ContentDigest()
		if err != nil {
			t.Errorf("patch %q ContentDigest(base): %v", p.ID, err)
			continue
		}
		setPoisonEnv(t)
		cp := *p
		cp.ProvenOn = append(append([]schema3.ProofRecord(nil), p.ProvenOn...), schema3.ProofRecord{
			Model:    poisonMacModel,
			OS:       poisonBuildVersion,
			Donor:    "99Y888",
			Version:  p.Version,
			Digest:   baseDig,
			Evidence: "synthetic-poison-check",
		})
		poisonDig, err := cp.ContentDigest()
		if err != nil {
			t.Errorf("patch %q ContentDigest(poison): %v", p.ID, err)
			continue
		}
		if baseDig != poisonDig {
			t.Errorf("patch %q ContentDigest drifted under poisoned env/ProvenOn: %s != %s", p.ID, baseDig, poisonDig)
		}

		// 2. ZERO OS/donor build allowlists permitted (Standard B3): applicability
		// must be decided by capability/content predicates and stay identical under
		// poisoned OS/donor build strings.
		if !p.Requires.OS.Any || !p.Requires.Donor.Any {
			t.Errorf("patch %q uses forbidden OS/donor build allowlist (os=%v donor=%v): build strings belong only in proven_on",
				p.ID, p.Requires.OS.Values, p.Requires.Donor.Values)
		}
		baseMatch, _ := p.Requires.Matches(baseEnv)
		poisonMatch, _ := p.Requires.Matches(poisonEnv)
		if baseMatch != poisonMatch {
			t.Errorf("patch %q applicability drifted under poisoned OS/donor: base=%v poison=%v", p.ID, baseMatch, poisonMatch)
		}

		// 3. Direct-apply execution probe for every patch with only plain Mkdir/Install/Remove
		// (no binary Edit/Late/archive-unpack/generated-dir entries).
		hasSpecialInstall := false
		for _, ins := range p.Install {
			if strings.Contains(ins.From, "!") || strings.HasPrefix(ins.From, "generated:") {
				hasSpecialInstall = true
				break
			}
		}
		if !hasSpecialInstall && len(p.Edit) == 0 && len(p.Late) == 0 && (len(p.Mkdir)+len(p.Install)+len(p.Remove)) > 0 {
			runDirect := func(poison bool) (string, error) {
				dir := t.TempDir()
				if poison {
					writeSystemVersion(t, dir, poisonBuildVersion, poisonProductVersion, poisonProductName)
				} else {
					writeSystemVersion(t, dir, "27A220", "27.0", "macOS")
				}
				src := schema3.MapSource{}
				for _, ins := range p.Install {
					src[ins.From] = []byte("synthetic-payload-for-" + ins.To)
				}
				for _, rm := range p.Remove {
					isParentDir := false
					for _, ins := range p.Install {
						if strings.HasPrefix(ins.To, rm.Path+"/") {
							isParentDir = true
							break
						}
					}
					for _, mk := range p.Mkdir {
						if mk.Path == rm.Path || strings.HasPrefix(mk.Path, rm.Path+"/") {
							isParentDir = true
							break
						}
					}
					abs := filepath.Join(dir, filepath.FromSlash(rm.Path))
					if isParentDir {
						_ = os.MkdirAll(abs, 0o755)
					} else {
						_ = os.MkdirAll(filepath.Dir(abs), 0o755)
						_ = os.WriteFile(abs, []byte("to-remove"), 0o644)
					}
				}
				if poison {
					setAllMtimes(t, dir, poisonTime)
				} else {
					setAllMtimes(t, dir, baselineTime)
				}
				led := delta.NewLedger("27A220", "26B131", "mbp92")
				if poison {
					led = delta.NewLedger(poisonBuildVersion, "99Y888", poisonMacModel)
				}
				if _, err := schema3.ApplyToRoot(ctx, p, dir, src, led, nil); err != nil {
					return "", err
				}
				return canonicalDirDigest(t, dir, "System/Library/CoreServices/SystemVersion.plist"), nil
			}
			dBase, err1 := runDirect(false)
			dPoison, err2 := runDirect(true)
			if err1 != nil || err2 != nil {
				t.Errorf("patch %q direct-apply probe failed: base=%v poison=%v", p.ID, err1, err2)
			} else if dBase != dPoison {
				t.Errorf("patch %q direct-apply output differed under poisoned identity: %s != %s", p.ID, dBase, dPoison)
			}
		}
	}
}

// TestPoisonedIdentity_NegativeControls proves the poisoned-identity harness
// catches and FAILS on every class of identity/timestamp/build leakage.
func TestPoisonedIdentity_NegativeControls(t *testing.T) {

	makeLeakyReg := func(opName string, bodyFn func(req producer.Request) ([]byte, error)) *producer.Registry {
		reg := producer.NewRegistry()
		reg.SetStamps(map[string]string{
			opName: string(artifact.DigestBytes([]byte("neg-control-" + opName))),
		})
		reg.MustRegister(producer.NewFunc(producer.Spec{
			Name:   opName,
			Family: "test",
			Pure:   true,
		}, func(_ context.Context, req producer.Request) (producer.Result, error) {
			b, err := bodyFn(req)
			if err != nil {
				return producer.Result{}, err
			}
			rel := "usr/share/neg.txt"
			dst := filepath.Join(req.StageDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return producer.Result{}, err
			}
			if err := os.WriteFile(dst, b, 0o644); err != nil {
				return producer.Result{}, err
			}
			dig := artifact.DigestBytes(b)
			return producer.Result{
				Artifacts: []artifact.Artifact{{
					Name: rel, Kind: artifact.ArtifactBlob, Scope: artifact.ScopeFile,
					Digest: dig, Size: int64(len(b)), Path: rel,
				}},
				Delta: &delta.Delta{
					Schema: delta.SchemaVersion,
					Part:   delta.PartSystem,
					Entries: []delta.Entry{{
						Path: rel, Verb: delta.VerbAdded, Kind: delta.KindFile,
						Patch: opName, Status: delta.StatusTested,
						SHA256: string(dig), Size: int64(len(b)), Mode: "0644",
						Origin: &delta.Origin{Kind: "hao", Name: opName},
					}},
				},
			}, nil
		}))
		return reg
	}

	cases := []struct {
		name string
		fn   func(req producer.Request) ([]byte, error)
	}{
		{
			name: "model-leak-via-env",
			fn: func(producer.Request) ([]byte, error) {
				return []byte("model=" + os.Getenv("HAO_TARGET_MODEL")), nil
			},
		},
		{
			name: "build-version-leak-via-SystemVersion",
			fn: func(req producer.Request) ([]byte, error) {
				raw, err := req.Views["system"].ReadFile("System/Library/CoreServices/SystemVersion.plist")
				if err != nil {
					return nil, err
				}
				return raw, nil
			},
		},
		{
			name: "timestamp-leak-via-mtime",
			fn: func(req producer.Request) ([]byte, error) {
				fi, err := req.Views["system"].Stat("System/Library/CoreServices/SystemVersion.plist")
				if err != nil {
					return nil, err
				}
				return []byte(fi.ModTime().UTC().Format(time.RFC3339)), nil
			},
		},
		{
			name: "uuid-leak-via-env",
			fn: func(producer.Request) ([]byte, error) {
				return []byte("uuid=" + os.Getenv("HAO_VOLUME_UUID")), nil
			},
		},
		{
			name: "hardcoded-mac-model-in-output",
			fn: func(producer.Request) ([]byte, error) {
				return []byte("only-for-MacBookPro9,2"), nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := "neg." + tc.name
			reg := makeLeakyReg(op, tc.fn)
			err := checkStagedIdentity(t, reg, op, nil, delta.PartSystem, 1)
			if err == nil {
				t.Fatalf("negative control %q PASSED when it MUST HAVE FAILED!", tc.name)
			}
		})
	}

	// Negative control 6: build-allowlisted patch fails applicability invariance under poisoned OS.
	t.Run("build-gated-patch-applicability-drift", func(t *testing.T) {
		p := &schema3.Patch{
			Schema: 3, ID: "neg-build-gate", Version: 1, Status: delta.StatusTested,
			Pack: "test", Stage: schema3.StageOCLPHook, Summary: "neg",
			Requires: schema3.Requires{
				OS:       schema3.Constraint{Values: []string{"27A220"}},
				Donor:    schema3.Constraint{Any: true},
				CPU:      schema3.Constraint{Any: true},
				GPU:      schema3.Constraint{Any: true},
				Firmware: schema3.Constraint{Any: true},
			},
		}
		m1, _ := p.Requires.Matches(schema3.TargetEnv{OS: "27A220"})
		m2, _ := p.Requires.Matches(schema3.TargetEnv{OS: poisonBuildVersion})
		if m1 == m2 {
			t.Fatal("negative control FAILED: build-gated patch should have drifted between baseline and poisoned OS")
		}
	})
}

func testPoisonedOpenCoreLiveText(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		espDir := t.TempDir()
		if poison {
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
			setPoisonEnv(t)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		libBytes := []byte("synthetic-livetext-dylib")
		libSum := sha256.Sum256(libBytes)
		libHex := hex.EncodeToString(libSum[:])
		manifest, _ := json.Marshal(map[string]any{
			"Unit":          "src/metal/live-text",
			"compiler_mode": "shared",
			"install_root":  "/usr/lib/hao-live-text",
			"load_paths":    []string{"/usr/lib/hao-live-text/LiveText.dylib"},
			"Files":         map[string]string{"LiveText.dylib": libHex},
		})
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "usr/lib/hao-live-text/build.json"):     manifest,
			filepath.Join(sysDir, "usr/lib/hao-live-text/LiveText.dylib"): libBytes,
			filepath.Join(sysDir, "usr/lib/libhelloblur.dylib"):           []byte("prefix\x00/usr/lib/hao-live-text/LiveText.dylib\x00suffix"),
			filepath.Join(espDir, "EFI/OC/config.plist"):                  []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>NVRAM</key><dict><key>Add</key><dict><key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key><dict><key>boot-args</key><string>revblock=media</string></dict></dict></dict></dict></plist>`),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if poison {
			setAllMtimes(t, sysDir, poisonTime)
			setAllMtimes(t, espDir, poisonTime)
		} else {
			setAllMtimes(t, sysDir, baselineTime)
			setAllMtimes(t, espDir, baselineTime)
		}
		sysView, err := diskimg.OpenReadOnlyView("system", sysDir)
		if err != nil {
			t.Fatal(err)
		}
		defer sysView.Close()
		espView, err := diskimg.OpenReadOnlyView("esp", espDir)
		if err != nil {
			t.Fatal(err)
		}
		defer espView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpOpenCoreLiveText, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "esp": espView},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpOpenCoreLiveText(poison=%v): %v", poison, err)
		}
		if res.Delta == nil || len(res.Delta.Entries) != 1 {
			t.Fatalf("unexpected delta: %+v", res.Delta)
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpOpenCoreLiveText drifted under poisoned identity: %s != %s", a, b)
	}
}

func testPoisonedOpenCoreEarlyKexts(t *testing.T) {
	ctx := context.Background()
	makeEmptyKC := func() []byte {
		// Minimal valid x86_64 MH_FILESET Mach-O header with 0 load commands (0 members).
		b := make([]byte, 32)
		binary.LittleEndian.PutUint32(b[0:4], 0xfeedfacf)
		binary.LittleEndian.PutUint32(b[4:8], 0x01000007)
		binary.LittleEndian.PutUint32(b[12:16], 12) // MH_FILESET
		return b
	}
	run := func(poison bool) string {
		sysDir := t.TempDir()
		espDir := t.TempDir()
		recDir := t.TempDir()
		if poison {
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
			setPoisonEnv(t)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		kc := makeEmptyKC()
		kextPlist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.example.Early</string><key>CFBundleExecutable</key><string>Early</string></dict></plist>`
		espCfg := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Kernel</key><dict><key>Add</key><array/></dict></dict></plist>`
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "System/Library/KernelCollections/BootKernelExtensions.kc"):               kc,
			filepath.Join(sysDir, "System/Library/KernelCollections/SystemKernelExtensions.kc"):             kc,
			filepath.Join(sysDir, "System/Library/Extensions/Early.kext/Contents/Info.plist"):               []byte(kextPlist),
			filepath.Join(sysDir, "System/Library/Extensions/Early.kext/Contents/MacOS/Early"):              []byte("early-kext-bin"),
			filepath.Join(espDir, "EFI/OC/config.plist"):                                                    []byte(espCfg),
			filepath.Join(recDir, "src/early-kexts.txt"):                                                    []byte("com.example.Early\n"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, espDir, ts)
		setAllMtimes(t, recDir, ts)

		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		espView, _ := diskimg.OpenReadOnlyView("esp", espDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer sysView.Close()
		defer espView.Close()
		defer recView.Close()

		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpOpenCoreEarlyKexts, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "esp": espView, "recipe": recView},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpOpenCoreEarlyKexts(poison=%v): %v", poison, err)
		}
		if res.Delta == nil || len(res.Delta.Entries) < 2 {
			t.Fatalf("unexpected delta: %+v", res.Delta)
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpOpenCoreEarlyKexts drifted under poisoned identity: %s != %s", a, b)
	}
}

func testPoisonedOpenCoreAudit(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) error {
		espDir := t.TempDir()
		reasonsDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		espCfg := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Kernel</key><dict><key>Add</key><array/></dict><key>NVRAM</key><dict><key>WriteFlash</key><true/></dict></dict></plist>`
		for p, body := range map[string][]byte{
			filepath.Join(espDir, "EFI/OC/config.plist"):      []byte(espCfg),
			filepath.Join(reasonsDir, "config-reasons.json"):  []byte(`{"nvram:WriteFlash=True":"test"}`),
			filepath.Join(reasonsDir, "kext-provenance.json"): []byte(`{}`),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		espView, _ := diskimg.OpenReadOnlyView("esp", espDir)
		reasonsView, _ := diskimg.OpenReadOnlyView("reasons", reasonsDir)
		defer espView.Close()
		defer reasonsView.Close()
		_, err := producer.Default().Run(ctx, producer.OpOpenCoreAudit, producer.Request{
			Views:    map[string]artifact.View{"esp": espView, "reasons": reasonsView},
			Settings: producer.OpenCoreAuditSettings{TargetData: []byte(`{}`)},
		})
		return err
	}
	if err := run(false); err != nil {
		t.Fatalf("OpOpenCoreAudit baseline failed: %v", err)
	}
	if err := run(true); err != nil {
		t.Fatalf("OpOpenCoreAudit poisoned failed: %v", err)
	}
}

func testPoisonedControlCenterGuards(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		pristDir := t.TempDir()
		if poison {
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
			setPoisonEnv(t)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		ccBase := "System/Library/CoreServices/ControlCenter.app/Contents"
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, ccBase+"/MacOS/ControlCenter"):              []byte("synthetic-cc-bin"),
			filepath.Join(sysDir, ccBase+"/Info.plist"):                       []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict/></plist>`),
			filepath.Join(sysDir, ccBase+"/_CodeSignature/CodeResources"):     []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict/></plist>`),
			filepath.Join(pristDir, ccBase+"/MacOS/ControlCenter"):            []byte("synthetic-pristine-cc"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, pristDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		pristView, _ := diskimg.OpenReadOnlyView("pristine", pristDir)
		defer sysView.Close()
		defer pristView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpControlCenterGuards, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "pristine": pristView},
			StageDir: stage,
		})
		if err == nil {
			t.Fatalf("expected synthetic ControlCenter refusal")
		}
		// Must write nothing to stage on refusal, and refusal must be identical under poisoned identity.
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpControlCenterGuards left files in StageDir: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpControlCenterGuards decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedOpenCoreGeneric(t *testing.T) {
	ctx := context.Background()
	makeZip := func(files map[string]string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, body := range files {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	makeOCLPTar := func(path string) {
		lilu := makeZip(map[string]string{
			"Lilu.kext/Contents/Info.plist": "<plist/>",
			"Lilu.kext/Contents/MacOS/Lilu": "lilu-bin",
		})
		cf := makeZip(map[string]string{
			"CryptexFixup.kext/Contents/Info.plist":         "<plist/>",
			"CryptexFixup.kext/Contents/MacOS/CryptexFixup": "cf-bin",
		})
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for name, data := range map[string][]byte{
			"payloads/Kexts/Acidanthera/Lilu-v1.7.2-RELEASE.zip":         lilu,
			"payloads/Kexts/Acidanthera/CryptexFixup-v1.0.5-RELEASE.zip": cf,
		} {
			hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(poison bool) string {
		espDir := t.TempDir()
		recDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		// Keep a fixed PlatformInfo.Generic identity so SMBIOS generation stays deterministic.
		espCfg := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Booter</key><dict><key>Quirks</key><dict><key>AvoidRuntimeDefrag</key><false/></dict></dict>
  <key>Kernel</key><dict>
    <key>Add</key><array><dict><key>BundlePath</key><string>Lilu.kext</string><key>Enabled</key><true/></dict></array>
    <key>Quirks</key><dict/>
  </dict>
  <key>UEFI</key><dict><key>Quirks</key><dict/></dict>
  <key>NVRAM</key><dict><key>Add</key><dict><key>7C436110-AB2A-4BBB-A880-FE41995C9F82</key><dict><key>boot-args</key><string>-v</string></dict></dict></dict>
  <key>PlatformInfo</key><dict><key>Generic</key><dict>
    <key>MLB</key><string>C0200000000000001</string>
    <key>ROM</key><data>ESIzRFVm</data>
    <key>SystemProductName</key><string>iMac20,1</string>
    <key>SystemSerialNumber</key><string>C02TESTSERIAL</string>
    <key>SystemUUID</key><string>11111111-2222-3333-4444-555555555555</string>
  </dict></dict>
</dict></plist>`
		refCfg := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Booter</key><dict><key>Quirks</key><dict><key>AvoidRuntimeDefrag</key><true/></dict></dict>
  <key>Kernel</key><dict>
    <key>Add</key><array><dict><key>BundlePath</key><string>VirtualSMC.kext</string><key>Enabled</key><true/></dict></array>
    <key>Quirks</key><dict/>
  </dict>
  <key>UEFI</key><dict><key>Quirks</key><dict/></dict>
</dict></plist>`
		for p, body := range map[string][]byte{
			filepath.Join(espDir, "EFI/OC/config.plist"):                                                    []byte(espCfg),
			filepath.Join(recDir, "inputs/qemu_reference_efi/EFI/OC/config.plist"):                          []byte(refCfg),
			filepath.Join(recDir, "inputs/qemu_reference_efi/EFI/OC/Kexts/VirtualSMC.kext/Contents/Info.plist"): []byte("<plist/>"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		makeOCLPTar(filepath.Join(recDir, "inputs/oclp_source"))
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, espDir, ts)
		setAllMtimes(t, recDir, ts)
		espView, _ := diskimg.OpenReadOnlyView("esp", espDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer espView.Close()
		defer recView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpOpenCoreGeneric, producer.Request{
			Views:    map[string]artifact.View{"esp": espView, "recipe": recView},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpOpenCoreGeneric(poison=%v): %v", poison, err)
		}
		if res.Delta == nil || len(res.Delta.Entries) < 4 {
			t.Fatalf("unexpected delta: %+v", res.Delta)
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpOpenCoreGeneric drifted under poisoned identity: %s != %s", a, b)
	}
}

func testPoisonedAOTLook(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) producer.AOTLookResult {
		sysDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		// Minimal valid thin x86_64 Mach-O with LC_UUID so aot.Look inspects it deterministically.
		const uuidHex = "11223344-5566-7788-99AA-BBCCDDEEFF00"
		macho := make([]byte, 32+24)
		binary.LittleEndian.PutUint32(macho[0:4], 0xfeedfacf)   // MH_MAGIC_64
		binary.LittleEndian.PutUint32(macho[4:8], 0x01000007)   // CPU_TYPE_X86_64
		binary.LittleEndian.PutUint32(macho[16:20], 1)          // ncmds = 1
		binary.LittleEndian.PutUint32(macho[20:24], 24)         // sizeofcmds
		binary.LittleEndian.PutUint32(macho[32:36], 0x1b)       // LC_UUID
		binary.LittleEndian.PutUint32(macho[36:40], 24)         // cmdsize
		copy(macho[40:56], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00})
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "usr/lib/hao/aot-list"):     []byte("/usr/libexec/demo\n"),
			filepath.Join(sysDir, "usr/lib/hao/libhao.dylib"): macho,
			filepath.Join(sysDir, "usr/libexec/demo"):         macho,
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		defer sysView.Close()
		res, err := producer.Default().Run(ctx, producer.OpAOTLook, producer.Request{
			Views: map[string]artifact.View{"system": sysView},
		})
		if err != nil {
			t.Fatalf("OpAOTLook(poison=%v): %v", poison, err)
		}
		out := res.Output.(producer.AOTLookResult)
		if !strings.Contains(out.Line, "1 programs listed") {
			t.Fatalf("OpAOTLook(poison=%v) unexpected result: %+v", poison, out)
		}
		return out
	}
	if a, b := run(false), run(true); !reflect.DeepEqual(a, b) {
		t.Fatalf("OpAOTLook drifted under poisoned identity:\nbase:   %+v\npoison: %+v", a, b)
	}
}

func testPoisonedAOTInstall(t *testing.T) {
	ctx := context.Background()
	const uuidHex = "11223344-5566-7788-99AA-BBCCDDEEFF00"
	run := func(poison bool) (string, *delta.Delta) {
		scratch := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		if err := os.WriteFile(filepath.Join(scratch, uuidHex+".aot"), []byte("synthetic-aot-cache"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, scratch, ts)
		scratchView, _ := diskimg.OpenReadOnlyView("scratch", scratch)
		defer scratchView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpAOTInstall, producer.Request{
			Views:    map[string]artifact.View{"scratch": scratchView},
			StageDir: stage,
			Settings: producer.AOTInstallSettings{
				Programs: []producer.AOTProgram{{Path: "/usr/libexec/demo", UUID: uuidHex}},
			},
		})
		if err != nil {
			t.Fatalf("OpAOTInstall(poison=%v): %v", poison, err)
		}
		if res.Delta == nil || len(res.Delta.Entries) != 3 {
			t.Fatalf("OpAOTInstall unexpected delta: %+v", res.Delta)
		}
		return canonicalDirDigest(t, stage), res.Delta
	}
	dA, deltaA := run(false)
	dB, deltaB := run(true)
	if dA != dB || !reflect.DeepEqual(deltaA, deltaB) {
		t.Fatalf("OpAOTInstall drifted under poisoned identity: %s != %s", dA, dB)
	}
}

func testPoisonedNativeIdentities(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) (string, *delta.Delta) {
		sysDir := t.TempDir()
		pristDir := t.TempDir()
		donorDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
			writeSystemVersion(t, pristDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
			writeSystemVersion(t, pristDir, "26B131", "27.0", "macOS")
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, pristDir, ts)
		setAllMtimes(t, donorDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		pristView, _ := diskimg.OpenReadOnlyView("pristine", pristDir)
		donorView, _ := diskimg.OpenReadOnlyView("native_donor", donorDir)
		defer sysView.Close()
		defer pristView.Close()
		defer donorView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpNativeIdentities, producer.Request{
			Views: map[string]artifact.View{
				"system":       sysView,
				"pristine":     pristView,
				"native_donor": donorView,
			},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpNativeIdentities(poison=%v): %v", poison, err)
		}
		if res.Delta == nil || len(res.Delta.Entries) != 2 {
			t.Fatalf("OpNativeIdentities unexpected delta: %+v", res.Delta)
		}
		return canonicalDirDigest(t, stage), res.Delta
	}
	dA, deltaA := run(false)
	dB, deltaB := run(true)
	if dA != dB || !reflect.DeepEqual(deltaA, deltaB) {
		t.Fatalf("OpNativeIdentities drifted under poisoned identity: %s != %s", dA, dB)
	}
}

func testPoisonedCryptexPreflight(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) error {
		dir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		cfgDir := filepath.Join(dir, "build/cache")
		foldDir := filepath.Join(dir, "build/fold")
		inDir := filepath.Join(dir, "inputs")
		for _, d := range []string{cfgDir, foldDir, inDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		rows := map[string]string{
			"catalog":                  "swift_metadata_catalog",
			"worker":                   "cache_rebuild_worker",
			"generator":                "shared_cache_generator",
			"objc_writer":              "shared_cache_objc_writer",
			"swift_table_writer":       "shared_cache_swift_table_writer",
			"swift_conformance_writer": "shared_cache_swift_conformance_writer",
			"relocate":                 "shared_cache_relocate",
			"runtime_object":           "shared_cache_runtime_object",
			"witness_template":         "shared_cache_witness_template",
			"llvm_disasm":              "llvm_disasm",
		}
		for _, row := range rows {
			data := []byte("asset-" + row)
			if err := os.WriteFile(filepath.Join(inDir, row), data, 0o644); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			if err := os.WriteFile(filepath.Join(cfgDir, row+".pin"), []byte(hex.EncodeToString(sum[:])+"  "+row+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		buildID := "26B131"
		if poison {
			buildID = poisonBuildVersion
		}
		cfg := `{"format":1,"build":"` + buildID + `","source_cache_uuid":"262fa161-f25b-34f2-b18b-c7ed4369d620","cache_uuid":"e3e1e2c9-baab-33fc-b38e-df50d11a34a2","features":"fold","space_bytes":55000000000,"rows":{"catalog":"swift_metadata_catalog","worker":"cache_rebuild_worker","generator":"shared_cache_generator","objc_writer":"shared_cache_objc_writer","swift_table_writer":"shared_cache_swift_table_writer","swift_conformance_writer":"shared_cache_swift_conformance_writer","relocate":"shared_cache_relocate","runtime_object":"shared_cache_runtime_object","witness_template":"shared_cache_witness_template","llvm_disasm":"llvm_disasm"},"files":{"dyld_shared_cache_x86_64":"` + strings.Repeat("a", 64) + `"}}`
		inv := `{"format":1,"build":"` + buildID + `","install_space_bytes":40000000000,"files":[]}`
		for name, body := range map[string]string{
			filepath.Join(cfgDir, "config.json"):    cfg,
			filepath.Join(cfgDir, "inputs.json"):    inv,
			filepath.Join(cfgDir, "selection.json"): "{}",
			filepath.Join(foldDir, "providers.txt"): "# reviewed\n",
		} {
			if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, dir, ts)
		cacheView, _ := diskimg.OpenReadOnlyView("cache", dir)
		defer cacheView.Close()
		_, err := producer.Default().Run(ctx, producer.OpCryptexPreflight, producer.Request{
			Views: map[string]artifact.View{"cache": cacheView},
		})
		return err
	}
	if err := run(false); err != nil {
		t.Fatalf("OpCryptexPreflight(base): %v", err)
	}
	if err := run(true); err != nil {
		t.Fatalf("OpCryptexPreflight(poison): %v", err)
	}
}

func testPoisonedDonorKDKCheck(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) error {
		dir := t.TempDir()
		build, ver := "25G342", "26.7.3"
		if poison {
			setPoisonEnv(t)
			build, ver = poisonBuildVersion, poisonProductVersion
		}
		for _, sub := range []string{
			"System/Library/CoreServices",
			"System/Library/Extensions/Demo.kext",
		} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeSystemVersion(t, dir, build, ver, poisonProductName)
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, dir, ts)
		kdkView, err := diskimg.OpenReadOnlyView("kdk", dir)
		if err != nil {
			t.Fatal(err)
		}
		defer kdkView.Close()
		_, err = producer.Default().Run(ctx, producer.OpDonorKDKCheck, producer.Request{
			Views:    map[string]artifact.View{"kdk": kdkView},
			Settings: producer.KDKCheckSettings{DonorName: fmt.Sprintf("Kernel_Debug_Kit_%s_build_%s.dmg", ver, build)},
		})
		return err
	}
	if err := run(false); err != nil {
		t.Fatalf("OpDonorKDKCheck(base): %v", err)
	}
	if err := run(true); err != nil {
		t.Fatalf("OpDonorKDKCheck(poison): %v", err)
	}
}

func testPoisonedHardwareIntelKDK(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) (string, producer.HardwareIntelKDKResult) {
		kdkExt := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		// Minimal valid thin x86_64 Mach-O kext so IntelKDK copies it cleanly without thinning.
		macho := make([]byte, 32)
		binary.LittleEndian.PutUint32(macho[0:4], 0xfeedfacf) // MH_MAGIC_64
		binary.LittleEndian.PutUint32(macho[4:8], 0x01000007) // CPU_TYPE_X86_64
		for p, body := range map[string][]byte{
			filepath.Join(kdkExt, "Demo.kext/Contents/Info.plist"): []byte("<plist/>"),
			filepath.Join(kdkExt, "Demo.kext/Contents/MacOS/Demo"): macho,
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, kdkExt, ts)
		kdkView, err := diskimg.OpenReadOnlyView("kdk", kdkExt)
		if err != nil {
			t.Fatal(err)
		}
		defer kdkView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpHardwareIntelKDK, producer.Request{
			Views:    map[string]artifact.View{"kdk": kdkView},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpHardwareIntelKDK(poison=%v): %v", poison, err)
		}
		return canonicalDirDigest(t, stage), res.Output.(producer.HardwareIntelKDKResult)
	}
	dA, outA := run(false)
	dB, outB := run(true)
	if dA != dB || !reflect.DeepEqual(outA, outB) {
		t.Fatalf("OpHardwareIntelKDK drifted under poisoned identity: %s != %s", dA, dB)
	}
}

func testPoisonedOpenCoreBindRepairs(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		espDir := t.TempDir()
		recDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "System/Library/KernelCollections/BootKernelExtensions.kc"): []byte("synthetic-kc"),
			filepath.Join(sysDir, "usr/lib/dyld"):                                             []byte("synthetic-dyld"),
			filepath.Join(espDir, "EFI/OC/config.plist"):                                      []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict/></plist>`),
			filepath.Join(recDir, "inputs/kernel_repair_efi/build.json"):                      []byte(`{}`),
			filepath.Join(recDir, "inputs/kernel_repair_binding/profile.json"):                []byte(`{}`),
			filepath.Join(recDir, "inputs/intel_commpage_abi"):                                []byte("// abi\n"),
			filepath.Join(recDir, "inputs/hao_runtime/HaoExec.kext/Contents/MacOS/HaoExec"):   []byte("haoexec"),
			filepath.Join(recDir, "build/placeholder"):                                        []byte("build"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, espDir, ts)
		setAllMtimes(t, recDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		espView, _ := diskimg.OpenReadOnlyView("esp", espDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer sysView.Close()
		defer espView.Close()
		defer recView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpOpenCoreBindRepairs, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "esp": espView, "recipe": recView},
			StageDir: stage,
		})
		if err == nil {
			t.Fatalf("expected synthetic BootKC refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpOpenCoreBindRepairs left files in StageDir: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpOpenCoreBindRepairs decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedEFIMake(t *testing.T) {
	ctx := context.Background()
	makeZip := func(files map[string]string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, name := range []string{"X64/EFI/OC/OpenCore.efi"} {
			if body, ok := files[name]; ok {
				w, err := zw.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write([]byte(body))
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	shaHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	run := func(poison bool) string {
		inDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		coreBytes := []byte("synthetic-opencore-efi")
		ocZip := makeZip(map[string]string{"X64/EFI/OC/OpenCore.efi": string(coreBytes)})
		ocSHA := shaHex(ocZip)
		coreSHA := shaHex(coreBytes)
		cfgBytes := []byte("<plist><dict/></plist>\n")
		cfgSHA := shaHex(cfgBytes)
		rec := map[string]any{
			"format": 1,
			"archives": map[string]any{
				"opencore": map[string]any{"sha256": ocSHA, "size": len(ocZip), "kind": "zip"},
			},
			"blobs": map[string]any{
				coreSHA: map[string]any{"size": len(coreBytes), "from": []string{"opencore", "X64/EFI/OC/OpenCore.efi"}},
				cfgSHA:  map[string]any{"size": len(cfgBytes), "text": string(cfgBytes)},
			},
			"parts": map[string]any{
				"root": [][]any{
					{"EFI", 0o755, nil},
					{"EFI/OC", 0o755, nil},
					{"EFI/OC/OpenCore.efi", 0o644, coreSHA},
					{"EFI/OC/config.plist", 0o644, cfgSHA},
				},
			},
			"trees": map[string]any{
				"qemu_reference/generic": map[string]any{
					"base":  "qemu_reference",
					"model": "iMac20,1",
					"parts": map[string]string{"": "root"},
				},
			},
		}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inDir, "opencore.zip"), ocZip, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inDir, "efi-record.json"), recBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, inDir, ts)
		recView, _ := diskimg.OpenReadOnlyView("record", inDir)
		ocView, _ := diskimg.OpenReadOnlyView("archive:opencore", inDir)
		defer recView.Close()
		defer ocView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpEFIMake, producer.Request{
			Views: map[string]artifact.View{
				"record":           recView,
				"archive:opencore": ocView,
			},
			StageDir: stage,
			Settings: producer.EFIMakeSettings{
				RecordFile: "efi-record.json",
				RecordPin:  artifact.Pin{SHA256: shaHex(recBytes)},
				Base:       producer.EFIBaseTested,
				Name:       "generic",
				Archives: map[string]producer.EFIArchive{
					"opencore": {File: "opencore.zip", Pin: artifact.Pin{SHA256: ocSHA}},
				},
			},
		})
		if err != nil {
			t.Fatalf("OpEFIMake(poison=%v): %v", poison, err)
		}
		if len(res.Artifacts) != 2 {
			t.Fatalf("OpEFIMake artifacts = %d, want 2", len(res.Artifacts))
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpEFIMake drifted under poisoned identity: %s != %s", a, b)
	}
}

func testPoisonedEFIQEMUReference(t *testing.T) {
	ctx := context.Background()
	makeZip := func(files map[string]string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		keys := make([]string, 0, len(files))
		for k := range files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, name := range keys {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(files[name]))
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	makeTar := func(files map[string][]byte) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		keys := make([]string, 0, len(files))
		for k := range files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, name := range keys {
			data := files[name]
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write(data)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	run := func(poison bool) string {
		inDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		ocZip := makeZip(map[string]string{
			"X64/EFI/BOOT/BOOTx64.efi":           "bootx64",
			"X64/EFI/BOOT/.contentVisibility":    "Auxiliary",
			"X64/EFI/OC/OpenCore.efi":            "opencore",
			"X64/EFI/OC/Drivers/OpenRuntime.efi": "openruntime",
		})
		oclpTar := makeTar(map[string][]byte{
			"payloads/Drivers/apfs_aligned.efi":                                 []byte("apfs"),
			"payloads/Kexts/Misc/AppleIntelCPUPowerManagement-v1.0.0.zip":       makeZip(map[string]string{"AppleIntelCPUPowerManagement.kext/Contents/Info.plist": "aicpm"}),
			"payloads/Kexts/Misc/AppleIntelCPUPowerManagementClient-v1.0.0.zip": makeZip(map[string]string{"AppleIntelCPUPowerManagementClient.kext/Contents/Info.plist": "aicpmc"}),
			"payloads/Kexts/Acidanthera/Lilu-v1.7.2-RELEASE.zip":                makeZip(map[string]string{"Lilu.kext/Contents/Info.plist": "lilu"}),
		})
		vsmcZip := makeZip(map[string]string{
			"Kexts/VirtualSMC.kext/Contents/Info.plist": "vsmc",
		})
		cfg := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>PlatformInfo</key><dict><key>Generic</key><dict><key>SystemSerialNumber</key><string></string><key>MLB</key><string></string><key>SystemUUID</key><string></string><key>ROM</key><data></data></dict></dict></dict></plist>`
		for name, body := range map[string][]byte{
			"OpenCore.zip":         ocZip,
			"oclp-source.tar":      oclpTar,
			"HfsPlus.efi":          []byte("hfsplus"),
			"VirtualSMC.zip":       vsmcZip,
			"qemu-reference.plist": []byte(cfg),
		} {
			if err := os.WriteFile(filepath.Join(inDir, name), body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, inDir, ts)
		views := map[string]artifact.View{}
		for _, k := range []string{"opencore", "oclp_source", "hfsplus", "virtualsmc", "config"} {
			v, _ := diskimg.OpenReadOnlyView(k, inDir)
			defer v.Close()
			views[k] = v
		}
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpEFIQEMUReference, producer.Request{
			Views:    views,
			StageDir: stage,
			Settings: producer.EFIQEMUSettings{
				OpenCoreFile:   "OpenCore.zip",
				OCLPSourceFile: "oclp-source.tar",
				HFSPlusFile:    "HfsPlus.efi",
				VirtualSMCFile: "VirtualSMC.zip",
				ConfigFile:     "qemu-reference.plist",
			},
		})
		if err != nil {
			t.Fatalf("OpEFIQEMUReference(poison=%v): %v", poison, err)
		}
		if len(res.Artifacts) < 6 {
			t.Fatalf("OpEFIQEMUReference artifacts = %d, want >= 6", len(res.Artifacts))
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpEFIQEMUReference drifted under poisoned identity: %s != %s", a, b)
	}
}

func testPoisonedDonorCompilerService(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		rowDir := t.TempDir()
		oclpDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		if err := os.WriteFile(filepath.Join(rowDir, "build.json"), []byte(`{"inputs":{"service/MTLCompilerService":"aaaa","service/Info.plist":"bbbb","service/CodeResources":"cccc"},"files":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		base := filepath.Join(oclpDir, "payload/0/System/Library/Frameworks/Metal.framework/Versions/A/XPCServices/MTLCompilerService.xpc/Contents")
		for rel, body := range map[string]string{
			"MacOS/MTLCompilerService":      "bin",
			"Info.plist":                    "plist",
			"_CodeSignature/CodeResources":  "seal",
		} {
			p := filepath.Join(base, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, rowDir, ts)
		setAllMtimes(t, oclpDir, ts)
		rowView, _ := diskimg.OpenReadOnlyView("row", rowDir)
		oclpView, _ := diskimg.OpenReadOnlyView("oclp", oclpDir)
		defer rowView.Close()
		defer oclpView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorCompilerService, producer.Request{
			Views:    map[string]artifact.View{"row": rowView, "oclp": oclpView},
			StageDir: stage,
		})
		if err == nil {
			t.Fatalf("expected synthetic input pin mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorCompilerService staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorCompilerService decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedMetalQuad(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		oclpDir := t.TempDir()
		workerDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		if err := os.WriteFile(filepath.Join(workerDir, "quad-worker"), []byte("not-the-pinned-worker"), 0o755); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, oclpDir, ts)
		setAllMtimes(t, workerDir, ts)
		oclpView, _ := diskimg.OpenReadOnlyView("oclp", oclpDir)
		workerView, _ := diskimg.OpenReadOnlyView("worker", workerDir)
		defer oclpView.Close()
		defer workerView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpMetalQuad, producer.Request{
			Views:    map[string]artifact.View{"oclp": oclpView, "worker": workerView},
			StageDir: stage,
			Settings: producer.MetalQuadSettings{
				WorkerFile:   "quad-worker",
				WorkerSHA256: strings.Repeat("a", 64),
			},
		})
		if err == nil {
			t.Fatalf("expected worker pin mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpMetalQuad staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpMetalQuad decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedDonorKCBuilder(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		repoDir := t.TempDir()
		cacheDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "dyld_shared_cache_x86_64h"), []byte("synthetic-cache"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, repoDir, ts)
		setAllMtimes(t, cacheDir, ts)
		repoView, _ := diskimg.OpenReadOnlyView("repo", repoDir)
		cacheView, _ := diskimg.OpenReadOnlyView("cache", cacheDir)
		defer repoView.Close()
		defer cacheView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorKCBuilder, producer.Request{
			Views:    map[string]artifact.View{"repo": repoView, "cache": cacheView},
			StageDir: stage,
			Settings: producer.KCBuilderSettings{
				CacheFile: "dyld_shared_cache_x86_64h",
				CachePin:  artifact.Pin{SHA256: strings.Repeat("b", 64)},
				RowSHA256: strings.Repeat("c", 64),
			},
		})
		if err == nil {
			t.Fatalf("expected synthetic cache pin mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorKCBuilder staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorKCBuilder decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedRuntimeArchive(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) (string, *delta.Delta) {
		archDir := t.TempDir()
		sysDir := t.TempDir()
		x86Dir := t.TempDir()
		osDir := t.TempDir()
		appDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		for _, sub := range []string{
			"build/front",
			"payload/embed/skeletons",
		} {
			if err := os.MkdirAll(filepath.Join(archDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{"build/hao-stub", "build/front/stub.o", "build/libhao.dylib", "build/libhao_identity.dylib"} {
			if err := os.WriteFile(filepath.Join(archDir, f), []byte("stub"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		embedManifest := []byte(`{"files":[]}`)
		embedSHA := sha256.Sum256(embedManifest)
		payloadManifest := fmt.Sprintf(`{"files":{"embed/manifest.json":"%s"}}`, hex.EncodeToString(embedSHA[:]))
		if err := os.WriteFile(filepath.Join(archDir, "payload/embed/manifest.json"), embedManifest, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(archDir, "payload/payload-manifest.json"), []byte(payloadManifest), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, archDir, ts)
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, x86Dir, ts)
		archView, _ := diskimg.OpenReadOnlyView("archive", archDir)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		x86View, _ := diskimg.OpenReadOnlyView("x86", x86Dir)
		osView, _ := diskimg.OpenReadOnlyView("cryptex_os", osDir)
		appView, _ := diskimg.OpenReadOnlyView("cryptex_app", appDir)
		defer archView.Close()
		defer sysView.Close()
		defer x86View.Close()
		defer osView.Close()
		defer appView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpRuntimeArchive, producer.Request{
			Views: map[string]artifact.View{
				"archive":     archView,
				"system":      sysView,
				"x86":         x86View,
				"cryptex_os":  osView,
				"cryptex_app": appView,
			},
			StageDir: stage,
		})
		if err != nil {
			t.Fatalf("OpRuntimeArchive(poison=%v): %v", poison, err)
		}
		return canonicalDirDigest(t, stage), res.Delta
	}
	dA, deltaA := run(false)
	dB, deltaB := run(true)
	if dA != dB || !reflect.DeepEqual(deltaA, deltaB) {
		t.Fatalf("OpRuntimeArchive drifted under poisoned identity: %s != %s", dA, dB)
	}
}

func testPoisonedDonorKDKExpand(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		dmgDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		if err := os.WriteFile(filepath.Join(dmgDir, "KernelDebugKit.pkg"), []byte("not-a-xar"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, dmgDir, ts)
		dmgView, _ := diskimg.OpenReadOnlyView("dmg", dmgDir)
		defer dmgView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorKDKExpand, producer.Request{
			Views:    map[string]artifact.View{"dmg": dmgView},
			StageDir: stage,
		})
		if err == nil {
			t.Fatalf("expected invalid xar refusal")
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorKDKExpand decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedDonorLiveText(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		rowDir := t.TempDir()
		sysDir := t.TempDir()
		workerDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		for p, body := range map[string][]byte{
			filepath.Join(rowDir, "runtime/build.json"): []byte(`{"files":{"MPSNDArray.metallib":"aaaa"},"inputs":{"MPSNDArray.metallib":{"source_sha256":"bbbb"}}}`),
			filepath.Join(sysDir, "System/Library/Frameworks/MetalPerformanceShaders.framework/Versions/A/Frameworks/MPSNDArray.framework/Versions/A/Resources/default.metallib"): []byte("wrong-metallib"),
			filepath.Join(workerDir, "shader-repair"): []byte("worker"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, rowDir, ts)
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, workerDir, ts)
		rowView, _ := diskimg.OpenReadOnlyView("row", rowDir)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		workerView, _ := diskimg.OpenReadOnlyView("worker", workerDir)
		defer rowView.Close()
		defer sysView.Close()
		defer workerView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorLiveText, producer.Request{
			Views: map[string]artifact.View{
				"row":    rowView,
				"system": sysView,
				"worker": workerView,
			},
			StageDir: stage,
			Settings: producer.LiveTextSettings{
				WorkerFile:   "shader-repair",
				WorkerSHA256: strings.Repeat("a", 64),
			},
		})
		if err == nil {
			t.Fatalf("expected source_sha256 mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorLiveText staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorLiveText decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedDonorMetal27(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		repoDir := t.TempDir()
		rosettaDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		pinsPath := filepath.Join(repoDir, "metal/adapter/inputs.json")
		if err := os.MkdirAll(filepath.Dir(pinsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pinsPath, []byte(`{"x86_64_cache":{"uuid":"aaaa"},"metal27":{"image":"/System/Library/Frameworks/Metal.framework/Metal","cut_sha256":"bbbb","installed":{}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cachePath := filepath.Join(rosettaDir, "System/Library/dyld/dyld_shared_cache_x86_64")
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cachePath, []byte("not-a-dyld-shared-cache"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, repoDir, ts)
		setAllMtimes(t, rosettaDir, ts)
		repoView, _ := diskimg.OpenReadOnlyView("repo", repoDir)
		rosettaView, _ := diskimg.OpenReadOnlyView("rosetta", rosettaDir)
		defer repoView.Close()
		defer rosettaView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorMetal27, producer.Request{
			Views:    map[string]artifact.View{"repo": repoView, "rosetta": rosettaView},
			StageDir: stage,
		})
		if err == nil {
			t.Fatalf("expected missing shared cache refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorMetal27 staged files: %v", entries)
		}
		return strings.ReplaceAll(err.Error(), rosettaDir, "<rosetta>")
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorMetal27 decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedMetalMetallib(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		repoDir := t.TempDir()
		sysDir := t.TempDir()
		workerDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		for p, body := range map[string][]byte{
			filepath.Join(repoDir, "metal/shaders/metallib/profiles/hello-golden-gate.txt"): []byte("rewrite System/Library/Hello/default.metallib\n"),
			filepath.Join(workerDir, "shader-repair"):                                       []byte("not-the-pinned-worker"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, repoDir, ts)
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, workerDir, ts)
		repoView, _ := diskimg.OpenReadOnlyView("repo", repoDir)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		workerView, _ := diskimg.OpenReadOnlyView("worker", workerDir)
		defer repoView.Close()
		defer sysView.Close()
		defer workerView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpMetalMetallib, producer.Request{
			Views: map[string]artifact.View{
				"repo":   repoView,
				"system": sysView,
				"worker": workerView,
			},
			StageDir: stage,
			Settings: producer.MetalMetallibSettings{
				Rows:         []string{"hello_metallib_golden_gate"},
				WorkerFile:   "shader-repair",
				WorkerSHA256: strings.Repeat("a", 64),
			},
		})
		if err == nil {
			t.Fatalf("expected worker pin mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpMetalMetallib staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpMetalMetallib decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedDonorOCLP(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		repoDir := t.TempDir()
		pspDir := t.TempDir()
		srcDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		profPath := filepath.Join(repoDir, "release/host-tools/oclp-hardware/profiles/mbp92.json")
		if err := os.MkdirAll(filepath.Dir(profPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(profPath, []byte(`{"image_sha256":"`+strings.Repeat("1", 64)+`","groups":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "oclp.tar"), []byte("tar"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, repoDir, ts)
		setAllMtimes(t, pspDir, ts)
		setAllMtimes(t, srcDir, ts)
		repoView, _ := diskimg.OpenReadOnlyView("repo", repoDir)
		pspView, _ := diskimg.OpenReadOnlyView("psp", pspDir)
		srcView, _ := diskimg.OpenReadOnlyView("source", srcDir)
		defer repoView.Close()
		defer pspView.Close()
		defer srcView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorOCLP, producer.Request{
			Views: map[string]artifact.View{
				"repo":   repoView,
				"psp":    pspView,
				"source": srcView,
			},
			StageDir: stage,
			Settings: producer.DonorOCLPSettings{
				SourceFile: "oclp.tar",
				SourcePin:  artifact.Pin{SHA256: strings.Repeat("2", 64)},
				ImagePath:  "Universal-Binaries.dmg",
				ImageSHA:   strings.Repeat("9", 64),
			},
		})
		if err == nil {
			t.Fatalf("expected image sha256 mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorOCLP staged files: %v", entries)
		}
		return err.Error()
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorOCLP decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedDonorApple27(t *testing.T) {
	ctx := context.Background()
	kernelBytes := make([]byte, 32+24)
	binary.LittleEndian.PutUint32(kernelBytes[0:4], 0xfeedfacf) // MH_MAGIC_64
	binary.LittleEndian.PutUint32(kernelBytes[4:8], 0x01000007) // CPU_TYPE_X86_64
	binary.LittleEndian.PutUint32(kernelBytes[16:20], 1)        // ncmds = 1
	binary.LittleEndian.PutUint32(kernelBytes[20:24], 24)       // sizeofcmds
	binary.LittleEndian.PutUint32(kernelBytes[32:36], 0x1b)     // LC_UUID
	binary.LittleEndian.PutUint32(kernelBytes[36:40], 24)       // cmdsize
	copy(kernelBytes[40:56], []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10})
	wantDigest := artifact.DigestBytes(kernelBytes)
	wantHex := strings.TrimPrefix(string(wantDigest), "sha256:")

	run := func(poison bool) string {
		dmgDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, dmgDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, dmgDir, "26B131", "27.0", "macOS")
		}
		kpath := filepath.Join(dmgDir, "System/Library/Kernels/kernel")
		if err := os.MkdirAll(filepath.Dir(kpath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kpath, kernelBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, dmgDir, ts)
		dmgView, err := diskimg.OpenReadOnlyView("dmg", dmgDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dmgView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpDonorApple27, producer.Request{
			Views:    map[string]artifact.View{"dmg": dmgView},
			StageDir: stage,
			Settings: producer.Apple27Settings{
				Action:  "kernel",
				OutFile: "kernel",
				Pin:     artifact.Pin{SHA256: wantHex, Size: int64(len(kernelBytes))},
			},
		})
		if err != nil {
			t.Fatalf("OpDonorApple27(kernel) failed (poison=%v): %v", poison, err)
		}
		got, err := os.ReadFile(filepath.Join(stage, "kernel"))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Artifacts) != 1 || res.Artifacts[0].Digest != wantDigest {
			t.Fatalf("unexpected artifacts: %+v", res.Artifacts)
		}
		return string(artifact.DigestBytes(got))
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorApple27 kernel digest drifted under poisoned identity: %s vs %s", a, b)
	}
}

func testPoisonedDonorTahoe(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		repoDir := t.TempDir()
		pkgDir := t.TempDir()
		imgDir := t.TempDir()
		kdkDir := t.TempDir()
		toolDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		recipeDir := filepath.Join(repoDir, "release/host-tools/tahoe-donors/recipes")
		if err := os.MkdirAll(recipeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		recipeJSON := `{
  "system_roots": ["System/Library/CoreServices"],
  "build_tools": ["usr/bin/kmutil"],
  "extensions_roots": ["System/Library/Extensions"],
  "driverkit": {"path": "System/DriverKit", "required_families": []},
  "os_cache": {"path": "System/Library/dyld", "families": []},
  "basesystem_arch": "x86_64",
  "boot_layout": "layout.tsv"
}`
		if err := os.WriteFile(filepath.Join(recipeDir, "intel-donors.json"), []byte(recipeJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(recipeDir, "layout.tsv"), []byte("# empty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "InstallAssistant.pkg"), []byte("pkg"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(kdkDir, "KDK.dmg"), []byte("kdk"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(toolDir, "ipsw.tar.gz"), []byte("bad-tool-archive"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		for _, d := range []string{repoDir, pkgDir, imgDir, kdkDir, toolDir} {
			setAllMtimes(t, d, ts)
		}
		repoView, _ := diskimg.OpenReadOnlyView("repo", repoDir)
		pkgView, _ := diskimg.OpenReadOnlyView("package", pkgDir)
		imgView, _ := diskimg.OpenReadOnlyView("images", imgDir)
		kdkView, _ := diskimg.OpenReadOnlyView("kdk", kdkDir)
		toolView, _ := diskimg.OpenReadOnlyView("tool", toolDir)
		defer repoView.Close()
		defer pkgView.Close()
		defer imgView.Close()
		defer kdkView.Close()
		defer toolView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpDonorTahoe, producer.Request{
			Views: map[string]artifact.View{
				"repo":    repoView,
				"package": pkgView,
				"images":  imgView,
				"kdk":     kdkView,
				"tool":    toolView,
			},
			StageDir: stage,
			Settings: producer.DonorTahoeSettings{
				PackageFile: "InstallAssistant.pkg",
				PackagePin:  artifact.Pin{SHA256: strings.Repeat("1", 64)},
				KDKFile:     "KDK.dmg",
				ToolFile:    "ipsw.tar.gz",
				ToolPin:     artifact.Pin{SHA256: strings.Repeat("2", 64)},
			},
		})
		if err == nil {
			t.Fatalf("expected ipsw_tool pin mismatch refusal")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpDonorTahoe staged files: %v", entries)
		}
		return strings.ReplaceAll(err.Error(), toolDir, "<tool>")
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpDonorTahoe decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}

func testPoisonedTahoeInstall(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		artDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		fileBody := []byte("hello-tahoe-donor")
		fileSHA := strings.TrimPrefix(string(artifact.DigestBytes(fileBody)), "sha256:")
		manifest := fmt.Sprintf(`{
  "schema": 1,
  "replacement_policy": "replace-maximal-declared-roots",
  "entries": [
    {"role": "extensions", "path": "System/Library/Extensions/Demo.kext", "kind": "directory", "uid": 0, "gid": 0, "mode": "0755", "flags": "0", "xattrs": {}},
    {"role": "extensions", "path": "System/Library/Extensions/Demo.kext/Info.plist", "kind": "file", "sha256": %q, "uid": 0, "gid": 0, "mode": "0644", "flags": "0", "xattrs": {}}
  ]
}`, fileSHA)
		if err := os.WriteFile(filepath.Join(artDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, artDir, ts)
		artView, err := diskimg.OpenReadOnlyView("artifact", artDir)
		if err != nil {
			t.Fatal(err)
		}
		defer artView.Close()
		res, err := producer.Default().Run(ctx, producer.OpTahoeInstall, producer.Request{
			Views:    map[string]artifact.View{"artifact": artView},
			Settings: producer.TahoeInstallSettings{Role: "extensions"},
		})
		if err != nil {
			t.Fatalf("OpTahoeInstall failed (poison=%v): %v", poison, err)
		}
		plan, ok := res.Output.(*producer.TahoeInstallPlan)
		if !ok || len(plan.Entries) != 2 || len(plan.ReplaceRoots) != 1 {
			t.Fatalf("unexpected plan: %+v", res.Output)
		}
		b, _ := json.Marshal(plan)
		return string(artifact.DigestBytes(b))
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpTahoeInstall plan drifted under poisoned identity: %s vs %s", a, b)
	}
}

func testPoisonedHardwareApply(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	run := func(poison bool) string {
		artDir := t.TempDir()
		sysDir := t.TempDir()
		dataDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
		}
		// HardwareApply reads actual SystemVersion.plist + kernel Darwin version to verify target_darwin_major.
		// Keep both baseline and poisoned on the same Darwin 26 kernel & SystemVersion while poisoning env + mtimes.
		writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "System/Library/Kernels/kernel"):               []byte("Darwin Kernel Version 26.0.0: root:xnu"),
			filepath.Join(sysDir, "System/Library/Extensions/.keep"):             []byte(""),
			filepath.Join(artDir, "install-map.json"):                            []byte(`{"target_darwin_major":26,"oclp_version":"2.4.0","psp_version":"2.0.5","source_commit":"abc","donor_policy":"explicit","patches":{"Graphics":{"Overwrite System Volume":{"/System/Library/Extensions":["Demo.kext"]}}},"entries":[{"operation":"Overwrite System Volume","destination":"/System/Library/Extensions/Demo.kext","support_package_relative_path":"11.7.10/Demo.kext"}]}`),
			filepath.Join(artDir, "build.json"):                                  []byte(`{"psp_custom_signature":false}`),
			filepath.Join(artDir, "payload/RSRRepair"):                           []byte("rsr-repair-bytes"),
			filepath.Join(artDir, "payload/11.7.10/Demo.kext/Info.plist"):        []byte("plist"),
			filepath.Join(dataDir, "Library/Extensions/.keep"):                   []byte(""),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		for _, d := range []string{artDir, sysDir, dataDir} {
			setAllMtimes(t, d, ts)
		}
		artView, _ := diskimg.OpenReadOnlyView("artifact", artDir)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		dataView, _ := diskimg.OpenReadOnlyView("data", dataDir)
		defer artView.Close()
		defer sysView.Close()
		defer dataView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpHardwareApply, producer.Request{
			Views:    map[string]artifact.View{"artifact": artView, "system": sysView, "data": dataView},
			StageDir: stage,
			Settings: producer.HardwareApplySettings{Now: fixedNow},
		})
		if err != nil {
			t.Fatalf("OpHardwareApply failed (poison=%v): %v", poison, err)
		}
		plan, ok := res.Output.(*producer.HardwareApplyPlan)
		if !ok || len(plan.SystemOps) != 1 || len(res.Artifacts) != 1 {
			t.Fatalf("unexpected plan/artifacts: %+v %+v", res.Output, res.Artifacts)
		}
		return string(artifact.DigestBytes(plan.Body)) + ":" + string(res.Artifacts[0].Digest)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpHardwareApply output drifted under poisoned identity: %s vs %s", a, b)
	}
}

func testPoisonedKernelLink(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		recDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		kbytes := []byte("synthetic-darwin27-kernel-bytes")
		ksha := strings.TrimPrefix(string(artifact.DigestBytes(kbytes)), "sha256:")
		files := map[string]string{}
		for _, n := range []string{"BootKernelExtensions.kc", "BootKernelExtensions.kc.elides", "SystemKernelExtensions.kc"} {
			body := []byte("prelinked-" + n)
			p := filepath.Join(recDir, "prelinked", n)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
			files[n] = strings.TrimPrefix(string(artifact.DigestBytes(body)), "sha256:")
		}
		preJSON, _ := json.Marshal(map[string]any{"kernel_sha256": ksha, "files": files})
		for p, body := range map[string][]byte{
			filepath.Join(sysDir, "System/Library/Kernels/kernel"): kbytes,
			filepath.Join(recDir, "inputs/darwin27_kernel"):        kbytes,
			filepath.Join(recDir, "prelinked/prelinked.json"):      preJSON,
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, recDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer sysView.Close()
		defer recView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpKernelLink, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "recipe": recView},
			StageDir: stage,
			Settings: producer.KernelLinkSettings{Group: "test-group-uuid"},
		})
		if err != nil {
			t.Fatalf("OpKernelLink failed (poison=%v): %v", poison, err)
		}
		plan, ok := res.Output.(*producer.KernelLinkPlan)
		if !ok || !plan.Prelinked || len(res.Artifacts) != 3 {
			t.Fatalf("unexpected plan/artifacts: %+v %+v", res.Output, res.Artifacts)
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpKernelLink staged output drifted under poisoned identity: %s vs %s", a, b)
	}
}

func testPoisonedRuntimeEmbed(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		recDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		payDir := filepath.Join(recDir, "inputs/hao_runtime")
		cliBytes := []byte("hao-cli-bytes")
		libBytes := []byte("libhao-bytes")
		embedManifest := []byte(`{"stub_sha256":"` + strings.Repeat("a", 64) + `","required":[],"files":[]}` + "\n")
		payManifest, _ := json.Marshal(map[string]any{
			"files": map[string]string{
				"root/usr/libexec/hao":          strings.TrimPrefix(string(artifact.DigestBytes(cliBytes)), "sha256:"),
				"root/usr/lib/hao/libhao.dylib": strings.TrimPrefix(string(artifact.DigestBytes(libBytes)), "sha256:"),
				"embed/manifest.json":           strings.TrimPrefix(string(artifact.DigestBytes(embedManifest)), "sha256:"),
			},
		})
		for p, body := range map[string][]byte{
			filepath.Join(payDir, "payload-manifest.json"):       payManifest,
			filepath.Join(payDir, "root/usr/libexec/hao"):        cliBytes,
			filepath.Join(payDir, "root/usr/lib/hao/libhao.dylib"): libBytes,
			filepath.Join(payDir, "embed/manifest.json"):         embedManifest,
			filepath.Join(sysDir, "private/var/db/.keep"):        []byte(""),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		setAllMtimes(t, sysDir, ts)
		setAllMtimes(t, recDir, ts)
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer sysView.Close()
		defer recView.Close()
		stage := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpRuntimeEmbed, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "recipe": recView},
			StageDir: stage,
			Settings: producer.RuntimeEmbedSettings{Recipe: "hao-runtime"},
		})
		if err != nil {
			t.Fatalf("OpRuntimeEmbed failed (poison=%v): %v", poison, err)
		}
		plan, ok := res.Output.(*producer.RuntimeEmbedPlan)
		if !ok || plan.StopErr != nil || len(plan.Installs) < 3 {
			t.Fatalf("unexpected plan: %+v", res.Output)
		}
		return canonicalDirDigest(t, stage)
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpRuntimeEmbed staged output drifted under poisoned identity: %s vs %s", a, b)
	}
}

func testPoisonedCryptexSeal(t *testing.T) {
	ctx := context.Background()
	run := func(poison bool) string {
		sysDir := t.TempDir()
		recDir := t.TempDir()
		rosettaDir := t.TempDir()
		if poison {
			setPoisonEnv(t)
			writeSystemVersion(t, sysDir, poisonBuildVersion, poisonProductVersion, poisonProductName)
		} else {
			writeSystemVersion(t, sysDir, "26B131", "27.0", "macOS")
		}
		for p, body := range map[string][]byte{
			filepath.Join(recDir, "inputs/golden_gate_userspace/userspace.json"): []byte(`{"build":"26B131"}`),
			filepath.Join(recDir, "prespecialization.json"):                      []byte(`{"overridden":[],"blocked":[]}`),
			filepath.Join(rosettaDir, "System/Library/dyld/.keep"):               []byte(""),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ts := baselineTime
		if poison {
			ts = poisonTime
		}
		for _, d := range []string{sysDir, recDir, rosettaDir} {
			setAllMtimes(t, d, ts)
		}
		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		rosView, _ := diskimg.OpenReadOnlyView("rosetta", rosettaDir)
		defer sysView.Close()
		defer recView.Close()
		defer rosView.Close()
		stage := t.TempDir()
		_, err := producer.Default().Run(ctx, producer.OpCryptexSeal, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "recipe": recView, "rosetta": rosView},
			StageDir: stage,
			Settings: producer.CryptexSealSettings{
				Recipe: "golden-gate-userspace",
				Phase:  "prepare",
				Group:  "test-group-uuid",
			},
		})
		if err == nil {
			t.Fatalf("expected missing x86_64 shared cache refusal in rosetta view")
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("refused OpCryptexSeal staged files: %v", entries)
		}
		return strings.ReplaceAll(err.Error(), rosettaDir, "<rosetta>")
	}
	if a, b := run(false), run(true); a != b {
		t.Fatalf("OpCryptexSeal decision drifted under poisoned identity:\nbase:   %s\npoison: %s", a, b)
	}
}
