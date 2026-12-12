package metal27

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/producers/inputs/apple27"
)

func TestTheRealRow(t *testing.T) {
	top, images := os.Getenv("HAO_PARTS_TOP"), os.Getenv("HAO_PARTS_IMAGES")
	if top == "" || images == "" {
		t.Skip("HAO_PARTS_TOP or HAO_PARTS_IMAGES is not set")
	}
	other := t.TempDir()
	b, err := os.ReadFile(filepath.Join(top, pins))
	if err == nil {
		err = os.MkdirAll(filepath.Dir(filepath.Join(other, pins)), 0o755)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(other, pins), bytes.Replace(b, []byte(`"0578fc1a`), []byte(`"0078fc1a`), 1), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		repo string
		bad  bool
	}{{"another Metal", other, true}, {"staged", top, false}} {
		start := time.Now()
		stage := t.TempDir()
		_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			return apple27.Mounted(ctx, rep, t.TempDir(), filepath.Join(images, "rosetta.dmg"), func(root *os.Root) error {
				return StageFromRosetta(ctx, rep, tc.repo, root, stage)
			})
		})
		t.Logf("%s in %.2f s", tc.name, time.Since(start).Seconds())
		if tc.bad {
			if err == nil || !strings.Contains(err.Error(), "the checksum of Metal is") {
				t.Fatalf("another Metal: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}
