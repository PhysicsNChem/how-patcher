package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
)

func fakeCryptexTool(_ context.Context, cmd string, args ...string) ([]byte, error) {
	switch cmd {
	case "/usr/bin/chflags":
		return nil, nil
	case "/bin/cp":
		b, err := os.ReadFile(args[1])
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[2], b, 0o600)
	case "/usr/bin/ditto":
		b, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[1], b, 0o644)
	}
	return nil, errors.New("unexpected command: " + cmd)
}

func TestApplyCryptexPrepareAndSealPlans(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	sysMount := filepath.Join(base, "system")
	preMount := filepath.Join(base, "preboot")
	dataMount := filepath.Join(base, "data")
	const group = "11111111-2222-3333-4444-555555555555"

	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(filepath.Join(sysMount, cryptexVersionPlist), "<plist>26B131</plist>")
	write(filepath.Join(sysMount, "usr/lib/libfolded.dylib"), "stock-provider")
	current := filepath.Join(preMount, group, "cryptex1/current")
	for name, body := range map[string]string{"os.dmg": "old-os", "os.clone.dmg": "old-os", "app.dmg": "old-app"} {
		write(filepath.Join(current, name), body)
	}

	stock, err := delta.SnapshotRoot(ctx, delta.PartSystem, "26B131", sysMount, delta.DefaultIgnorePrefixes)
	if err != nil {
		t.Fatal(err)
	}
	led := delta.NewLedger("26B131", "25G342", "mbp92")
	led.AttachStock(stock)

	// 1. ApplyCryptexPreparePlan
	prepStage := t.TempDir()
	const recRel = "System/Library/CoreServices/golden-gate-userspace.json"
	prepRec := `{"phase":"prepare"}`
	write(filepath.Join(prepStage, recRel), prepRec)
	prepPlan := &producer.CryptexPreparePlan{
		Group: group,
		PrebootVersionTargets: []string{
			group + "/" + cryptexVersionPlist,
			group + "/boot/" + cryptexVersionPlist,
			group + "/cryptex1/current/SystemVersion.plist",
		},
	}
	prepDelta := &delta.Delta{
		Part: delta.PartSystem,
		Entries: []delta.Entry{{
			Path:   recRel,
			Kind:   delta.KindFile,
			SHA256: work.SHA256([]byte(prepRec)),
			Size:   int64(len(prepRec)),
			Mode:   "0644",
			Reason: "prepare record",
		}},
	}
	if err := ApplyCryptexPreparePlan(ctx, prepStage, sysMount, preMount, "", nil, fakeCryptexTool, prepPlan, prepDelta, led, "golden-gate-userspace"); err != nil {
		t.Fatalf("ApplyCryptexPreparePlan: %v", err)
	}
	for _, rel := range prepPlan.PrebootVersionTargets {
		got, err := os.ReadFile(filepath.Join(preMount, rel))
		if err != nil || string(got) != "<plist>26B131</plist>" {
			t.Fatalf("Preboot %s: got %q err=%v", rel, got, err)
		}
	}

	// 2. ApplyCryptexSealPlan
	sealStage := t.TempDir()
	finalRec := `{"phase":"sealed"}`
	foldRec := `{"folded":true}`
	manifestBody := `{"files":{}}`
	const foldRel = "System/Library/CoreServices/golden-gate-shared-cache.json"
	const manRel = "private/var/db/hao/manifests/shared-cache-family.json"
	write(filepath.Join(sealStage, "preboot/os.dmg"), "new-sealed-os")
	write(filepath.Join(sealStage, "preboot/app.dmg"), "new-sealed-app")
	write(filepath.Join(sealStage, recRel), finalRec)
	write(filepath.Join(sealStage, foldRel), foldRec)
	write(filepath.Join(sealStage, "data", manRel), manifestBody)

	sealPlan := &producer.CryptexSealPlan{
		Group:         group,
		OSImageStage:  "preboot/os.dmg",
		AppImageStage: "preboot/app.dmg",
		DataWrites:    []string{manRel},
		RetirePaths:   []string{"usr/lib/libfolded.dylib"},
	}
	sealDelta := &delta.Delta{
		Part: delta.PartSystem,
		Entries: []delta.Entry{
			{Path: recRel, Kind: delta.KindFile, SHA256: work.SHA256([]byte(finalRec)), Size: int64(len(finalRec)), Mode: "0644", Reason: "sealed record"},
			{Path: foldRel, Kind: delta.KindFile, SHA256: work.SHA256([]byte(foldRec)), Size: int64(len(foldRec)), Mode: "0644", Reason: "fold record"},
			{Path: "usr/lib/libfolded.dylib", Verb: delta.VerbRemoved, Reason: "retired provider"},
		},
	}
	if err := ApplyCryptexSealPlan(ctx, nil, sealStage, sysMount, preMount, "", dataMount, "", nil, fakeCryptexTool, sealPlan, sealDelta, led, "golden-gate-shared-cache-install"); err != nil {
		t.Fatalf("ApplyCryptexSealPlan: %v", err)
	}

	for name, want := range map[string]string{"os.dmg": "new-sealed-os", "os.clone.dmg": "new-sealed-os", "app.dmg": "new-sealed-app"} {
		got, err := os.ReadFile(filepath.Join(current, name))
		if err != nil || string(got) != want {
			t.Fatalf("Preboot %s: got %q want %q err=%v", name, got, want, err)
		}
	}
	link, err := os.Readlink(filepath.Join(preMount, "Cryptexes/Rosetta/System/Library/dyld"))
	if err != nil || link != "../../../OS/System/Library/dyld" {
		t.Fatalf("Rosetta alias: got %q err=%v", link, err)
	}
	if _, err := os.Lstat(filepath.Join(sysMount, "usr/lib/libfolded.dylib")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired provider still exists: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dataMount, manRel)); err != nil || string(got) != manifestBody {
		t.Fatalf("Data manifest: got %q err=%v", got, err)
	}
	// Checkpoint verification MUST pass with zero unexplained diffs on System!
	if _, err := VerifyPartCheckpoint(ctx, stock, sysMount, led); err != nil {
		t.Fatalf("VerifyPartCheckpoint failed after ApplyCryptexSealPlan: %v", err)
	}
}
