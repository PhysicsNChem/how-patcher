package assemble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/kit/files"
	"github.com/lythka/hao/plan/schema3"
)

// Layer is one layer of the image: a step of the build with a fixed place.
type Layer struct {
	Name string // golden-image.py's name; build.json and the rules for resuming use it
	Says string // its name for a person
	Why  string
}

// Layers is the fixed order of every image, the same for both targets. The base layers are the same for every set; the
// recipes and posts are the set's, in its order.
var Layers = []Layer{
	{"layout", "Disk layout", "the target (new raw image, or an eligible whole disk): GPT, one APFS container, its System volume"},
	{"golden-system", "macOS 27 System", "the macOS 27 System itself, copied from the build's filesystem.dmg while it is the only volume"},
	{"group-volumes", "Volumes", "Data grouped with System, then Preboot, Recovery and VM volumes; the ESP mounted"},
	{"golden-finalize", "Intel drivers and kernel", "Data template and firmlinks (27's own); Tahoe Extensions + KDK Intel kexts, because 27 " +
		"has no Intel drivers; the Darwin 27 x86_64 kernel file, which the hardware overlay checks; Tahoe native roots " +
		"(x86_64 code 27 lacks)"},
	{"boot-and-esp", "Start-up files and OpenCore", "Tahoe's Intel Preboot and Recovery files, because 27 has none; the generated OpenCore ESP"},
	{"hardware", "Graphics, Wi-Fi, audio", "OCLP's legacy hardware overlay (HD 4000 Metal/OpenGL, wireless, audio) over all of the above"},
	{"recipes", "Fixes", "the set's oclp-hook recipes in set order"},
	{"cache-build", "Shared cache, built", "build and verify the shared cache from prepared target inputs; resumable"},
	{"cache-install", "Shared cache, installed", "install the verified cache and finish the remaining recipes; not resumable"},
	{"snapshot", "Start-up snapshot", "Preboot update, bless and the System snapshot"},
	{"posts", "Settings after the snapshot", "the set's post recipes in set order, System read-only (OpenCore config, dev access)"},
	{"efi-bundle", "OpenCore, exported", "the final ESP exported with a manifest for installation after restore"},
}

// groupLayer is the layer that makes Data and the other volumes: a run that starts after it needs no VolGroup.
var groupLayer = slices.IndexFunc(Layers, func(l Layer) bool { return l.Name == "group-volumes" })

// layerFunc does one layer.
type layerFunc func(a *assembler, ctx context.Context, rep *work.Report) error

// layerFuncs is each layer's work, put here by the file that has it.
var layerFuncs = map[string]layerFunc{}

// stepCheckKit is the step before the first layer: the kit is what was staged.
const stepCheckKit work.StepID = "check-kit"

// RunnerOnly are what only the runner decides (the target, the stores the recipes reuse): they reach a recipe from the
// configuration and never from the environment this program was started in.
var RunnerOnly = []string{"GOLDEN_CRYPTEX_CACHE", "HAO_CACHE_FAMILY_STORE", "HAO_CACHE_PHASE", "HAO_TARGET_MODEL", "HAO_TARGET_DATA"}

// Build is one run of the assembler.
type Build struct {
	Config *Config
	Runner Runner
	// CheckKit says, before the first write, that every file of the kit equals the list made when it was staged, and that
	// no other account can change it. Rendered kits default to their recorded list. An independently
	// supplied configuration must provide its verifier or explicitly use Unchecked.
	CheckKit func(ctx context.Context, rep *work.Report) error
	// Prior is the failed run to go on from; AfterSnapshot says it failed after its snapshot.
	Prior         *Prior
	AfterSnapshot bool
	// Environ is the environment this program was started in ("K=V"); nil: os.Environ().
	Environ []string
	// Source is the sha256 of this program, for the record; empty: the running program is read.
	Source string
	// VolGroup is our program that puts System and Data into one volume group (release/host-tools/pristine-tools/volgroup.c), by
	// its whole path. A run that makes the volumes needs it.
	VolGroup string
	// BaseCacheDir optionally holds content-addressed APFS clonefile snapshots of the post-hardware raw base image.
	// Only used for fresh image-file builds (never physical disks or resumed runs).
	BaseCacheDir string
	// Schema3Source optionally overrides the source resolver used when applying schema: 3 patches.
	Schema3Source schema3.SourceResolver
	// StockManifests optionally provides per-part pristine stock manifests for Zero Unexplained Diffs checkpoints.
	StockManifests map[delta.Part]*delta.StockManifest

	now     func() time.Time
	pause   func(context.Context, time.Duration) error
	machine string
	darwin  int // host Darwin kernel major version (0 = detect from kern.osrelease)
	enter   func(mount, device string) (*os.Root, error)
	layers  map[string]layerFunc
	order   []Layer // nil selects the full installation
}

