package jobs

import (
	"github.com/lythka/hao/core/work"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestTimingKeeperSaveEMAAndApply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build-timings.json")

	// Missing file yields empty Timings cleanly.
	if got := LoadTimings(path); len(got.Steps) != 0 {
		t.Fatalf("expected empty timings for missing file, got %v", got.Steps)
	}

	// First run: records Done steps & spans, ignores Failed/Kept steps.
	k1 := NewTimingKeeper(path)
	k1.Event(work.End{Step: "kit", State: work.Done, Metrics: &work.Metrics{WallSec: 40.0}})
	k1.Event(work.End{Step: "assemble-image", State: work.Failed, Metrics: &work.Metrics{WallSec: 999.0}})
	k1.Event(work.End{Step: "verify-image", State: work.Kept, Metrics: &work.Metrics{WallSec: 5.0}})
	k1.Event(work.Span{Step: "kit", Substep: "kit:Making overlays", State: work.Done, Metrics: &work.Metrics{WallSec: 10.0}})
	if err := k1.Close(); err != nil {
		t.Fatalf("k1.Close: %v", err)
	}

	t1 := LoadTimings(path)
	if t1.Steps["kit"] != 40.0 || t1.Steps["kit:Making overlays"] != 10.0 {
		t.Fatalf("unexpected first-run timings: %v", t1.Steps)
	}
	if _, bad := t1.Steps["assemble-image"]; bad {
		t.Fatal("failed step must not be saved to build-timings.json")
	}
	if _, bad := t1.Steps["verify-image"]; bad {
		t.Fatal("kept step must not be saved to build-timings.json")
	}

	// Second run: EMA 0.5*40 + 0.5*20 = 30.0.
	k2 := NewTimingKeeper(path)
	k2.Event(work.End{Step: "kit", State: work.Done, Metrics: &work.Metrics{WallSec: 20.0}})
	if err := k2.Close(); err != nil {
		t.Fatalf("k2.Close: %v", err)
	}
	t2 := LoadTimings(path)
	if math.Abs(t2.Steps["kit"]-30.0) > 0.01 {
		t.Fatalf("EMA kit = %v, want 30.0", t2.Steps["kit"])
	}

	// ApplyToPlan converts seconds -> minutes.
	plan := work.Plan{Steps: []work.Step{{ID: "kit", Weight: 10.0}, {ID: "other", Weight: 5.0}}}
	t2.ApplyToPlan(&plan)
	if math.Abs(plan.Steps[0].Weight-0.5) > 0.001 || plan.Steps[1].Weight != 5.0 {
		t.Fatalf("ApplyToPlan weights = [%v, %v], want [0.5, 5.0]", plan.Steps[0].Weight, plan.Steps[1].Weight)
	}

	// Corrupt file must never crash LoadTimings.
	if err := os.WriteFile(path, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LoadTimings(path); len(got.Steps) != 0 {
		t.Fatalf("expected empty timings for corrupt file, got %v", got.Steps)
	}
}
