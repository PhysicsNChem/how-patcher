package ci_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	_ "github.com/lythka/hao/internal/register"
	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/kit"
	"github.com/lythka/hao/plan/kit/files"
	"github.com/lythka/hao/plan/place"
	"github.com/lythka/hao/plan/schema3"
)

func TestRealKitMakeAndRender(t *testing.T) {
	top := os.Getenv("HAO_REAL_KIT_TOP")
	if top == "" {
		t.Skip("set HAO_REAL_KIT_TOP to verify full kit.Make + assemble.ReadKit + CheckKit")
	}
	assemblies := []string{"mbp92-26B131", "generic-26B131", "dev-mbp92-26B131-beta-v0.0.1"}
	if single := os.Getenv("HAO_REAL_KIT_ASSEMBLY"); single != "" {
		assemblies = []string{single}
	}
	for _, asmName := range assemblies {
		t.Run(asmName, func(t *testing.T) {
			t.Parallel()
			verifyRealKit(t, top, asmName)
		})
	}
}

func verifyRealKit(t *testing.T, top, asmName string) {
	t.Helper()
	rows, err := place.OpenTree(top, asmName)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "kit")
	asmPath := filepath.Join(top, "profiles", asmName+".json")
	allPatches, err := schema3.Discover(filepath.Join(top, "patches"))
	if err != nil {
		t.Fatal(err)
	}
	digests := map[string]string{}
	for _, p := range allPatches {
		digests[p.ID] = strings.Repeat("a", 64)
	}
	plan := work.Plan{Layers: []work.Layer{{ID: "kit"}}, Steps: []work.Step{{ID: jobs.StepKit, Layer: "kit"}}}
	task := jobs.Begin(t.Context(), plan, func(r *jobs.Run) error {
		return r.Step(jobs.StepKit, func(ctx context.Context, rep *work.Report) error {
			return kit.Make(ctx, rep, kit.Config{
				Top:      top,
				Assembly: asmPath,
				Rows:     rows,
				Digests:  digests,
				Out:      out,
			})
		})
	})
	for range task.Events() {
	}
	if err := task.Wait(); err != nil {
		t.Fatalf("kit.Make: %v", err)
	}
	if err := files.CheckKit(out, false)(t.Context(), nil); err != nil {
		t.Fatalf("files.CheckKit: %v", err)
	}
	k, err := assemble.ReadKit(out)
	if err != nil {
		t.Fatalf("assemble.ReadKit: %v", err)
	}
	localDir := filepath.Join(t.TempDir(), "local")
	cfg, err := k.Render(assemble.Rendering{Local: localDir, NoCryptexCache: true})
	if err != nil {
		t.Fatalf("kit.Render: %v", err)
	}
	if cfg.Schema3 == nil || cfg.Schema3.Plan == "" {
		t.Fatalf("rendered kit.json missing schema3 plan")
	}
	// Verify registered AOT helper binary, SHA-256 digest, and target-derived CPU profile are rendered.
	if cfg.AOTWorkerPath == "" || cfg.AOTWorkerSHA256 == "" || cfg.AOTCPU == "" {
		t.Fatalf("rendered kit missing AOT helper wiring: path=%q sha256=%q cpu=%q", cfg.AOTWorkerPath, cfg.AOTWorkerSHA256, cfg.AOTCPU)
	}
	stagedWorker := filepath.Join(out, "assembly-source", "aot-worker")
	gotSum, err := work.HashFile(t.Context(), nil, stagedWorker, nil)
	if err != nil {
		t.Fatalf("hash staged aot-worker %s: %v", stagedWorker, err)
	}
	if gotSum != cfg.AOTWorkerSHA256 {
		t.Fatalf("staged aot-worker sha256 %s != kit.json aot_worker_sha256 %s", gotSum, cfg.AOTWorkerSHA256)
	}
	for _, want := range []string{"windowserver_filter_shim", "corespotlight_compat_shim", "hao_app"} {
		if p := cfg.Schema3.Artifacts[want]; p == "" {
			t.Errorf("missing staged schema3 artifact %q in %v", want, cfg.Schema3.Artifacts)
		} else if _, err := os.Stat(p); err != nil {
			t.Errorf("staged schema3 artifact %q (%s): %v", want, p, err)
		}
	}
	if cfg.Schema3.RepoRoot == "" {
		t.Errorf("missing staged schema3 repo_root")
	}
	b := &assemble.Build{Config: cfg, Runner: assemble.System{}, CheckKit: assemble.Unchecked("proof"), VolGroup: "/bin/true"}
	aplan, err := b.Plan()
	if err != nil {
		t.Fatalf("assemble.Build.Plan: %v", err)
	}
	if err := b.Preflight(t.Context()); err != nil {
		t.Fatalf("assemble.Build.Preflight: %v", err)
	}
	for _, s := range aplan.Steps {
		t.Logf("assemble step: [%s] %s (%s)", s.Layer, s.ID, s.Name)
	}
}