// Unchecked is a CheckKit for a kit nobody listed, with the reason, which goes into the log.
func Unchecked(why string) func(context.Context, *work.Report) error {
	return func(_ context.Context, rep *work.Report) error {
		rep.Log(work.Warn, "the kit's files were not compared with a list: "+why)
		return nil
	}
}

// item is one recipe step of a layer: a recipe's overlay, its target step, or a post.
type item struct {
	step   string // "overlay NAME", "recipe NAME", "recipe NAME build", "post NAME"
	recipe string
	kind   string // overlay, recipe, post, aot
	script string
	folder string
	phase  string // of the cache rebuild: build, install
}

// assembler is a run in progress.
type assembler struct {
	checkKit func(context.Context, *work.Report) error
	build    *Build
	config   *Config
	run      *jobs.Run
	cmd      *commands
	target   Target
	work     string

	mounts      map[string]string
	devices     map[string]string
	deviceOrder []string
	uuids       map[string]string
	rootMu      sync.Mutex
	roots       map[string]*os.Root
	mounted     []string
	container   string
	group       string
	environment map[string]string

	stepMu         sync.Mutex
	steps          []*pyjson.Object
	owners         map[string]*pyjson.Object
	ownersOrder    []string
	manifests      *pyjson.Object
	schema3Plan    *schema3.PlanResult // verified schema: 3 patch plan (primary overlay-free path)
	schema3ByID    map[string]*schema3.Patch
	stockManifests map[delta.Part]*delta.StockManifest // loaded or pre-mutation captured baselines per part
	deltas         *delta.Ledger // per-part 7-part delta ledger written to work/deltas/
	finish         []string
	after          bool            // going on after the snapshot
	kept           map[string]bool // post steps a failed run completed: not run again
	snapshotRecord any
	resumed        *pyjson.Object
	started        string
	items          map[string][]item
	cachePhase     string // the cache rebuild's phase that ran last: the recipes after it run in its environment
}

var volumeKeys = []string{"system", "data", "preboot", "recovery", "esp"}

