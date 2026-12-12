package metallib

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/metal/repair"
)

func TestTheRealRows(t *testing.T) {
	top, sysDir := os.Getenv("HAO_METALLIB_TOP"), os.Getenv("HAO_METALLIB_SYSTEM")
	if top == "" || sysDir == "" {
		t.Skip("HAO_METALLIB_TOP or HAO_METALLIB_SYSTEM is not set")
	}
	raw, err := os.ReadFile(filepath.Join(top, "release/inputs/common", shaderrepair.Row))
	if err != nil {
		t.Fatal(err)
	}
	var workerSHA, workerPath string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if f := strings.Fields(line); len(f) >= 2 {
			workerSHA, workerPath = f[0], filepath.Join(top, f[1])
			break
		}
	}
	store := artifact.MapRowStore{
		shaderrepair.Row: {RowName: shaderrepair.Row, RowPath: workerPath, RowSHA256: workerSHA},
	}
	w, err := shaderrepair.New(store)
	if err != nil {
		t.Fatal(err)
	}
	sysRoot, err := os.OpenRoot(sysDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sysRoot.Close()
	stage := t.TempDir()
	start := time.Now()
	_, err = work.RunStepWith(context.Background(), work.StepID("make:"+Rows[0]), nil, func(ctx context.Context, rep *work.Report) error {
		return StageFromSystem(ctx, rep, top, sysRoot, w, nil, Rows, "test", stage)
	})
	t.Logf("staged in %.2f s", time.Since(start).Seconds())
	if err != nil {
		t.Fatal(err)
	}
}
