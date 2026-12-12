package assemble

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	diskimg "github.com/lythka/hao/disk/image"
)

// stepAOT is the build's own step after the last recipe: the AOT caches made again for the programs recipes signed again.
const stepAOT = "aot caches"

// refreshAOT makes again, with the System's own generator, the AOT cache of every program aot-list names whose cache
// the runtime would not take: one a recipe signed again after the payload was installed, or one without a cache. Left as
// they were, the first boot makes them (Control Center's alone is 64 MB). The generator is x86_64 (Rosetta on an Apple
// silicon build Mac) and refuses a cache folder below one that is not root's, so it writes into a folder of root's and
// its files are put into the System unchanged; then every cache is looked at again. The survey and the generators run
// on every core.
func (a *assembler) refreshAOT(ctx context.Context, rep *work.Report) error {
	sys, err := a.root(ctx, "system")
	if err != nil {
		return err
	}
	rep.Phases(3)
	cpuProfile := strings.TrimSpace(a.config.AOTCPU)
	if cpuProfile == "" {
		return fmt.Errorf("AOT CPU profile (aot_cpu) is missing from kit configuration")
	}
	beforeRes, err := producer.Default().Run(ctx, producer.OpAOTLook, producer.Request{
		Report:   rep,
		Views:    map[string]artifact.View{"system": artifact.WrapRoot("system", sys)},
		Settings: producer.AOTLookSettings{CPU: cpuProfile},
	})
	if err != nil {
		return err
	}
	before := beforeRes.Output.(producer.AOTLookResult)
	a.cmd.say(before.Line)
	todo := append(append([]producer.AOTProgram{}, before.Stale...), before.Missing...)
	if len(todo) == 0 {
		return nil
	}
	for _, p := range todo {
		a.cmd.say(fmt.Sprintf("AOT cache of %s: %s", p.Path, p.Why))
	}
	if a.config.AOTWorkerPath == "" || a.config.AOTWorkerSHA256 == "" {
		return fmt.Errorf("AOT worker helper (aot_worker + aot_worker_sha256) is required in kit configuration")
	}
	if err := a.cmd.run(ctx, "arch", "-x86_64", "/usr/bin/true"); err != nil {
		return &work.Stop{What: "the AOT caches cannot be made on this Mac", Err: err,
			Why: "x86_64 programs do not run here: on a Mac with Apple silicon, Rosetta is not installed",
			Do:  []string{"Install Rosetta (softwareupdate --install-rosetta --agree-to-license), then build again."}}
	}
	scratch, err := rootScratch()
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	// Stage the System's generator and libhao dylibs into a plain scratch dir without SF_RESTRICTED: on a SIP-enabled
	// build Mac, executing an SF_RESTRICTED binary causes dyld to strip DYLD_LIBRARY_PATH and refuse @rpath expansion.
	toolDir, tool, err := stageAOTTool(sys)
	if err != nil {
		return err
	}
	defer os.RemoveAll(toolDir)
	mount := a.mounts["system"]
	var progs, uuids []string
	for _, p := range todo {
		progs = append(progs, filepath.Join(mount, p.Path))
		uuids = append(uuids, p.UUID)
	}
	if _, _, err := DispatchAOTHelper(ctx, producer.Default(), rep, a.config.AOTWorkerPath, a.config.AOTWorkerSHA256, producer.AOTHelperRequest{
		Tool:     tool,
		LibDir:   toolDir,
		CPU:      cpuProfile,
		Programs: progs,
		UUIDs:    uuids,
		Threads:  runtime.GOMAXPROCS(0),
	}, scratch); err != nil {
		return err
	}
	made := todo
	scratchView, err := diskimg.OpenReadOnlyView("scratch", scratch)
	if err != nil {
		return err
	}
	defer scratchView.Close()
	stageBase := a.work
	if stageBase == "" {
		stageBase = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(stageBase, "stage-aot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	instRes, err := producer.Default().Run(ctx, producer.OpAOTInstall, producer.Request{
		Report:   rep,
		Views:    map[string]artifact.View{"scratch": scratchView},
		StageDir: stageDir,
		Settings: producer.AOTInstallSettings{Programs: made},
	})
	if err != nil {
		return err
	}
	if err := diskimg.ApplyDelta(ctx, stageDir, mount, instRes.Delta, a.deltas, "aot-caches"); err != nil {
		return err
	}
	if err := a.writeDeltas(); err != nil {
		return err
	}
	afterRes, err := producer.Default().Run(ctx, producer.OpAOTLook, producer.Request{
		Report:   rep,
		Views:    map[string]artifact.View{"system": artifact.WrapRoot("system", sys)},
		Settings: producer.AOTLookSettings{CPU: cpuProfile},
	})
	if err != nil {
		return err
	}
	after := afterRes.Output.(producer.AOTLookResult)
	a.cmd.say(after.Line)
	if len(after.Stale)+len(after.Missing) > 0 {
		left := append(after.Stale, after.Missing...)
		return fmt.Errorf("%d AOT caches are still not the programs' after they were made again: %s (%s)", len(left), left[0].Path, left[0].Why)
	}
	return nil
}