func (b *Build) defaults() {
	if b.now == nil {
		b.now = time.Now
	}
	if b.pause == nil {
		b.pause = sleep
	}
	if b.machine == "" {
		b.machine = map[string]string{"amd64": "x86_64"}[runtime.GOARCH]
		if b.machine == "" {
			b.machine = runtime.GOARCH
		}
	}
	if b.darwin == 0 {
		b.darwin = hostDarwinMajor()
	}
	if b.enter == nil {
		b.enter = enterVolume
	}
	if b.order == nil {
		b.order = Layers
	}
	if b.layers == nil {
		b.layers = layerFuncs
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}

// parseDarwinMajor returns the major version from a kern.osrelease string such as "27.2.0", or 0 if unparseable.
func parseDarwinMajor(rel string) int {
	head, _, _ := strings.Cut(strings.TrimSpace(rel), ".")
	n, err := strconv.Atoi(head)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func hostDarwinMajor() int {
	rel, err := unix.Sysctl("kern.osrelease")
	if err != nil {
		return 0
	}
	return parseDarwinMajor(rel)
}

// modernDiskutil reports whether the host runs macOS 27+ (Darwin 26+), where FAT mounts through FSKit (diskutil mount)
// and read-only disk images attach/eject via diskutil image attach / diskutil eject instead of hdiutil.
func (a *assembler) modernDiskutil() bool { return a.build.darwin >= 26 }

// prepare checks everything that can be checked before anything is touched, and returns the run and the layer it starts at.
func (b *Build) prepare() (*assembler, int, error) {
	b.defaults()
	if b.Config == nil || b.Runner == nil {
		return nil, 0, errors.New("a fault in hao: a build without a configuration or a runner")
	}
	check := b.CheckKit
	if check == nil && b.Config.kitDir != "" {
		check = files.CheckKit(b.Config.kitDir, kitOwners(b.Config.kitDir))
	}
	if check == nil {
		return nil, 0, errors.New("a fault in hao: nobody said how the kit's files are checked")
	}
	if b.AfterSnapshot && b.Prior == nil {
		return nil, 0, errors.New("going on after the snapshot needs the failed run")
	}
	config, start := b.Config, 0
	if b.Prior != nil {
		var err error
		if start, err = ResumePoint(config, b.Prior, b.AfterSnapshot); err != nil {
			return nil, 0, err
		}
		if config.Image != "" { // the failed run's image is the one to go on with
			config = config.with("image", b.Prior.raw.Obj("configuration").Str("image"))
		}
	}
	volGroup := b.VolGroup
	if volGroup == "" {
		volGroup = config.VolGroup
	}
	if start <= groupLayer && !filepath.IsAbs(volGroup) {
		return nil, 0, errors.New("a fault in hao: no program that puts System and Data into one volume group")
	}
	if b.VolGroup == "" && volGroup != "" {
		b.VolGroup = volGroup
	}
	target, err := targetFor(config)
	if err != nil {
		return nil, 0, err
	}
	if img, ok := target.(*imageTarget); ok {
		img.darwin = b.darwin
	}
	a := &assembler{checkKit: check, build: b, config: config, target: target, work: config.Work, mounts: map[string]string{}, devices: map[string]string{},
		uuids: map[string]string{}, roots: map[string]*os.Root{}, owners: map[string]*pyjson.Object{}, manifests: pyjson.New(), kept: map[string]bool{},
		deltas: delta.NewLedger("", "", config.Name), after: b.AfterSnapshot}
	for _, k := range volumeKeys {
		a.mounts[k] = filepath.Join(config.Work, "mnt", k)
	}
	if a.finish, err = finishKinds(config); err != nil {
		return nil, 0, err
	}
	if len(a.finish) > 0 && target.Kind() != "image" {
		return nil, 0, errors.New("finish steps are for an image file: an assembly onto a disk finishes there")
	}
	// What the runner decides comes only from the configuration, never from the environment this program was started in.
	environ := b.Environ
	if environ == nil {
		environ = os.Environ()
	}
	a.environment = map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && !slices.Contains(RunnerOnly, k) {
			a.environment[k] = v
		}
	}
	for k, v := range config.Environment {
		a.environment[k] = v
	}
	a.environment["OCLP_PYTHON"] = config.Python
	if config.Schema3 != nil {
		if a.schema3Plan, err = loadSchema3Plan(config.Schema3); err != nil { // every schema: 3 patch & digest checked before touching a volume
			return nil, 0, err
		}
		a.schema3ByID = make(map[string]*schema3.Patch, len(a.schema3Plan.Selected))
		for _, entry := range a.schema3Plan.Selected {
			a.schema3ByID[entry.Patch.ID] = entry.Patch
		}
		a.deltas = delta.NewLedger(a.schema3Plan.Env.OS, a.schema3Plan.Env.Donor, config.Name)
	}
	if a.items, err = a.recipeItems(); err != nil {
		return nil, 0, err
	}
	if b.AfterSnapshot {
		wanted := map[string]bool{}
		for _, it := range a.items["posts"] {
			wanted[it.step] = true
		}
		for _, row := range b.Prior.steps() {
			if wanted[row.Str("name")] && complete(row) {
				a.kept[row.Str("name")] = true
			}
		}
	}
	return a, start, nil
}

// Plan is the build's steps for the app: the kit's check, then every layer and, inside its layer, every recipe.
func (b *Build) Plan() (work.Plan, error) {
	a, _, err := b.prepare()
	if err != nil {
		return work.Plan{}, err
	}
	p := work.Plan{Title: "Building macOS 27"}
	p.Steps = append(p.Steps, work.Step{ID: stepCheckKit, Name: "Installation files", Doing: "Checking the installation files"})
	for _, l := range b.order {
		p.Steps = append(p.Steps, work.Step{ID: work.StepID(l.Name), Name: l.Says, About: l.Why})
		for _, it := range a.items[l.Name] {
			p.Steps = append(p.Steps, work.Step{ID: work.StepID(it.step), Name: it.recipe, Doing: it.step})
		}
	}
	return p, nil
}

// Run does the build as a job's work: work.Begin(ctx, plan, build.Run). Whatever happens, it ends with everything
// unmounted that could be unmounted, an image detached, and the record written.
func (b *Build) Run(run *jobs.Run) (err error) {
	a, start, err := b.prepare()
	if err != nil {
		return refused(err)
	}
	a.run = run
	ctx := run.Context()
	old := unix.Umask(0o022)
	defer unix.Umask(old)
	if err := os.MkdirAll(filepath.Dir(a.work), 0o755); err != nil {
		return refused(err)
	}
	if err := os.Mkdir(a.work, 0o755); err != nil { // a work folder that is there belongs to another run
		return refused(err)
	}
	a.cmd = &commands{runner: b.Runner, work: a.work, now: b.now, say: func(s string) { run.Log(work.Info, s) }}
	a.started = b.now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
	if b.Source == "" { // the sha256 of the running program; none when it cannot be read
		self, _ := os.Executable()
		b.Source, _ = work.HashFile(ctx, nil, self, nil)
	}
	if b.Prior != nil {
		why := resumable[b.order[start].Name]
		if b.AfterSnapshot {
			why = afterSnapshotWhy
		}
		a.resumed = pyjson.New().Set("work", b.Prior.Work).Set("step", b.order[start].Name).Set("why", why)
	}
	failure := a.layers(ctx, start)
	// Putting things back goes on when the job was stopped, and ends by itself.
	cleanup := a.close(context.WithoutCancel(ctx))
	status, text := "assembled", ""
	if failure != nil {
		status, text = "failed", failure.Error()
	}
	if len(cleanup) > 0 {
		status = "failed"
		if failure == nil {
			failure = errors.New(strings.Join(cleanup, "; "))
		}
	}
	if werr := writeRecord(a.work, a.record(status, text, cleanup)); werr != nil && failure == nil {
		failure = werr
	}
	if failure == nil {
		return nil
	}
	return a.stopped(failure, cleanup)
}

func refused(err error) error {
	return &work.Stop{What: "macOS 27 was not built", Why: err.Error(), Left: "nothing was erased or written", Err: err}
}

// stopped is a failed build in a person's words.
func (a *assembler) stopped(err error, cleanup []string) error {
	var stop *work.Stop
	if errors.As(err, &stop) {
		return err
	}
	left := "everything is unmounted; the record is " + filepath.Join(a.work, "build.json")
	if len(cleanup) > 0 {
		left = "some volumes are still mounted (" + strings.Join(cleanup, "; ") + "); the record is " + filepath.Join(a.work, "build.json")
	}
	what := "macOS 27 was not built"
	if n := len(a.steps); n > 0 && !complete(a.steps[n-1]) {
		what = "building macOS 27 stopped in the step " + a.steps[n-1].Str("name")
	}
	do := []string{"Start again from an empty disk."}
	if _, rerr := ResumePoint(a.config, &Prior{Work: a.work, raw: a.record("failed", err.Error(), cleanup)}, false); rerr == nil {
		do = []string{"Start again: hao goes on at this step."}
	}
	return &work.Stop{What: what, Why: err.Error(), Left: left, Do: do, Err: err}
}

// layers runs the kit's check and the layers from START. A resumed run first takes the failed run's disk.
func (a *assembler) layers(ctx context.Context, start int) error {
	b := a.build
	if err := a.run.Step(stepCheckKit, a.checkKit); err != nil {
		return err
	}
	if b.Prior == nil {
		if err := a.preflight(ctx); err != nil {
			return err
		}
	}
	if b.Prior != nil {
		a.cmd.say(fmt.Sprintf("RESUME at %s: the steps before it completed in %s", b.order[start].Name, b.Prior.Work))
		before := map[string]bool{}
		for _, l := range b.order[:start] {
			before[l.Name] = true
		}
		var kept []any
		for _, row := range b.Prior.steps() {
			if before[row.Str("name")] {
				a.reuse(row)
			}
		}
		if a.after {
			for _, row := range b.Prior.steps() {
				if a.kept[row.Str("name")] {
					a.reuse(row)
					kept = append(kept, row.Str("name"))
				}
			}
			if kept == nil {
				kept = []any{}
			}
			a.resumed.Set("after_snapshot", true).Set("kept", kept)
		}
		// every planned step of the layers that are not run again has an end
		for _, l := range b.order[:start] {
			for _, id := range append([]string{l.Name}, itemSteps(a.items[l.Name])...) {
				if err := a.run.Step(work.StepID(id), func(_ context.Context, rep *work.Report) error { rep.Keep(); return nil }); err != nil {
					return err
				}
			}
		}
		if err := a.adopt(ctx, b.Prior, a.after); err != nil {
			return err
		}
		if a.after {
			how, err := a.checkSnapshot(ctx, b.Prior)
			if err != nil {
				return err
			}
			a.resumed.Set("snapshot", how)
		}
	}
	var baseCacheKey string
	baseCacheHit := false
	if b.Prior == nil && start == 0 && a.target.Kind() == "image" && b.BaseCacheDir != "" && baseCacheResumeLayer > 0 {
		key, kerr := a.baseCacheKey()
		if kerr != nil {
			a.cmd.say("base-image cache disabled for this run: " + kerr.Error())
		} else if key != "" {
			baseCacheKey = key
			hit, rerr := a.restoreBaseCache(ctx, key)
			if rerr != nil {
				return rerr
			}
			if hit {
				baseCacheHit = true
				start = baseCacheResumeLayer
			}
		}
	}
	for _, l := range b.order[start:] {
		fn := b.layers[l.Name]
		if fn == nil {
			return fmt.Errorf("a fault in hao: the layer %s is not in this program", l.Name)
		}
		if err := a.step(ctx, l.Name, func(ctx context.Context, rep *work.Report) error { return fn(a, ctx, rep) }); err != nil {
			return err
		}
		if l.Name == "hardware" && !baseCacheHit && baseCacheKey != "" {
			if err := a.saveBaseCache(ctx, baseCacheKey); err != nil {
				return err
			}
		}
	}
	return nil
}

// Preflight validates the build plan, host prerequisites, AOT worker/generator, cryptex tools,
// and every scheduled schema3 patch source without creating or writing any disk image.
func (b *Build) Preflight(ctx context.Context) error {
	a, _, err := b.prepare()
	if err != nil {
		return err
	}
	a.cmd = &commands{runner: b.Runner, now: b.now, say: func(string) {}}
	return a.preflight(ctx)
}

// preflight checks schema3 patch sources, host prerequisites (Rosetta for x86_64 tools on arm64, APFS cryptex
// helpers), staged tools and shared-cache inputs BEFORE layout erases anything or copies macOS 27's System.
func (a *assembler) preflight(ctx context.Context) error {
	var checked []string
	if ok, err := a.preflightSchema3(ctx); err != nil {
		return err
	} else if ok {
		checked = append(checked, "schema3-sources")
	}
	if a.config.kitDir == "" {
		if len(checked) > 0 {
			a.cmd.say("preflight: ok (" + strings.Join(checked, ", ") + ")")
		}
		return nil
	}
	needsRosetta := false
	needsCryptex := false
	for _, h := range a.config.Hooks {
		op, _ := producer.Default().HookOp(h.Name)
		if a.build.machine == "arm64" && (isRuntimeEmbedHook(h.Name) || (op == producer.OpKernelLink && a.build.darwin >= 26)) {
			needsRosetta = true
		}
		if isUserspaceHook(h.Name) {
			needsCryptex = true
		}
	}
	if needsRosetta {
		if err := a.cmd.run(ctx, "arch", "-x86_64", "/usr/bin/true"); err != nil {
			return &work.Stop{
				What: "Rosetta is required to build this image on Apple silicon",
				Why:  "x86_64 tools (the kernel collection linker and AOT cache generator) cannot run here without Rosetta",
				Left: "nothing was erased or written",
				Do:   []string{"Install Rosetta (softwareupdate --install-rosetta --agree-to-license), then build again."},
				Err:  err,
			}
		}
		checked = append(checked, "rosetta")
	}
	if ok, err := a.preflightAOT(ctx); err != nil {
		return err
	} else if ok {
		checked = append(checked, "aot-generator")
	}
	if _, isSys := a.build.Runner.(System); isSys && needsCryptex {
		for _, tool := range []string{
			"/System/Library/Filesystems/apfs.fs/Contents/Resources/newfs_apfs",
			"/System/Library/Filesystems/apfs.fs/Contents/Resources/apfs_prepare_cryptex",
		} {
			if st, err := os.Stat(tool); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
				return &work.Stop{
					What: "macOS APFS cryptex tools are missing on this host",
					Why:  fmt.Sprintf("%s is missing or not executable", tool),
					Left: "nothing was erased or written",
					Do:   []string{"Run the build on macOS with APFS cryptex tools installed."},
					Err:  err,
				}
			}
		}
		checked = append(checked, "cryptex-tools")
	}
	if a.config.CacheHook != "" {
		_, cache, _, err := a.cacheHooks()
		if err != nil {
			return err
		}
		if cache != nil {
			cacheDir := hookPath(*cache)
			if _, err := os.Stat(cacheDir); err != nil && a.config.kitDir != "" {
				kitCache := filepath.Join(a.config.kitDir, "hooks", filepath.Base(cacheDir))
				if _, kerr := os.Stat(kitCache); kerr == nil {
					cacheDir = kitCache
				}
			}
			cacheView, err := diskimg.OpenReadOnlyView("cache", cacheDir)
			if err != nil {
				return err
			}
			defer cacheView.Close()
			views := map[string]artifact.View{"cache": cacheView}
			if a.config.Overlays != nil && a.config.Overlays.Files != "" {
				if ovView, oerr := diskimg.OpenReadOnlyView("overlays", a.config.Overlays.Files); oerr == nil {
					defer ovView.Close()
					views["overlays"] = ovView
				}
			}
			if _, err := producer.Default().Run(ctx, producer.OpCryptexPreflight, producer.Request{
				Views: views,
			}); err != nil {
				return err
			}
			checked = append(checked, "shared-cache")
		}
	}
	if len(checked) > 0 {
		a.cmd.say("preflight: ok (" + strings.Join(checked, ", ") + ")")
	}
	return nil
}

