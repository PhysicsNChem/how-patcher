package ci_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/diskio"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	diskimg "github.com/lythka/hao/disk/image"
	_ "github.com/lythka/hao/internal/register"
	cryptex "github.com/lythka/hao/producers/cryptex/seal"
)

// treeSnapshot captures every relative file/symlink path and its content digest inside root.
func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "symlink:" + target
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		out[rel] = "file:" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

func makeTreeReadOnly(t *testing.T, root string) func() {
	t.Helper()
	var dirs []string
	var files []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else if d.Type()&os.ModeSymlink == 0 {
			files = append(files, p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s for chmod: %v", root, err)
	}
	for _, f := range files {
		_ = os.Chmod(f, 0o444)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Chmod(dirs[i], 0o555)
	}
	return func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
		for _, f := range files {
			_ = os.Chmod(f, 0o644)
		}
	}
}

// verifyStageMatchesDeclared asserts every file present in stageDir is declared in allowed.
func verifyStageMatchesDeclared(stageDir string, allowed map[string]bool) error {
	var undeclared []string
	err := filepath.WalkDir(stageDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		rel, err := filepath.Rel(stageDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !allowed[rel] {
			undeclared = append(undeclared, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(undeclared) > 0 {
		slices.Sort(undeclared)
		return fmt.Errorf("undeclared writes in StageDir: %v", undeclared)
	}
	return nil
}

func declaredFromResult(res producer.Result) map[string]bool {
	out := map[string]bool{}
	for _, a := range res.Artifacts {
		if a.Path != "" {
			out[filepath.ToSlash(strings.TrimPrefix(a.Path, "/"))] = true
		}
	}
	if res.Delta != nil {
		for _, e := range res.Delta.Entries {
			if e.Verb != delta.VerbRemoved && e.Path != "" {
				out[filepath.ToSlash(strings.TrimPrefix(e.Path, "/"))] = true
			}
		}
	}
	return out
}

func assertSnapshotsEqual(t *testing.T, label string, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s mutated: file count %d -> %d", label, len(before), len(after))
	}
	for k, bv := range before {
		if av, ok := after[k]; !ok || av != bv {
			t.Fatalf("%s mutated at %s: %q -> %q", label, k, bv, av)
		}
	}
}

// TestCoreProducerPureIsolationGuardrails proves core/producer mechanically rejects
// non-nil Exec callbacks and StageDir paths overlapping read-only input Views.
func TestCoreProducerPureIsolationGuardrails(t *testing.T) {
	p := producer.NewFunc(producer.Spec{
		Name: "test.pure",
		Pure: true,
	}, func(_ context.Context, _ producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	})
	viewDir := t.TempDir()
	v, err := diskimg.OpenReadOnlyView("in", viewDir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	// 1. Exec callback forbidden on pure producer.
	if _, err := p.Run(t.Context(), producer.Request{
		Views: map[string]artifact.View{"in": v},
		Exec:  func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}); err == nil {
		t.Fatal("negative control FAILED: pure producer accepted non-nil Exec")
	}

	// 2. StageDir == input view root forbidden.
	if _, err := p.Run(t.Context(), producer.Request{
		Views:    map[string]artifact.View{"in": v},
		StageDir: viewDir,
	}); err == nil {
		t.Fatal("negative control FAILED: pure producer accepted StageDir == input view root")
	}

	// 3. StageDir inside input view root forbidden.
	if _, err := p.Run(t.Context(), producer.Request{
		Views:    map[string]artifact.View{"in": v},
		StageDir: filepath.Join(viewDir, "nested"),
	}); err == nil {
		t.Fatal("negative control FAILED: pure producer accepted StageDir inside input view")
	}

	// 4. Input view inside StageDir forbidden.
	if _, err := p.Run(t.Context(), producer.Request{
		Views:    map[string]artifact.View{"in": v},
		StageDir: filepath.Dir(viewDir),
	}); err == nil {
		t.Fatal("negative control FAILED: pure producer accepted StageDir containing input view")
	}

	// 5. Distinct private StageDir succeeds.
	if _, err := p.Run(t.Context(), producer.Request{
		Views:    map[string]artifact.View{"in": v},
		StageDir: t.TempDir(),
	}); err != nil {
		t.Fatalf("pure producer failed with isolated StageDir: %v", err)
	}
}

// TestCryptexSealPurePrepareAndDiskApplyMechanicallyVerified proves OpCryptexSeal
// never mutates read-only input views (enforced by 0555 permissions + snapshots),
// writes only declared outputs into private StageDir, and relies exclusively on
// disk/image to apply mounted System and Preboot mutations.
func TestCryptexSealPurePrepareAndDiskApplyMechanicallyVerified(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sysDir := filepath.Join(root, "system")
	rosDir := filepath.Join(root, "rosetta")
	recDir := filepath.Join(root, "recipe")
	preDir := filepath.Join(root, "preboot")
	const group = "11111111-2222-3333-4444-555555555555"

	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(sysDir, "System/Library/CoreServices/SystemVersion.plist"), "<plist>26B131</plist>")
	write(filepath.Join(recDir, "inputs/golden_gate_userspace/userspace.json"), `{"unit":"u","build":"26B131"}`)
	write(filepath.Join(recDir, "prespecialization.json"),
		`{"version":1,"build":"26B131","overridden_images":[],"swift_images_overridden":[],"descriptor_patches":[],"blocked":{"apple_entries":0}}`)
	if err := os.MkdirAll(filepath.Join(rosDir, "System/Library/dyld"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Minimal valid x86_64 dyld shared cache header (0 images) for GatePrespecialization.
	cacheHdr := make([]byte, 0x200)
	copy(cacheHdr, "dyld_v1  x86_64")
	binary.LittleEndian.PutUint32(cacheHdr[16:], 0x100) // mappingOffset
	binary.LittleEndian.PutUint32(cacheHdr[20:], 1)     // mappingCount
	binary.LittleEndian.PutUint64(cacheHdr[0x100:], 0x7ff800000000)
	binary.LittleEndian.PutUint64(cacheHdr[0x108:], 0x200)
	if err := os.WriteFile(filepath.Join(rosDir, "System/Library/dyld/dyld_shared_cache_x86_64"), cacheHdr, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(preDir, group, "cryptex1/current"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Snapshot stock before locking input views read-only.
	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysDir, delta.DefaultIgnorePrefixes)
	if err != nil {
		t.Fatal(err)
	}
	beforeSys := treeSnapshot(t, sysDir)
	beforeRos := treeSnapshot(t, rosDir)
	beforeRec := treeSnapshot(t, recDir)
	beforePre := treeSnapshot(t, preDir)

	// Enforce OS-level read-only permissions (0555/0444) on every input view during producer run.
	restoreSys := makeTreeReadOnly(t, sysDir)
	restoreRos := makeTreeReadOnly(t, rosDir)
	restoreRec := makeTreeReadOnly(t, recDir)
	defer restoreRos()
	defer restoreRec()

	sysView, err := diskimg.OpenReadOnlyView("system", sysDir)
	if err != nil {
		restoreSys()
		t.Fatal(err)
	}
	defer sysView.Close()
	rosView, err := diskimg.OpenReadOnlyView("rosetta", rosDir)
	if err != nil {
		restoreSys()
		t.Fatal(err)
	}
	defer rosView.Close()
	recView, err := diskimg.OpenReadOnlyView("recipe", recDir)
	if err != nil {
		restoreSys()
		t.Fatal(err)
	}
	defer recView.Close()

	stageDir := t.TempDir()
	res, err := producer.Default().Run(ctx, producer.OpCryptexSeal, producer.Request{
		Views:    map[string]artifact.View{"system": sysView, "rosetta": rosView, "recipe": recView},
		StageDir: stageDir,
		Settings: producer.CryptexSealSettings{Recipe: "golden-gate-userspace", Phase: "prepare", Group: group},
	})
	if err != nil {
		restoreSys()
		t.Fatalf("OpCryptexSeal(prepare) failed on read-only inputs: %v", err)
	}

	// Verify ZERO mutations to any input or Preboot volume during producer execution.
	assertSnapshotsEqual(t, "system", beforeSys, treeSnapshot(t, sysDir))
	assertSnapshotsEqual(t, "rosetta", beforeRos, treeSnapshot(t, rosDir))
	assertSnapshotsEqual(t, "recipe", beforeRec, treeSnapshot(t, recDir))
	assertSnapshotsEqual(t, "preboot", beforePre, treeSnapshot(t, preDir))

	// Verify EVERY file written in stageDir is declared in res.Artifacts / res.Delta.
	declared := declaredFromResult(res)
	if err := verifyStageMatchesDeclared(stageDir, declared); err != nil {
		restoreSys()
		t.Fatalf("OpCryptexSeal(prepare) purity violation: %v", err)
	}

	// Restore writable permissions on sysDir ONLY when disk/image applies the plan.
	restoreSys()
	plan, ok := res.Output.(*producer.CryptexPreparePlan)
	if !ok {
		t.Fatalf("expected *producer.CryptexPreparePlan, got %T", res.Output)
	}
	led := delta.NewLedger("26B131", "25G342", "mbp92")
	led.AttachStock(stock)
	fakeTool := func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		switch cmd {
		case "/usr/bin/chflags":
			return nil, nil
		case "/usr/bin/ditto":
			b, err := os.ReadFile(args[0])
			if err != nil {
				return nil, err
			}
			return nil, os.WriteFile(args[1], b, 0o644)
		}
		return nil, errors.New("unexpected tool: " + cmd)
	}
	if err := diskimg.ApplyCryptexPreparePlan(ctx, stageDir, sysDir, preDir, "", nil, fakeTool, plan, res.Delta, led, "golden-gate-userspace"); err != nil {
		t.Fatalf("ApplyCryptexPreparePlan: %v", err)
	}
	// Checkpoint MUST pass with zero unexplained diffs on System!
	if _, err := diskimg.VerifyPartCheckpoint(ctx, stock, sysDir, led); err != nil {
		t.Fatalf("VerifyPartCheckpoint failed after disk apply: %v", err)
	}

	// Negative control 1: undeclared write in StageDir MUST fail declared-output check.
	if err := os.WriteFile(filepath.Join(stageDir, "undeclared.tmp"), []byte("leak"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyStageMatchesDeclared(stageDir, declared); err == nil {
		t.Fatal("negative control FAILED: undeclared write in StageDir was not caught")
	}

	// Negative control 2: undeclared write on mounted System volume MUST fail VerifyPartCheckpoint.
	if err := os.WriteFile(filepath.Join(sysDir, "System/Library/CoreServices/rogue.bin"), []byte("rogue"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := diskimg.VerifyPartCheckpoint(ctx, stock, sysDir, led); err == nil {
		t.Fatal("negative control FAILED: undeclared mutation on System volume passed checkpoint")
	}
}

// TestCryptexSealRejectsMissingStageDir verifies OpCryptexSeal refuses execution
// without a private StageDir (no silent direct-volume fallback exists anymore).
func TestCryptexSealRejectsMissingStageDir(t *testing.T) {
	reg := producer.NewRegistry()
	for _, p := range cryptex.Producers(cryptex.Wiring{
		NewDMG: func(func(context.Context, string, ...string) ([]byte, error)) diskio.DMG { return nil },
	}) {
		reg.MustRegister(p)
	}
	sysView, err := diskimg.OpenReadOnlyView("system", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sysView.Close()
	recView, err := diskimg.OpenReadOnlyView("recipe", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer recView.Close()

	for _, phase := range []string{"prepare", "apply", ""} {
		if _, err := reg.Run(t.Context(), producer.OpCryptexSeal, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "recipe": recView},
			StageDir: "",
			Settings: producer.CryptexSealSettings{Recipe: "golden-gate-userspace", Phase: phase, Group: "11111111-2222-3333-4444-555555555555"},
		}); err == nil {
			t.Fatalf("negative control FAILED: OpCryptexSeal(phase=%q) accepted empty StageDir", phase)
		}
	}
}

// TestPureProducersMechanicalPurityAcrossFamilies runs representative registered pure
// producers from multiple families against 0555 read-only views and verifies zero
// input mutations, declared outputs only, and clean disk/image checkpoint application.
func TestPureProducersMechanicalPurityAcrossFamilies(t *testing.T) {
	ctx := t.Context()

	t.Run("kernel.link/prelinked", func(t *testing.T) {
		sysDir := t.TempDir()
		recDir := t.TempDir()
		kBytes := []byte("fake-kernel-27")
		kSum := work.SHA256(kBytes)
		if err := os.MkdirAll(filepath.Join(sysDir, "System/Library/Kernels"), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(sysDir, "System/Library/Kernels/kernel"), kBytes, 0o644)
		if err := os.MkdirAll(filepath.Join(recDir, "inputs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(recDir, "prelinked"), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(recDir, "inputs/darwin27_kernel"), kBytes, 0o644)
		files := map[string]string{}
		for name, body := range map[string]string{
			"BootKernelExtensions.kc":        "boot-kc",
			"BootKernelExtensions.kc.elides": "elides",
			"SystemKernelExtensions.kc":      "sys-kc",
		} {
			_ = os.WriteFile(filepath.Join(recDir, "prelinked", name), []byte(body), 0o644)
			files[name] = work.SHA256([]byte(body))
		}
		meta, _ := json.Marshal(map[string]any{"kernel_sha256": kSum, "files": files})
		_ = os.WriteFile(filepath.Join(recDir, "prelinked/prelinked.json"), meta, 0o644)

		beforeSys, beforeRec := treeSnapshot(t, sysDir), treeSnapshot(t, recDir)
		defer makeTreeReadOnly(t, sysDir)()
		defer makeTreeReadOnly(t, recDir)()

		sysView, _ := diskimg.OpenReadOnlyView("system", sysDir)
		defer sysView.Close()
		recView, _ := diskimg.OpenReadOnlyView("recipe", recDir)
		defer recView.Close()

		stageDir := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpKernelLink, producer.Request{
			Views:    map[string]artifact.View{"system": sysView, "recipe": recView},
			StageDir: stageDir,
			Settings: producer.KernelLinkSettings{Group: "GROUP-UUID"},
		})
		if err != nil {
			t.Fatalf("OpKernelLink failed on read-only views: %v", err)
		}
		assertSnapshotsEqual(t, "system", beforeSys, treeSnapshot(t, sysDir))
		assertSnapshotsEqual(t, "recipe", beforeRec, treeSnapshot(t, recDir))
		if err := verifyStageMatchesDeclared(stageDir, declaredFromResult(res)); err != nil {
			t.Fatalf("OpKernelLink undeclared stage output: %v", err)
		}
	})

	t.Run("aot.install", func(t *testing.T) {
		scratchDir := t.TempDir()
		const uuid = "00112233445566778899aabbccddeeff"
		_ = os.WriteFile(filepath.Join(scratchDir, uuid+".aot"), []byte("aot-cache-payload"), 0o644)

		beforeScratch := treeSnapshot(t, scratchDir)
		defer makeTreeReadOnly(t, scratchDir)()

		sv, _ := diskimg.OpenReadOnlyView("scratch", scratchDir)
		defer sv.Close()

		stageDir := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpAOTInstall, producer.Request{
			Views:    map[string]artifact.View{"scratch": sv},
			StageDir: stageDir,
			Settings: producer.AOTInstallSettings{
				Programs: []producer.AOTProgram{{Path: "usr/bin/demo", UUID: uuid}},
			},
		})
		if err != nil {
			t.Fatalf("OpAOTInstall failed on read-only view: %v", err)
		}
		assertSnapshotsEqual(t, "scratch", beforeScratch, treeSnapshot(t, scratchDir))
		if err := verifyStageMatchesDeclared(stageDir, declaredFromResult(res)); err != nil {
			t.Fatalf("OpAOTInstall undeclared stage output: %v", err)
		}

		// Apply via disk/image and verify checkpoint.
		sysDir := t.TempDir()
		stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysDir, delta.DefaultIgnorePrefixes)
		if err != nil {
			t.Fatal(err)
		}
		led := delta.NewLedger("26B131", "25G342", "mbp92")
		led.AttachStock(stock)
		if err := diskimg.ApplyDelta(ctx, stageDir, sysDir, res.Delta, led, "aot-caches"); err != nil {
			t.Fatalf("ApplyDelta: %v", err)
		}
		if _, err := diskimg.VerifyPartCheckpoint(ctx, stock, sysDir, led); err != nil {
			t.Fatalf("VerifyPartCheckpoint: %v", err)
		}
	})

	t.Run("donor.tahoe.install", func(t *testing.T) {
		artDir := t.TempDir()
		payload := []byte("driverkit-cache-bytes")
		rel := "dyld_shared_cache_x86_64"
		_ = os.MkdirAll(filepath.Join(artDir, "payload/driverkit-cache"), 0o755)
		_ = os.WriteFile(filepath.Join(artDir, "payload/driverkit-cache", rel), payload, 0o644)
		man, _ := json.Marshal(map[string]any{
			"entries": []map[string]any{{
				"role": "driverkit-cache", "path": rel, "kind": "file",
				"sha256": work.SHA256(payload), "uid": 0, "gid": 0, "mode": "0644", "flags": "0",
			}},
		})
		_ = os.WriteFile(filepath.Join(artDir, "manifest.json"), man, 0o644)

		beforeArt := treeSnapshot(t, artDir)
		defer makeTreeReadOnly(t, artDir)()

		av, _ := diskimg.OpenReadOnlyView("artifact", artDir)
		defer av.Close()

		stageDir := t.TempDir()
		res, err := producer.Default().Run(ctx, producer.OpTahoeInstall, producer.Request{
			Views:    map[string]artifact.View{"artifact": av},
			StageDir: stageDir,
			Settings: producer.TahoeInstallSettings{Role: "driverkit-cache"},
		})
		if err != nil {
			t.Fatalf("OpTahoeInstall failed on read-only view: %v", err)
		}
		assertSnapshotsEqual(t, "artifact", beforeArt, treeSnapshot(t, artDir))
		if err := verifyStageMatchesDeclared(stageDir, declaredFromResult(res)); err != nil {
			t.Fatalf("OpTahoeInstall undeclared stage output: %v", err)
		}
		if plan, ok := res.Output.(*producer.TahoeInstallPlan); !ok || len(plan.Entries) != 1 {
			t.Fatalf("unexpected TahoeInstallPlan: %+v", res.Output)
		}
	})
}
