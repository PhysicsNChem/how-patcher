package quad

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
)

func firstFatSlice(data []byte) []byte {
	be := binary.BigEndian
	off := be.Uint32(data[16:20])
	ln := be.Uint32(data[20:24])
	return data[off : off+ln]
}

func fixture(t *testing.T, made string) (runFn func(context.Context, *work.Report, Request, string) (map[string]string, error), wantSums string, runs *int) {
	t.Helper()
	fat, err := os.ReadFile("../../edit/codesig/testdata/corpus/macho/fat-x86_64-arm64e")
	if err != nil {
		t.Fatal(err)
	}
	program := firstFatSlice(fat)
	icbe := filepath.Join(t.TempDir(), "iCBE.dylib")
	if err := os.WriteFile(icbe, program, 0o644); err != nil {
		t.Fatal(err)
	}
	if outb, err := exec.Command("/usr/bin/codesign", "-f", "-s", "-", icbe).CombinedOutput(); err != nil {
		t.Skip("codesign:", err, string(outb))
	}
	signed, _ := os.ReadFile(icbe)
	wantSums = work.SHA256([]byte("runtime")) + "  " + split + "\n" + work.SHA256(signed) + "  " + compiler + "\n"
	runs = new(int)
	runFn = func(_ context.Context, _ *work.Report, r Request, out string) (map[string]string, error) {
		*runs++
		if r.LLVM != "/oclp/"+llvm || r.Runtime != "/oclp/"+from+"/"+split || r.Compiler != "/oclp/"+from+"/"+compiler {
			return nil, errors.New("not OCLP's files")
		}
		b := []byte("runtime")
		if made != "" {
			b = []byte(made)
		}
		return map[string]string{"runtime.igil64.split": work.SHA256(b)},
			errors.Join(os.WriteFile(filepath.Join(out, "runtime.igil64.split"), b, 0o600), os.WriteFile(filepath.Join(out, "iCBE.dylib"), program, 0o600))
	}
	return runFn, wantSums, runs
}

func TestStaged(t *testing.T) {
	runFn, wantSums, runs := fixture(t, "")
	stage := filepath.Join(t.TempDir(), "stage")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		return stageWith(ctx, rep, "/oclp", stage, runFn, func(b []byte) ([]byte, error) { return b, nil })
	})
	if err != nil || *runs != 1 {
		t.Fatal(err, *runs)
	}
	gotSums, err := os.ReadFile(filepath.Join(stage, "SHA256SUMS"))
	if err != nil || string(gotSums) != wantSums {
		t.Fatalf("SHA256SUMS = %q (%v), want %q", gotSums, err, wantSums)
	}
}

func TestRefused(t *testing.T) {
	runFn, _, _ := fixture(t, "")
	stage := filepath.Join(t.TempDir(), "stage")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		return stageWith(ctx, rep, "/elsewhere", stage, runFn, func(b []byte) ([]byte, error) { return b, nil })
	})
	if err == nil {
		t.Error("expected worker refusal for wrong OCLP path")
	}
	err = Stage(context.Background(), nil, "/oclp", "/worker", "badsha", stage)
	if err == nil || !strings.Contains(fmt.Sprint(err, errors.Unwrap(err)), WorkerRow) {
		t.Errorf("bad worker sha: %v", err)
	}
}