func itemSteps(items []item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.step
	}
	return out
}

func (a *assembler) reuse(row *pyjson.Object) {
	r := pyjson.Clone(row).(*pyjson.Object)
	a.steps = append(a.steps, r.Set("reused", true))
}

// step runs FN as the step NAME: a row in the record, and a step of the job. The record is written after it, so a run
// that loses power can be continued where that is safe.
func (a *assembler) step(ctx context.Context, name string, fn func(context.Context, *work.Report) error) error {
	a.stepMu.Lock()
	began := a.build.now()
	row := pyjson.New().Set("name", name).Set("started", float64(began.UnixNano())/1e9)
	a.steps = append(a.steps, row)
	var preErr error
	if (name == "cache-build" || name == "cache-install") && a.config.CacheHook != "" {
		// before a step that takes an hour and can be continued: what it needs to be found again is on the disk
		preErr = a.checkpointLocked("assembly interrupted at durable cache checkpoint")
	}
	a.stepMu.Unlock()
	if preErr != nil {
		return preErr
	}
	if err := a.run.Step(work.StepID(name), fn); err != nil {
		return err
	}
	a.stepMu.Lock()
	row.Set("seconds", a.build.now().Sub(began).Seconds()).Set("complete", true)
	err := a.checkpointLocked("assembly interrupted after step " + name)
	a.stepMu.Unlock()
	return err
}

