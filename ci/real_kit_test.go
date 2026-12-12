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
	asmName := os.Getenv("HAO_REAL_KIT_ASSEMBLY")
	if asmName == "" {
		asmName = "generic-26B131"
	}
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
	cfg, err := k.Render(assemble.Rendering{Local: filepath.Join(t.TempDir(), "local"), NoCryptexCache: true})
	if err != nil {
		t.Fatalf("kit.Render: %v", err)
	}
	if cfg.Schema3 == nil || cfg.Schema3.Plan == "" {
		t.Fatalf("rendered kit.json missing schema3 plan")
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
	aplan, err := (&assemble.Build{Config: cfg, Runner: assemble.System{}, CheckKit: assemble.Unchecked("proof"), VolGroup: "/bin/true"}).Plan()
	if err != nil {
		t.Fatalf("assemble.Build.Plan: %v", err)
	}
	for _, s := range aplan.Steps {
		t.Logf("assemble step: [%s] %s (%s)", s.Layer, s.ID, s.Name)
	}
}
