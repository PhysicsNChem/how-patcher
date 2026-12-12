package metallib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/producers/metal/repair"
)

var libs = map[string][]string{
	"hello_metallib_golden_gate": {"System/Library/PrivateFrameworks/S.framework/Versions/A/Resources/default.metallib"},
	"metallib_repairs_golden_gate": {"System/Library/Frameworks/M.framework/Versions/A/Resources/default.metallib",
		"System/Library/Frameworks/M.framework/Versions/A/Resources/more/C.metallib"},
}

func repaired(b []byte) []byte { return append([]byte("repaired "), b...) }

type testEnv struct {
	top   string
	sys   string
	w     worker.Worker
	rows  []string
	run   func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error)
	stage string
}

func fixture(t *testing.T) *testEnv {
	t.Helper()
	top := t.TempDir()
	sys := filepath.Join(t.TempDir(), "system")
	for name, text := range map[string]string{
		"metal/shaders/metallib/profiles/hello-golden-gate.txt": "# the hello\nrewrite " + libs["hello_metallib_golden_gate"][0] + "\n",
		"metal/shaders/metallib/profiles/metallib-repairs-golden-gate.txt": "golden-gate " + libs["metallib_repairs_golden_gate"][0] +
			"\ngolden-gate " + libs["metallib_repairs_golden_gate"][1] + "\n",
	} {
		writeFile(t, filepath.Join(top, name), text)
	}
	for _, row := range Rows {
		for i, l := range libs[row] {
			writeFile(t, filepath.Join(sys, l), fmt.Sprintf("%s library %d", row, i))
		}
	}
	store := artifact.MapRowStore{
		shaderrepair.Row: {RowName: shaderrepair.Row, RowPath: filepath.Join(top, "store/artifacts/worker/shader-repair"), RowSHA256: strings.Repeat("a", 64)},
	}
	w, err := shaderrepair.New(store)
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{top: top, sys: sys, w: w, rows: Rows, run: stand(nil), stage: t.TempDir()}
}

func writeFile(t *testing.T, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
}

func stand(seen *shaderrepair.Request) func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error) {
	return func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error) {
		r := req.(shaderrepair.Request)
		if seen != nil {
			*seen = r
		}
		if w.SHA256 != strings.Repeat("a", 64) || !strings.HasSuffix(w.Path, "store/artifacts/worker/shader-repair") {
			return nil, fmt.Errorf("the worker %s %s", w.Path, w.SHA256)
		}
		res := &worker.Result{Counts: map[string]int64{"libraries": int64(len(r.Libraries))}}
		for _, l := range r.Libraries {
			data, err := os.ReadFile(l.Source)
			if err != nil {
				return nil, err
			}
			file := filepath.Join(out, l.Path)
			for dir := filepath.Dir(file); dir != out; dir = filepath.Dir(dir) {
				if err := errors.Join(os.MkdirAll(dir, 0o755), os.Chmod(dir, 0o755)); err != nil {
					return nil, err
				}
			}
			if err := errors.Join(os.WriteFile(file, repaired(data), 0o644), os.Chmod(file, 0o644)); err != nil {
				return nil, err
			}
			res.Files = append(res.Files, worker.File{Path: l.Path, Size: int64(len(data)) + 9, SHA256: work.SHA256(repaired(data))})
		}
		return res, nil
	}
}

func (e *testEnv) stageIt(t *testing.T, threads int) (*workertest.Ran, error) {
	t.Helper()
	sysRoot, err := os.OpenRoot(e.sys)
	if err != nil {
		t.Fatal(err)
	}
	defer sysRoot.Close()
	return workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		return stageFromSystemWith(ctx, rep, e.top, sysRoot, e.w, e.run, e.rows, "c0ffee", threads, e.stage)
	})
}

func TestBothRowsFromOneRunOfTheWorker(t *testing.T) {
	e := fixture(t)
	var req shaderrepair.Request
	e.run = stand(&req)
	old := syscall.Umask(0o077)
	_, err := e.stageIt(t, 3)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range req.Libraries {
		if !strings.HasPrefix(l.Source, e.sys+"/") {
			t.Errorf("%s is not in the System", l.Source)
		}
		got = append(got, l.Profile+" "+l.Path)
	}
	want := []string{"hello hello_metallib_golden_gate/" + libs["hello_metallib_golden_gate"][0],
		"golden-gate metallib_repairs_golden_gate/" + libs["metallib_repairs_golden_gate"][0],
		"golden-gate metallib_repairs_golden_gate/" + libs["metallib_repairs_golden_gate"][1]}
	if !slices.Equal(got, want) || req.Threads != 3 {
		t.Errorf("%d threads\n%q\nwant\n%q", req.Threads, got, want)
	}
	for _, name := range Rows {
		dir := filepath.Join(e.stage, name)
		var record map[string]any
		b, err := os.ReadFile(filepath.Join(dir, "build.json"))
		if err == nil {
			err = json.Unmarshal(b, &record)
		}
		if err != nil || record["commit"] != "c0ffee" || record["worker_sha256"] != strings.Repeat("a", 64) {
			t.Errorf("%s: the record %v %v", name, record, err)
		}
		if st, err := os.Stat(filepath.Join(dir, "SOURCES")); err != nil || st.Mode().Perm() != 0o644 {
			t.Errorf("%s: SOURCES %v %v", name, st, err)
		}
		if st, err := os.Stat(filepath.Join(dir, "SHA256SUMS")); err != nil || st.Mode().Perm() != 0o644 {
			t.Errorf("%s: SHA256SUMS %v %v", name, st, err)
		}
	}
}

func TestOnlyTheRowsAsked(t *testing.T) {
	e := fixture(t)
	e.rows = Rows[1:]
	var req shaderrepair.Request
	e.run = stand(&req)
	if _, err := e.stageIt(t, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(e.stage, Rows[0])); !errors.Is(err, fs.ErrNotExist) || len(req.Libraries) != 2 {
		t.Errorf("%v %d", err, len(req.Libraries))
	}
}

func TestMissingWorkerOutputIsRefused(t *testing.T) {
	e := fixture(t)
	honest := stand(nil)
	e.run = func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error) {
		res, err := honest(ctx, rep, w, req, out)
		if err != nil {
			return nil, err
		}
		res.Files = res.Files[:len(res.Files)-1]
		return res, nil
	}
	_, err := e.stageIt(t, 2)
	var s *work.Stop
	if !errors.As(err, &s) || s.Why != what+" are not all there" {
		t.Fatalf("%v", err)
	}
}

func TestAListTheWorkerCannotUseIsRefusedFirst(t *testing.T) {
	for _, line := range []string{"lower System/a.metallib", "golden-gate ../a.metallib", "golden-gate /System/a.metallib", "# nothing"} {
		e := fixture(t)
		writeFile(t, filepath.Join(e.top, profiles, "metallib-repairs-golden-gate.txt"), line+"\n")
		e.run = func(context.Context, *work.Report, worker.Worker, any, string) (*worker.Result, error) {
			t.Error("the worker ran")
			return nil, errors.New("no")
		}
		_, err := e.stageIt(t, 2)
		var s *work.Stop
		if !errors.As(err, &s) || s.Why != "hao's list of them cannot be used" {
			t.Errorf("%s: %v", line, err)
		}
	}
}
