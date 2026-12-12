// Package metallib makes the rows hello_metallib_golden_gate and metallib_repairs_golden_gate: Golden Gate's own Metal
// libraries repaired for the HD 4000's compiler. They are read from macOS 27's System image, attached read-only. Which
// libraries each row has, and how each is repaired, is in the hao tree (src/cache/metallib/profiles). One run of hao's
// shader-repair worker (work/worker/shaderrepair) repairs them all; this package adds each row's SOURCES (the System
// library each repair replaces) and SHA256SUMS, and puts a row in its place only when it is what hao's rows say.
package metallib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/producers/metal/repair"
)

// Rows are the rows the step makes, in the order of their step.
var Rows = []string{"hello_metallib_golden_gate", "metallib_repairs_golden_gate"}

const (
	profiles = "metal/shaders/metallib/profiles"
	what     = "the repaired Metal libraries"
	again    = "Start again. If it happens again, send a report: it is a fault in hao."
)

// profile is the file in profiles that lists each row's libraries, one "RECIPE PATH" a line.
var profile = map[string]string{
	"hello_metallib_golden_gate":   "hello-golden-gate.txt",
	"metallib_repairs_golden_gate": "metallib-repairs-golden-gate.txt",
}

// recipes are the worker's profile for each recipe a line names: rewrite is the suite Setup Assistant's library is
// repaired with, golden-gate the one for the frameworks.
var recipes = map[string]string{"rewrite": "hello", "golden-gate": "golden-gate"}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	switch {
	case *errp == nil:
	case ctx.Err() != nil:
		*errp = context.Cause(ctx)
	case !errors.As(*errp, &s):
		*errp = work.StopFailed(what+" could not be made", *errp)
	}
}

// StageFromSystem repairs the requested metallib rows from a read-only repo root and mounted System root
// strictly into stageDir/<rowName>/..., writing SHA256SUMS, SOURCES, and build.json for each row.
func StageFromSystem(
	ctx context.Context,
	rep *work.Report,
	repoDir string,
	sys *os.Root,
	w worker.Worker,
	runWorker func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error),
	rows []string,
	commit string,
	stageDir string,
) error {
	return stageFromSystemWith(ctx, rep, repoDir, sys, w, runWorker, rows, commit, 0, stageDir)
}

func stageFromSystemWith(
	ctx context.Context,
	rep *work.Report,
	repoDir string,
	sys *os.Root,
	w worker.Worker,
	runWorker func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error),
	rows []string,
	commit string,
	threads int,
	stageDir string,
) (err error) {
	defer wrapErr(ctx, &err)
	if runWorker == nil {
		runWorker = func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error) {
			return w.Run(ctx, rep, req, out)
		}
	}
	type stagedPart struct {
		name string
		libs []shaderrepair.Library
	}
	var parts []stagedPart
	for _, name := range rows {
		if profile[name] == "" {
			return fmt.Errorf("hao's files have no list of libraries for %s", name)
		}
		libs, err := read(filepath.Join(repoDir, profiles, profile[name]), name)
		if err != nil {
			return &work.Stop{What: what + " cannot be made", Why: "hao's list of them cannot be used", Left: "nothing was put in place",
				Do: []string{"Send a report: it is a fault in this release of hao."}, Err: err}
		}
		parts = append(parts, stagedPart{name: name, libs: libs})
	}
	if len(parts) == 0 {
		return nil
	}
	if threads <= 0 {
		threads = min(runtime.NumCPU(), 16)
	}
	req := shaderrepair.Request{Threads: threads}
	for _, p := range parts {
		for _, l := range p.libs {
			req.Libraries = append(req.Libraries, shaderrepair.Library{Source: filepath.Join(sys.Name(), l.Path), Path: p.name + "/" + l.Path, Profile: l.Profile})
		}
	}
	res, err := runWorker(ctx, rep, w, req, stageDir)
	if err != nil {
		return err
	}
	sums := map[string]string{}
	for _, f := range res.Files {
		sums[f.Path] = f.SHA256
	}
	var add func(int64)
	if rep != nil {
		rep.Phase("checking", 0)
		add = rep.Add
	}
	sources := map[string]string{}
	for _, p := range parts {
		for _, l := range p.libs {
			sum, err := work.HashFile(ctx, sys, l.Path, add)
			if err != nil {
				return failed("a library of macOS 27 could not be read", err)
			}
			sources[l.Path] = sum
		}
	}
	for _, p := range parts {
		dir := filepath.Join(stageDir, p.name)
		var sumBuf, srcBuf strings.Builder
		for _, l := range p.libs {
			got, ok := sums[p.name+"/"+l.Path]
			if !ok {
				return failed(what+" are not all there", fmt.Errorf("the worker made no %s for %s", l.Path, p.name))
			}
			fmt.Fprintf(&sumBuf, "%s  %s\n", got, l.Path)
			fmt.Fprintf(&srcBuf, "%s  %s\n", sources[l.Path], l.Path)
		}
		for name, text := range map[string]string{"SHA256SUMS": sumBuf.String(), "SOURCES": srcBuf.String()} {
			if _, err := writeRecord(ctx, filepath.Join(dir, name), text); err != nil {
				return err
			}
		}
		if err := writeBuildRecord(ctx, dir, p.name, commit, w.SHA256, len(p.libs)); err != nil {
			return err
		}
	}
	return nil
}

func writeRecord(ctx context.Context, file, text string) (sum string, err error) {
	if sum, _, err = work.NewFile(ctx, nil, file, 0o644, strings.NewReader(text), nil); err == nil {
		err = os.Chmod(file, 0o644)
	}
	return sum, err
}

func writeBuildRecord(ctx context.Context, dir, rowName, commit, workerSHA string, nLibs int) error {
	rec := map[string]any{
		"unit":          "src/installer/hao-tui/work/metallib",
		"commit":        commit,
		"worker_sha256": workerSHA,
		"profile":       filepath.Join(profiles, profile[rowName]),
		"libraries":     nLibs,
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	_, err = writeRecord(ctx, filepath.Join(dir, "build.json"), string(b)+"\n")
	return err
}

// read is the list of libraries FILE gives the row ROW: "RECIPE PATH" lines, # for a comment.
func read(file, row string) ([]shaderrepair.Library, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var out []shaderrepair.Library
	for i, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		recipe, path, _ := strings.Cut(line, " ")
		path = strings.TrimSpace(path)
		if recipes[recipe] == "" || !filepath.IsLocal(path) || path != filepath.Clean(path) {
			return nil, fmt.Errorf("%s:%d: not a recipe the worker knows and a path in the System: %q", file, i+1, line)
		}
		out = append(out, shaderrepair.Library{Path: path, Profile: recipes[recipe]})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s names no library for %s", file, row)
	}
	return out, nil
}

// failed is ERR while making the rows, in a person's words.
func failed(why string, err error) error {
	return &work.Stop{What: what + " could not be made", Why: why, Left: "nothing was put in place", Do: []string{again}, Err: err}
}
