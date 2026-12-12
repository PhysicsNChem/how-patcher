package livetext

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/producers/inputs/apple27"
)

func TestTheRealRow(t *testing.T) {
	top, images, repair := os.Getenv("HAO_PARTS_TOP"), os.Getenv("HAO_PARTS_IMAGES"), os.Getenv("HAO_SHADER_REPAIR")
	if top == "" || images == "" || repair == "" {
		t.Skip("HAO_PARTS_TOP, HAO_PARTS_IMAGES or HAO_SHADER_REPAIR is not set")
	}
	store, err := artifact.OpenPinStore(top, "mbp92-26B131")
	if err != nil {
		t.Fatal(err)
	}
	row, _ := store.Find(Row)
	w := worker.Worker{
		Path:   repair,
		SHA256: workertest.SHA256(repair),
		Phases: []worker.Phase{{ID: "repair", Doing: "rewriting shaders for the HD 4000", Unit: "functions"}},
	}
	stage := t.TempDir()
	start := time.Now()
	ran, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		return apple27.Mounted(ctx, rep, t.TempDir(), filepath.Join(images, "filesystem.dmg"), func(sys *os.Root) error {
			return StageFromSystem(ctx, rep, row.Path(), sys, w, nil, stage)
		})
	})
	t.Logf("staged in %.2f s", time.Since(start).Seconds())
	if err != nil {
		t.Fatal(err, ran.Log)
	}
}
