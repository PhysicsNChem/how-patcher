package kit

import (
	"path/filepath"
	"testing"

	"github.com/lythka/hao/plan/recipe"
	"github.com/lythka/hao/plan/schema3"
)

func TestEmitSchema3PlanFromRepoTree(t *testing.T) {
	top, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "schema3-plan.json")
	m := &maker{
		Config: Config{Top: top},
		a:      assembly{Golden: "26B131", Donor: "25G342"},
		target: func() target {
			var tgt target
			tgt.Model = "MacBookPro9,2"
			tgt.Facts.GPU = []string{"intel-ivb"}
			tgt.Facts.Firmware = "none"
			return tgt
		}(),
		plan: &recipe.Plan{
			Steps: []recipe.Step{
				{Name: "darwin27-kernel", Stage: "oclp-hook"},
				{Name: "hd4000-planes", Stage: "oclp-hook"},
				{Name: "hao-opencore", Stage: "post"},
			},
		},
	}
	if err := m.emitSchema3Plan(out); err != nil {
		t.Fatalf("emitSchema3Plan: %v", err)
	}
	loaded, err := schema3.ReadPlanFile(out)
	if err != nil {
		t.Fatalf("ReadPlanFile: %v", err)
	}
	if len(loaded.Selected) == 0 {
		t.Fatalf("expected non-empty schema3 plan")
	}
	found := map[string]bool{}
	for _, e := range loaded.Selected {
		found[e.Patch.ID] = true
	}
	for _, id := range []string{"darwin27-kernel", "hd4000-planes", "hao-opencore"} {
		if !found[id] {
			t.Errorf("expected patch %q in emitted schema3 plan (got %v)", id, found)
		}
	}
}