// rootScratch is a new folder of root's whose every parent is root's and writable by no one else but with the sticky
// bit, which is what the generator asks of a cache folder.
func rootScratch() (string, error) {
	parent := "/private/var/tmp"
	if st, err := os.Stat(parent); err != nil || !st.IsDir() {
		parent = "/private/tmp"
	}
	return os.MkdirTemp(parent, "hao-aot-")
}

// stageAOTTool copies usr/libexec/hao and usr/lib/hao/libhao*.dylib from SRC into a private scratch folder as plain
// 0755 files without BSD flags (such as SF_RESTRICTED), so dyld loads the staged libhao dylibs beside the generator
// even on a SIP-enabled build Mac.
func stageAOTTool(src *os.Root) (dir, tool string, err error) {
	bin, err := src.ReadFile(producer.AOTToolRel)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", producer.AOTToolRel, err)
	}
	libDir, err := src.Open(producer.AOTLibDirRel)
	if err != nil {
		return "", "", fmt.Errorf("open %s: %w", producer.AOTLibDirRel, err)
	}
	entries, err := libDir.ReadDir(-1)
	libDir.Close()
	if err != nil {
		return "", "", fmt.Errorf("list %s: %w", producer.AOTLibDirRel, err)
	}
	dir, err = rootScratch()
	if err != nil {
		return "", "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	tool = filepath.Join(dir, "hao")
	if err = os.WriteFile(tool, bin, 0o755); err != nil {
		return "", "", err
	}
	foundLib := false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "libhao") || !strings.HasSuffix(name, ".dylib") {
			continue
		}
		info, ierr := src.Lstat(path.Join(producer.AOTLibDirRel, name))
		if ierr != nil || !info.Mode().IsRegular() {
			continue
		}
		data, rerr := src.ReadFile(path.Join(producer.AOTLibDirRel, name))
		if rerr != nil {
			err = fmt.Errorf("read %s/%s: %w", producer.AOTLibDirRel, name, rerr)
			return "", "", err
		}
		if err = os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			return "", "", err
		}
		if name == "libhao.dylib" {
			foundLib = true
		}
	}
	if !foundLib {
		err = fmt.Errorf("%s/libhao.dylib is missing", producer.AOTLibDirRel)
		return "", "", err
	}
	return dir, tool, nil
}

