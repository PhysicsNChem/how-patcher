package livetext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
)

var mil = "program\n    " + rewrites[0][0] + " {\n        " + rewrites[1][0] + "\n    }\n"

type testEnv struct {
	rowDir string
	sysDir string
	repair func(ctx context.Context, rep *work.Report, source, out, want string) error
}

func fixture(t *testing.T, change func(sys string)) *testEnv {
	t.Helper()
	top, sys := t.TempDir(), t.TempDir()
	put := func(file, text string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	system := map[string]string{library: "apple library", detector + "/model.mil": mil, detector + "/weights/weight.bin": "w",
		detector + "/analytics/coremldata.bin": "a"}
	made := map[string]string{"MPSNDArray.metallib": "repaired", "detector/model.mil": strings.NewReplacer(rewrites[0][0], rewrites[0][1],
		rewrites[1][0], rewrites[1][1]).Replace(mil), "detector/weights/weight.bin": "w", "detector/analytics/coremldata.bin": "a"}
	record := map[string]any{"files": map[string]string{"LiveText.dylib": work.SHA256([]byte("ours"))},
		"inputs": map[string]any{"MPSNDArray.metallib": map[string]string{"source_sha256": work.SHA256([]byte(system[library]))}}}
	for rel, text := range made {
		record["files"].(map[string]string)[rel] = work.SHA256([]byte(text))
	}
	b, _ := json.Marshal(record)
	rowDir := filepath.Join(top, "row")
	put(filepath.Join(rowDir, "runtime/build.json"), string(b), 0o644)
	put(filepath.Join(rowDir, "runtime/LiveText.dylib"), "ours", 0o755)
	for rel, text := range system {
		put(filepath.Join(sys, rel), text, 0o644)
	}
	if change != nil {
		change(sys)
	}
	return &testEnv{
		rowDir: rowDir,
		sysDir: sys,
		repair: func(_ context.Context, _ *work.Report, source, out, want string) error {
			if source != filepath.Join(sys, library) {
				return errors.New("not the System's library: " + source)
			}
			if err := os.WriteFile(filepath.Join(out, "MPSNDArray.metallib"), []byte("repaired"), 0o600); err != nil || want != work.SHA256([]byte("repaired")) {
				return errors.Join(err, errors.New("what was made is not what this release expects"))
			}
			return nil
		},
	}
}

func (e *testEnv) stageIt(t *testing.T, ctx context.Context, stage string) error {
	t.Helper()
	sysRoot, err := os.OpenRoot(e.sysDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sysRoot.Close()
	_, err = workertest.Step(ctx, func(ctx context.Context, rep *work.Report) error {
		return stageFromSystemWith(ctx, rep, e.rowDir, sysRoot, e.repair, stage)
	})
	return err
}

func files(t *testing.T, dir string) (out []string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		out = append(out, strings.TrimPrefix(p, dir))
		return err
	})
	return out
}

func TestStaged(t *testing.T) {
	e := fixture(t, nil)
	stage := t.TempDir()
	if err := e.stageIt(t, context.Background(), stage); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(stage, "runtime/MPSNDArray.metallib"))
	if err != nil || string(got) != "repaired" {
		t.Fatalf("staged metallib = %q (%v)", got, err)
	}
	gotMil, err := os.ReadFile(filepath.Join(stage, "runtime/detector/model.mil"))
	if err != nil || !strings.Contains(string(gotMil), "diagnostic_bgra_hwc") {
		t.Fatalf("staged model.mil = %q (%v)", gotMil, err)
	}
}

func TestRefused(t *testing.T) {
	write := func(rel, text string) func(string) {
		return func(sys string) { _ = os.WriteFile(filepath.Join(sys, detector, rel), []byte(text), 0o644) }
	}
	for want, change := range map[string]func(string){
		"its MPSNDArray library is not the one": func(sys string) { _ = os.WriteFile(filepath.Join(sys, library), []byte("another"), 0o644) },
		`has 0 of "pixel_buffer`:                write("model.mil", "program\n"),
		`has 2 of "pixel_buffer`:                write("model.mil", mil+mil),
		"the text detector is different":        write("weights/weight.bin", "x"),
		"a link in the text detector: more":     func(sys string) { _ = os.Symlink("weights", filepath.Join(sys, detector, "more")) },
	} {
		e := fixture(t, change)
		before := files(t, e.rowDir)
		err := e.stageIt(t, context.Background(), t.TempDir())
		var s *work.Stop
		if !errors.As(err, &s) || !strings.Contains(s.Error()+": "+fmt.Sprint(s.Err), want) {
			t.Errorf("want %q, got %v", want, err)
		}
		if after := files(t, e.rowDir); !slices.Equal(before, after) {
			t.Errorf("%s: the row changed: %v", want, after)
		}
	}
	e := fixture(t, nil)
	repair := e.repair
	e.repair = func(ctx context.Context, rep *work.Report, source, out, _ string) error {
		return repair(ctx, rep, source, out, "another")
	}
	if err := e.stageIt(t, context.Background(), t.TempDir()); err == nil {
		t.Error("a repair that is not the pinned one should fail")
	}
}

func TestStopped(t *testing.T) {
	e := fixture(t, nil)
	ctx, stop := context.WithCancel(context.Background())
	e.repair = func(ctx context.Context, _ *work.Report, _, out, _ string) error {
		_ = os.WriteFile(filepath.Join(out, "MPSNDArray.metallib"), []byte("half"), 0o600)
		stop()
		<-ctx.Done()
		return context.Cause(ctx)
	}
	err := e.stageIt(t, ctx, t.TempDir())
	if !errors.Is(err, context.Canceled) && !errors.Is(err, work.ErrStopped) {
		t.Errorf("not the stop: %v", err)
	}
}
