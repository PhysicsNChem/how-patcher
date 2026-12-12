package quad

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
)

func TestTheRealRow(t *testing.T) {
	top := os.Getenv("HAO_PARTS_TOP")
	if top == "" {
		t.Skip("HAO_PARTS_TOP is not set")
	}
	readPin := func(rel string) (sha, p string) {
		raw, err := os.ReadFile(filepath.Join(top, rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			f := strings.Fields(line)
			if len(f) >= 2 {
				return f[0], filepath.Join(top, f[1])
			}
		}
		t.Fatalf("no pin line in %s", rel)
		return "", ""
	}
	_, oclpPath := readPin("release/inputs/common/oclp_hardware")
	workerSHA, workerPath := readPin("release/inputs/common/" + WorkerRow)
	stage := t.TempDir()
	start := time.Now()
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		return Stage(ctx, rep, oclpPath, workerPath, workerSHA, stage)
	})
	t.Logf("staged in %.2f s", time.Since(start).Seconds())
	if err != nil {
		t.Fatal(err)
	}
}
