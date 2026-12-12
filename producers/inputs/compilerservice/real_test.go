package compilerservice

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
)

func TestTheRealRow(t *testing.T) {
	top := os.Getenv("HAO_PARTS_TOP")
	if top == "" {
		t.Skip("HAO_PARTS_TOP is not set")
	}
	store, err := artifact.OpenPinStore(top, "mbp92-26B131")
	if err != nil {
		t.Fatal(err)
	}
	oclp, _ := store.Find("oclp_hardware")
	row, _ := store.Find(Row)
	badRow := t.TempDir()
	b, err := os.ReadFile(filepath.Join(row.Path(), "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRow, "build.json"), bytes.Replace(b, []byte(`"ee961255`), []byte(`"0e961255`), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, err := Stage(ctx, rep, badRow, oclp.Path(), t.TempDir())
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "did not come out") {
		t.Fatalf("another service: %v", err)
	}
	stage := t.TempDir()
	start := time.Now()
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, err := Stage(ctx, rep, row.Path(), oclp.Path(), stage)
		return err
	})
	t.Logf("staged in %.2f s", time.Since(start).Seconds())
	if err != nil {
		t.Fatal(err)
	}
}
