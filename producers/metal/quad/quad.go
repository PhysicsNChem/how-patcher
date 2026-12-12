// Package quad makes the row metal_quad_runtime_golden_gate: OCLP's Intel GPU runtime with hao's quad and SIMD helpers
// added, and the HD 4000 compiler with its active-mask emitter repaired (src/cache/metallib/lib/quad_runtime.py). The
// quad-runtime worker (metal/shaders/quad-runtime, row quad_runtime) does both in one process with the compiler's own
// LLVM; here the compiler is signed ad hoc, SHA256SUMS is written, and the row takes its place only when it checks.
package quad

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/producers/edit/codesig"
)

const (
	// Row is the row the step makes; WorkerRow the worker that makes it.
	Row       = "metal_quad_runtime_golden_gate"
	WorkerRow = "quad_runtime"

	split    = "System/Library/Extensions/AppleIntelGraphicsShared.bundle/Contents/Resources/runtime.igil64.split"
	compiler = "System/Library/Extensions/AppleIntelHD4000GraphicsGLDriver.bundle/Contents/MacOS/iCBE.dylib"
	// OCLP's files in the row oclp_hardware, as src/cache/metallib/metallib quad_target names them
	llvm = "payload/13.2.1-25/System/Library/PrivateFrameworks/GPUCompiler.framework/Versions/3802/Libraries/libLLVM.dylib"
	from = "payload/11.7.10"
	what = "the HD 4000's GPU runtime"
)

// Request is what the worker is asked: OCLP's three files.
type Request struct {
	LLVM     string `json:"llvm"`
	Runtime  string `json:"runtime"`
	Compiler string `json:"compiler"`
}

// Phases are the worker's phases in the app's words.
var Phases = []worker.Phase{{ID: "check", Doing: "checking OCLP's graphics files"}, {ID: "assemble", Doing: "assembling the GPU helpers", Unit: "helpers"},
	{ID: "write", Doing: "writing the GPU runtime"}}

// Stops are the words for the worker's own stop. OCLP's files are the ones the release names, so one the worker
// refuses was changed after it was made.
var Stops = map[string]func(map[string]string) *work.Stop{
	"input-differs": func(f map[string]string) *work.Stop {
		return &work.Stop{What: "OCLP's Intel graphics files are not the ones hao knows", Why: strings.TrimSpace(f["file"] + ": " + f["reason"] + " " + f["helper"] + f["symbol"]),
			Left: "nothing was put in place", Do: []string{"Start again: hao makes OCLP's part again when it is not the right one."}}
	},
}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	if *errp != nil && ctx.Err() != nil {
		*errp = context.Cause(ctx)
	} else if *errp != nil && !errors.As(*errp, &s) {
		*errp = work.StopFailed(what+" could not be made", *errp)
	}
}

func workerRunner(path, sha string) func(ctx context.Context, rep *work.Report, r Request, out string) (map[string]string, error) {
	return func(ctx context.Context, rep *work.Report, r Request, out string) (map[string]string, error) {
		res, err := worker.Worker{Path: path, SHA256: sha, Phases: Phases, Stops: Stops}.Run(ctx, rep, r, out)
		if err != nil {
			return nil, err
		}
		sums := map[string]string{}
		for _, f := range res.Files {
			sums[f.Path] = f.SHA256
		}
		return sums, nil
	}
}

// Stage builds the HD 4000 quad GPU runtime + signed iCBE.dylib + SHA256SUMS into stageDir
// using read-only inputs from oclpDir and the verified worker binary at workerPath.
func Stage(ctx context.Context, rep *work.Report, oclpDir, workerPath, workerSHA, stageDir string) (err error) {
	defer wrapErr(ctx, &err)
	if len(workerSHA) != 64 {
		return fmt.Errorf("hao's files have no checksum for %s", WorkerRow)
	}
	return stageWith(ctx, rep, oclpDir, stageDir, workerRunner(workerPath, workerSHA), nil)
}

func stageWith(
	ctx context.Context,
	rep *work.Report,
	oclpDir, stageDir string,
	runFn func(ctx context.Context, rep *work.Report, r Request, out string) (map[string]string, error),
	reserveFn func([]byte) ([]byte, error),
) error {
	out, err := os.MkdirTemp(filepath.Dir(stageDir), "quad-worker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(out)
	made, err := runFn(ctx, rep, Request{filepath.Join(oclpDir, llvm), filepath.Join(oclpDir, from, split), filepath.Join(oclpDir, from, compiler)}, out)
	if err != nil {
		return err
	}
	icbe := filepath.Join(out, filepath.Base(compiler))
	if outb, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-f", "-s", "-", icbe).CombinedOutput(); err != nil {
		return fmt.Errorf("codesign: %w: %s", err, strings.TrimSpace(string(outb)))
	}
	b, err := os.ReadFile(icbe)
	if err == nil {
		if reserveFn != nil {
			b, err = reserveFn(b)
		} else {
			b, err = codesig.Reserve(b)
		}
	}
	if err == nil {
		err = errors.Join(os.WriteFile(icbe, b, 0o755), os.Chmod(icbe, 0o755), os.Chmod(filepath.Join(out, filepath.Base(split)), 0o644))
	}
	if err != nil {
		return err
	}
	sums := made[filepath.Base(split)] + "  " + split + "\n" + work.SHA256(b) + "  " + compiler + "\n"
	for _, rel := range []string{split, compiler} {
		dst := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(out, filepath.Base(rel)), dst); err != nil {
			return err
		}
	}
	file := filepath.Join(stageDir, "SHA256SUMS")
	return errors.Join(os.WriteFile(file, []byte(sums), 0o644), os.Chmod(file, 0o644))
}