// checkpointLocked writes the record as that of a failed run; caller holds a.stepMu.
func (a *assembler) checkpointLocked(why string) error {
	for _, name := range []string{"uuids.env", "set-id.json"} {
		if err := syncPath(filepath.Join(a.work, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	r := a.record("failed", why, nil)
	r.Del("commands") // the list is long, and only a whole run's is read
	return writeRecord(a.work, r)
}

// unmountLimit is how long one unmount at the end may take: it is not cancelled, so it has to end.
const unmountLimit = 2 * time.Minute

// unmountClean unmounts WHAT without forcing, retrying briefly while mds, fseventsd, or Rosetta releases it.
func (a *assembler) unmountClean(ctx context.Context, what string) error {
	var err error
	for try := 1; try <= unmountTries; try++ {
		if _, err = a.cmd.call(ctx, Call{Argv: []string{"diskutil", "unmount", what}, Limit: unmountLimit}); err == nil {
			return nil
		}
		if try < unmountTries {
			a.cmd.say(fmt.Sprintf("unmount of %s refused (attempt %d of %d): retrying", what, try, unmountTries))
			if perr := a.build.pause(ctx, unmountBackoff(try)); perr != nil {
				return err
			}
		}
	}
	return err
}

// close unmounts everything in reverse order and gives the target back. It returns what could not be put back.
func (a *assembler) close(ctx context.Context) []string {
	var errs []string
	a.rootMu.Lock()
	for _, r := range a.roots {
		r.Close()
	}
	clear(a.roots)
	a.rootMu.Unlock()
	for _, key := range slices.Backward(slices.Clone(a.mounted)) {
		if err := a.unmountClean(ctx, a.mounts[key]); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		a.unmounted(key)
	}
	if a.target.whole() != "" && len(a.mounted) == 0 {
		if err := a.target.release(ctx, a.cmd); err != nil {
			errs = append(errs, err.Error())
		}
	}
	return errs
}

func (a *assembler) unmounted(key string) {
	a.mounted = slices.DeleteFunc(a.mounted, func(k string) bool { return k == key })
	a.rootMu.Lock()
	if r := a.roots[key]; r != nil {
		r.Close()
		delete(a.roots, key)
	}
	a.rootMu.Unlock()
}

func (a *assembler) setDevice(key, device string) {
	if _, ok := a.devices[key]; !ok {
		a.deviceOrder = append(a.deviceOrder, key)
	}
	a.devices[key] = device
}

// fromSchema3 reports whether the schema: 3 plan installs NAME's Group 1 files/edits directly (no overlay).
func (a *assembler) fromSchema3(name string) bool {
	return schema3HasDirectOps(a.schema3Patch(name))
}

// hasSchema3Late reports whether NAME declares Group 2 typed late ops in the schema: 3 plan.
func (a *assembler) hasSchema3Late(name string) bool {
	return schema3HasLateOps(a.schema3Patch(name))
}

// cacheHooks splits the set's hooks at the cache rebuild: the recipes before it, itself, and the rest.
func (a *assembler) cacheHooks() (before []Hook, hook *Hook, rest []Hook, err error) {
	hooks, name := a.config.Hooks, a.config.CacheHook
	if name == "" {
		return hooks, nil, nil, nil
	}
	at := -1
	for i, h := range hooks {
		if h.Name == name {
			if at >= 0 {
				return nil, nil, nil, errors.New("cache rebuild hook must appear exactly once")
			}
			at = i
		}
	}
	if at < 0 {
		return nil, nil, nil, errors.New("cache rebuild hook must appear exactly once")
	}
	if at < 2 || (a.fromSchema3(name) && !a.hasSchema3Late(name) && hooks[at].Script == "" && !a.hasNativeHook(name)) {
		return nil, nil, nil, errors.New("cache rebuild must follow source recipes and run its hook")
	}
	return hooks[:at], &hooks[at], hooks[at+1:], nil
}

// recipeItems are the recipe steps of each layer, in set order: what the plan shows and what the layers run are this one
// list. A recipe nothing would install is refused here, before anything is touched.
func (a *assembler) recipeItems() (map[string][]item, error) {
	items := map[string][]item{}

	// Pure schema: 3 mode: when a schema3 plan is configured and no legacy Hook/Post lists are supplied,
	// build the entire recipe + post schedule directly from the topologically sorted schema3 plan.
	if a.schema3Plan != nil && len(a.config.Hooks) == 0 && len(a.config.Posts) == 0 {
		for _, entry := range a.schema3Plan.Selected {
			p := entry.Patch
			switch p.Stage {
			case schema3.StageOCLPHook:
				if schema3HasDirectOps(p) {
					items["recipes"] = append(items["recipes"], item{step: "schema3 " + p.ID, recipe: p.ID, kind: "schema3"})
				}
				if schema3HasLateOps(p) {
					layer := "recipes"
					phase := ""
					for _, op := range p.Late {
						if op.Op == schema3.LateCryptexRebuild {
							layer = "cache-install"
							phase = "install"
						}
					}
					items[layer] = append(items[layer], item{step: "recipe " + p.ID, recipe: p.ID, kind: "schema3-late", phase: phase})
				}
			case schema3.StagePost, schema3.StageEFI:
				if schema3HasDirectOps(p) {
					items["posts"] = append(items["posts"], item{step: "schema3 " + p.ID, recipe: p.ID, kind: "schema3"})
				}
				if schema3HasLateOps(p) {
					items["posts"] = append(items["posts"], item{step: "post " + p.ID, recipe: p.ID, kind: "schema3-late"})
				}
			}
		}
		return items, nil
	}

	isLayerHandled := func(name string) bool {
		if p := a.schema3Patch(name); p != nil {
			return p.IsDSCOnly() || p.IsHardwareLayer()
		}
		return false
	}
	for _, h := range a.config.Hooks {
		if a.config.kitDir != "" && isLayerHandled(h.Name) {
			continue
		}
		hasStep := h.Script != "" || (a.config.kitDir != "" && a.hasNativeHook(h.Name) && h.Folder != "") || a.hasSchema3Late(h.Name)
		if !hasStep && !a.fromSchema3(h.Name) {
			return nil, fmt.Errorf("set entry has no src/kc-hook.sh and the schema3 plan does not install it: %s", h.Name)
		}
	}
	before, cache, rest, err := a.cacheHooks()
	if err != nil {
		return nil, err
	}
	hooks := func(layer string, list []Hook) {
		for _, h := range list {
			if a.config.kitDir != "" && isLayerHandled(h.Name) {
				continue
			}
			hasNative := a.config.kitDir != "" && a.hasNativeHook(h.Name) && h.Folder != ""
			if a.fromSchema3(h.Name) && !hasNative {
				items[layer] = append(items[layer], item{step: "schema3 " + h.Name, recipe: h.Name, kind: "schema3"})
				if !a.hasSchema3Late(h.Name) && h.Script == "" {
					continue
				}
			}
			kind := "recipe"
			if !hasNative && a.hasSchema3Late(h.Name) && h.Script == "" {
				kind = "schema3-late"
			}
			items[layer] = append(items[layer], item{step: "recipe " + h.Name, recipe: h.Name, kind: kind, script: h.Script, folder: h.Folder})
		}
	}
	hooks("recipes", before)
	last := "recipes"
	if cache != nil {
		last = "cache-install"
		phases := []string{"build", "install"}
		if a.config.kitDir != "" && a.hasNativeHook(cache.Name) {
			// this program's own step builds the cache and the cryptex that holds it in one turn, and writes nothing it
			// could go on from: it is the install layer's, which is never taken up again
			phases = phases[1:]
		}
		for _, phase := range phases {
			items["cache-"+phase] = []item{{step: "recipe " + cache.Name + " " + phase, recipe: cache.Name, kind: "recipe", script: cache.Script, folder: cache.Folder, phase: phase}}
		}
		hooks("cache-install", rest)
	}
	if a.config.kitDir != "" && slices.ContainsFunc(a.config.Hooks, func(h Hook) bool { return isRuntimeEmbedHook(h.Name) }) {
		// after the last recipe that signs a program again, before the snapshot seals the System
		items[last] = append(items[last], item{step: stepAOT, recipe: "AOT caches", kind: "aot"})
	}
	for _, p := range a.config.Posts {
		hasNative := a.config.kitDir != "" && a.hasNativePost(p.Name) && p.Folder != ""
		if a.fromSchema3(p.Name) && !hasNative {
			items["posts"] = append(items["posts"], item{step: "schema3 " + p.Name, recipe: p.Name, kind: "schema3"})
			if !a.hasSchema3Late(p.Name) && p.Script == "" {
				continue
			}
		}
		hasPost := p.Script != "" || hasNative || a.hasSchema3Late(p.Name)
		if !hasPost {
			return nil, fmt.Errorf("post recipe has no apply.sh and the schema3 plan does not install it: %s", p.Name)
		}
		kind := "post"
		if !hasNative && a.hasSchema3Late(p.Name) && p.Script == "" {
			kind = "schema3-late"
		}
		items["posts"] = append(items["posts"], item{step: "post " + p.Name, recipe: p.Name, kind: kind, script: p.Script, folder: p.Folder})
	}
	seen := map[string]bool{}
	for _, list := range items {
		for _, it := range list {
			if seen[it.step] {
				return nil, fmt.Errorf("the set names %s twice", it.recipe)
			}
			seen[it.step] = true
		}
	}
	return items, nil
}