// preflightAOT verifies that the kit's staged hao AOT generator executes cleanly with its staged libhao dylibs before
// layout erases a disk or copies macOS 27's System.
func (a *assembler) preflightAOT(ctx context.Context) (bool, error) {
	hasRuntime := false
	for _, h := range a.config.Hooks {
		if isRuntimeEmbedHook(h.Name) {
			hasRuntime = true
			break
		}
	}
	if !hasRuntime {
		return false, nil
	}
	if a.config.AOTWorkerPath != "" || a.config.AOTWorkerSHA256 != "" {
		if a.config.AOTWorkerPath == "" || a.config.AOTWorkerSHA256 == "" {
			return false, &work.Stop{
				What: "the staged AOT worker helper configuration is incomplete",
				Why:  fmt.Sprintf("aot_worker=%q aot_worker_sha256=%q", a.config.AOTWorkerPath, a.config.AOTWorkerSHA256),
				Left: "nothing was erased or written",
				Do:   []string{"Stage the kit again with aot-worker built via make build, then build again."},
			}
		}
		workerPath := a.config.AOTWorkerPath
		if _, err := os.Stat(workerPath); err != nil && a.config.kitDir != "" {
			kitWorker := filepath.Join(a.config.kitDir, "assembly-source", filepath.Base(workerPath))
			if _, kerr := os.Stat(kitWorker); kerr == nil {
				workerPath = kitWorker
			}
		}
		st, err := os.Stat(workerPath)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			return false, &work.Stop{
				What: "the staged AOT worker helper is missing or not executable",
				Why:  fmt.Sprintf("%s: %v", workerPath, err),
				Left: "nothing was erased or written",
				Do:   []string{"Build aot-worker via make build and stage the kit again."},
				Err:  err,
			}
		}
		sum, err := work.HashFile(ctx, nil, workerPath, nil)
		if err != nil || sum != a.config.AOTWorkerSHA256 {
			return false, &work.Stop{
				What: "the staged AOT worker helper digest does not match kit.json",
				Why:  fmt.Sprintf("%s sha256=%s want=%s", workerPath, sum, a.config.AOTWorkerSHA256),
				Left: "nothing was erased or written",
				Do:   []string{"Stage the kit again from verified inputs, then build again."},
				Err:  err,
			}
		}
	}
	var candidates []string
	if a.config.Schema3 != nil {
		if art := a.config.Schema3.Artifacts["hao_runtime"]; art != "" {
			candidates = append(candidates, filepath.Join(art, "root"), art)
		}
		if gen := a.config.Schema3.Generated["hao-runtime"]; gen != "" {
			candidates = append(candidates, gen)
		}
	}
	if a.config.Overlays != nil && a.config.Overlays.Files != "" {
		candidates = append(candidates, a.config.Overlays.Files)
	}
	var filesRoot *os.Root
	for _, dir := range candidates {
		r, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		if _, err := r.Lstat(producer.AOTToolRel); err == nil {
			filesRoot = r
			break
		}
		r.Close()
	}
	if filesRoot == nil {
		return false, nil
	}
	defer filesRoot.Close()
	toolDir, tool, err := stageAOTTool(filesRoot)
	if err != nil {
		return false, &work.Stop{
			What: "the staged AOT cache generator is incomplete",
			Why:  err.Error(),
			Left: "nothing was erased or written",
			Do:   []string{"Stage the kit again from verified inputs, then build again."},
			Err:  err,
		}
	}
	defer os.RemoveAll(toolDir)
	env := map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C", "DYLD_LIBRARY_PATH": toolDir}
	if _, err := a.cmd.call(ctx, Call{Argv: []string{tool, "--defs-formats"}, Env: env, Capture: true}); err != nil {
		return false, &work.Stop{
			What: "the AOT cache generator cannot run on this Mac",
			Why:  err.Error(),
			Left: "nothing was erased or written",
			Do:   []string{"Verify Rosetta and the staged hao runtime libraries, then build again."},
			Err:  err,
		}
	}
	return true, nil
}

// DispatchAOTHelper runs the external aot-worker helper through the B2
// producer registry (OpHelperAOT) with its verified SHA-256 and phase/stop contract.
func DispatchAOTHelper(ctx context.Context, reg *producer.Registry, rep *work.Report, workerPath, workerSHA string, payload producer.AOTHelperRequest, outDir string) (*worker.Result, producer.Result, error) {
	w := worker.Worker{
		Path:   workerPath,
		SHA256: workerSHA,
		Phases: []worker.Phase{
			{ID: "translate", Doing: "translating programs for Intel", Unit: "programs"},
		},
		Stops: map[string]func(facts map[string]string) *work.Stop{
			"rosetta-missing": func(map[string]string) *work.Stop {
				return &work.Stop{
					What: "the AOT caches cannot be made on this Mac",
					Why:  "x86_64 programs do not run here: on a Mac with Apple silicon, Rosetta is not installed",
					Left: "nothing was written",
					Do:   []string{"Install Rosetta (softwareupdate --install-rosetta --agree-to-license), then build again."},
				}
			},
			"generator-failed": func(f map[string]string) *work.Stop {
				why := "the System's hao --aot failed"
				if prog := f["program"]; prog != "" {
					why = "the System's hao --aot failed for " + prog
				}
				return &work.Stop{
					What: "the AOT caches could not be generated",
					Why:  why,
					Left: "partial caches were removed",
					Do:   []string{"Start again. If it happens again, send a report: it is a fault in hao."},
				}
			},
		},
		CheckShare: 0.05,
	}
	return producer.RunHelper(ctx, reg, producer.OpHelperAOT, rep, w, payload, outDir)
}
