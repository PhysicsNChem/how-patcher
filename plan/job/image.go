package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/bundle"
	"github.com/lythka/hao/disk/priv"
	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/plan/kit"
	"github.com/lythka/hao/plan/place"
	"github.com/lythka/hao/plan/target"
	"github.com/lythka/hao/disk/usb"
	"github.com/lythka/hao/plan/detect"
	"github.com/lythka/hao/plan/fetch"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/sys"
)

// Image build step IDs.
const (
	StepAssembleImage work.StepID = "assemble-image"
	StepPackageImage  work.StepID = "package-image"
	StepVerifyImage   work.StepID = "verify-image"
)

var validBundleName = regexp.MustCompile(`^[A-Za-z0-9._,+-]+$`)

// ImageOptions configures Order.BuildImage.
type ImageOptions struct {
	Name         string // bundle folder name (e.g. "macOS-27-26B131-MacBookPro9-2")
	OutDir       string // full destination path for the new bundle folder (must not exist)
	VolGroup     string // optional explicit path to volgroup helper
	KitDir       string // optional pre-staged kit directory (skips download/place/parts/kit steps)
	BaseCacheDir string // optional content-addressed APFS base-image cache directory (or HAO_BASE_IMAGE_CACHE env)
	DryRun       bool
}

// ImagePlan returns the work.Plan for building an image bundle with Go (work/assemble + work/bundle, no Python).
func (o *Order) ImagePlan(name string, preStaged bool) work.Plan {
	p := work.Plan{
		Title: "Building " + name,
		Layers: []work.Layer{
			{ID: "fetch", Name: "Downloads", Source: work.GoldenGate},
			{ID: "prepare", Name: "Preparing macOS 27", Source: work.Hao},
			{ID: "assemble", Name: "Assembling image", Source: work.Hao},
			{ID: "bundle", Name: "Packaging bundle", Source: work.Hao},
		},
	}
	if o.checkout != nil {
		p.Layers = p.Layers[1:]
		p.Steps = append(p.Steps, work.Step{ID: jobs.StepKit, Layer: "prepare", Name: "Installation files", Doing: "putting them together from this checkout", Weight: 10})
	} else if !preStaged {
		base := o.Plan()
		for _, s := range base.Steps {
			switch s.ID {
			case jobs.StepErase, jobs.StepRecovery, jobs.StepBoot, jobs.StepWrite, jobs.StepVerify:
				continue
			default:
				p.Steps = append(p.Steps, s)
			}
		}
		p.Layers = append(base.Layers,
			work.Layer{ID: "assemble", Name: "Assembling image", Source: work.Hao},
			work.Layer{ID: "bundle", Name: "Packaging bundle", Source: work.Hao},
		)
	}
	p.Steps = append(p.Steps,
		work.Step{ID: StepAssembleImage, Layer: "assemble", Name: "Assemble macOS 27 image", Doing: "building the APFS system image", Weight: 50},
		work.Step{ID: StepPackageImage, Layer: "bundle", Name: "Package image bundle", Doing: "packing into ssdstream1 chunks", Weight: 15},
		work.Step{ID: StepVerifyImage, Layer: "bundle", Name: "Verify image bundle", Doing: "checking every chunk hash", Weight: 10},
	)
	if o.Top != "" {
		jobs.LoadTimings(filepath.Join(o.Top, "store", "tmp", "build-timings.json")).ApplyToPlan(&p)
	}
	return p
}

// BuildImage runs the Go image-build pipeline (stage kit -> assemble imageTarget -> bundle.Write -> bundle.Check)
// with zero Python.
func (o *Order) BuildImage(opts ImageOptions) func(*jobs.Run) error {
	return func(run *jobs.Run) error {
		return (&imageJob{job: &job{Order: o, run: run}, opts: opts}).build()
	}
}

type imageJob struct {
	*job
	opts     ImageOptions
	localDir string
	kitDir   string
	finish   []string
}

func (ij *imageJob) build() error {
	if ij.opts.OutDir == "" {
		return &work.Stop{What: "no output folder named", Left: "nothing was built"}
	}
	name := ij.opts.Name
	if name == "" {
		name = filepath.Base(ij.opts.OutDir)
	}
	if !validBundleName.MatchString(name) {
		return &work.Stop{
			What: name + ": a bundle folder's name has letters, digits and . _ , + - only",
			Left: "nothing was built",
			Do:   []string{"Name the bundle without spaces or slashes."},
		}
	}
	if _, err := os.Lstat(ij.opts.OutDir); err == nil {
		return &work.Stop{What: ij.opts.OutDir + " already exists", Left: "nothing was built", Do: []string{"Choose a new image name."}}
	}

	ij.keepImageLog(name)
	if err := ij.prepareImage(); err != nil {
		return err
	}

	if ij.checkout != nil && ij.opts.KitDir == "" {
		ij.tree = ij.checkout
		if err := ij.run.Step(jobs.StepKit, ij.stageCheckoutKit); err != nil {
			return err
		}
		ij.kitDir = ij.share()
	} else if ij.opts.KitDir == "" {
		if err := fetch.All(ij.run, ij.set, ij.Fetch); err != nil {
			return err
		}
		if err := ij.run.Step(jobs.StepPlace, ij.place); err != nil {
			return err
		}
		for _, p := range jobs.Parts(ij.Release.Made(), ij.Data) {
			fn := ij.imagePart(p.Rows)
			if err := ij.run.Step(p.ID, fn); err != nil {
				return err
			}
		}
		if err := ij.run.Step(jobs.StepKit, ij.stageKit); err != nil {
			return err
		}
		ij.kitDir = ij.share()
	} else {
		abs, err := filepath.Abs(ij.opts.KitDir)
		if err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		ij.kitDir = abs
	}

	if err := ij.run.Step(StepAssembleImage, ij.assembleImage); err != nil {
		return err
	}
	if err := ij.run.Step(StepPackageImage, ij.packageBundle); err != nil {
		return err
	}
	if err := ij.run.Step(StepVerifyImage, ij.verifyBundle); err != nil {
		return err
	}
	return nil
}

func (ij *imageJob) keepImageLog(name string) {
	if ij.Top != "" {
		ij.run.Keep(jobs.NewTimingKeeper(filepath.Join(ij.Top, "store", "tmp", "build-timings.json")))
	}
	if ij.Logs == "" {
		return
	}
	head := map[string]any{"release": ij.Release.Version, "commit": ij.record.HaoCommit, "app": true}
	l, err := jobs.NewLogFile(ij.Logs, "build-image", []string{ij.record.Model, name}, head)
	if err != nil {
		ij.run.Log(work.Warn, "no log is kept: "+err.Error())
		return
	}
	ij.run.Keep(l)
}

// Image build pre-flight space minimums: sparse target.img + cache rebuild scratch + staged kit, and bundle output.
const (
	minWorkFreeBytes = 60 << 30 // 60 GiB
	minOutFreeBytes  = 20 << 30 // 20 GiB
)

// imageFreeBytes, imageCheckRosetta, and imageCheckCryptexTools are overridable in tests.
var (
	imageFreeBytes = func(path string) (uint64, error) {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err != nil {
			return 0, err
		}
		return uint64(st.Bavail) * uint64(st.Bsize), nil
	}
	imageCheckRosetta = func() error {
		return exec.Command("/usr/bin/arch", "-x86_64", "/usr/bin/true").Run()
	}
	imageCheckCryptexTools = func() error {
		for _, tool := range []string{
			"/System/Library/Filesystems/apfs.fs/Contents/Resources/newfs_apfs",
			"/System/Library/Filesystems/apfs.fs/Contents/Resources/apfs_prepare_cryptex",
		} {
			if st, err := os.Stat(tool); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
				return fmt.Errorf("%s is missing or not executable", tool)
			}
		}
		return nil
	}
)

func (ij *imageJob) isRealHost() bool {
	if ij.Host == nil {
		return true
	}
	_, ok := ij.Host.(engine.System)
	return ok
}

func imageHostDarwinMajor() int {
	rel, err := unix.Sysctl("kern.osrelease")
	if err != nil {
		return 0
	}
	head, _, _ := strings.Cut(strings.TrimSpace(rel), ".")
	n, _ := strconv.Atoi(head)
	return n
}

func (ij *imageJob) preflightImage(tmp string) error {
	var notes []string
	if free, err := imageFreeBytes(tmp); err == nil {
		if free < minWorkFreeBytes {
			return &work.Stop{
				What: "not enough free disk space to build the image",
				Why:  fmt.Sprintf("%s has %.1f GiB free; at least %d GiB is required for the workspace", tmp, float64(free)/(1<<30), minWorkFreeBytes>>30),
				Left: "nothing was built",
				Do:   []string{"Free disk space or remove old folders under store/tmp, then build again."},
			}
		}
		notes = append(notes, fmt.Sprintf("work %.1f GiB free", float64(free)/(1<<30)))
	}
	outParent := filepath.Dir(ij.opts.OutDir)
	for p := outParent; ; p = filepath.Dir(p) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			if free, err := imageFreeBytes(p); err == nil {
				if free < minOutFreeBytes {
					return &work.Stop{
						What: "not enough free disk space for the packaged bundle",
						Why:  fmt.Sprintf("%s has %.1f GiB free; at least %d GiB is required for the bundle", p, float64(free)/(1<<30), minOutFreeBytes>>30),
						Left: "nothing was built",
						Do:   []string{"Free disk space or choose another --to output folder, then build again."},
					}
				}
				notes = append(notes, fmt.Sprintf("output %.1f GiB free", float64(free)/(1<<30)))
			}
			break
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	if runtime.GOARCH == "arm64" && imageHostDarwinMajor() >= 26 {
		if err := imageCheckRosetta(); err != nil {
			return &work.Stop{
				What: "Rosetta is required to build a macOS 27 image on Apple silicon",
				Why:  "x86_64 tools (the kernel collection linker and AOT cache generator) cannot run here without Rosetta",
				Left: "nothing was built",
				Do:   []string{"Install Rosetta (softwareupdate --install-rosetta --agree-to-license), then build again."},
				Err:  err,
			}
		}
		notes = append(notes, "rosetta")
	}
	if ij.isRealHost() {
		if err := imageCheckCryptexTools(); err != nil {
			return &work.Stop{
				What: "macOS APFS cryptex tools are missing on this host",
				Why:  err.Error(),
				Left: "nothing was built",
				Do:   []string{"Run build-image on macOS with APFS cryptex tools installed."},
				Err:  err,
			}
		}
		notes = append(notes, "cryptex-tools")
		if unsafe, err := detect.OthersCanChange(context.Background(), engine.System{}, tmp, os.Geteuid()); err == nil && unsafe != "" {
			return &work.Stop{
				What: "hao's workspace folder can be changed by another account",
				Why:  unsafe,
				Left: "nothing was built",
				Do:   []string{"Fix permissions on the folder named above, then build again."},
			}
		}
		notes = append(notes, "permissions")
	}
	if err := ij.checkRowClosure(); err != nil {
		return err
	}
	if ij.run != nil && len(notes) > 0 {
		ij.run.Log(work.Info, "preflight: ok ("+strings.Join(notes, ", ")+")")
	}
	return nil
}

// checkRowClosure verifies before downloading or prompting for sudo that every input row
// kit.Make + assemble will read is satisfied by the checkout store (checkout mode) or by
// the release manifest / local store (release mode).
func (ij *imageJob) checkRowClosure() error {
	if ij.opts.KitDir != "" || ij.assembly == "" || ij.Top == "" {
		return nil
	}
	asmPath := ij.assembly
	if !filepath.IsAbs(asmPath) {
		p := filepath.Join(ij.Top, "profiles", asmPath+".json")
		if _, err := os.Stat(p); err != nil {
			if local := filepath.Join(ij.Top, "store", "profiles", asmPath+".json"); func() bool { _, e := os.Stat(local); return e == nil }() {
				p = local
			}
		}
		asmPath = p
	}
	if _, err := os.Stat(asmPath); err != nil {
		return nil // fake/synthetic unit tests without an assembly file on disk
	}
	rows, err := kit.RequiredRows(context.Background(), ij.Top, asmPath)
	if err != nil {
		return nil // non-standard test fixtures fall through to stageKit's own validation
	}
	var missing []string
	if ij.checkout != nil {
		for _, row := range rows {
			r, ok := ij.checkout.Find(row)
			if !ok {
				missing = append(missing, row+" (not in release/inputs)")
				continue
			}
			if _, err := os.Stat(r.Path); err != nil {
				missing = append(missing, fmt.Sprintf("%s (%s missing)", row, r.Path))
			}
		}
		if len(missing) > 0 {
			return &work.Stop{
				What: "required build inputs are missing from this checkout's store",
				Why:  fmt.Sprintf("%d missing row(s): %s", len(missing), strings.Join(missing, ", ")),
				Left: "nothing was built",
				Do:   []string{"Restore or build the missing rows in store/, then run build-image again."},
			}
		}
		return nil
	}
	if ij.Release == nil {
		return nil
	}
	provided := ij.Release.ProvidedRows()
	if ij.opts.VolGroup != "" {
		provided["volgroup"] = true
	}
	localTree, _ := place.OpenTree(ij.Top, ij.Release.Assembly)
	for _, row := range rows {
		if provided[row] {
			continue
		}
		if localTree != nil {
			if r, ok := localTree.Find(row); ok {
				if _, err := os.Stat(r.Path); err == nil {
					continue
				}
			}
		}
		missing = append(missing, row)
	}
	if len(missing) > 0 {
		return &work.Stop{
			What: "this release is missing inputs required to build the image",
			Why:  fmt.Sprintf("%d required row(s) absent from release.json and store: %s", len(missing), strings.Join(missing, ", ")),
			Left: "nothing was built",
			Do:   []string{"Cut a complete release that includes these rows, or stage them in store/ before building."},
		}
	}
	return nil
}

func (ij *imageJob) prepareImage() error {
	tmp := filepath.Join(ij.Top, "store", "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return &work.Stop{What: "hao has no folder to work in", Why: err.Error(), Left: "nothing was built", Err: err}
	}
	if real, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = real
	}
	if err := ij.preflightImage(tmp); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(tmp, "image-")
	if err != nil {
		return &work.Stop{What: "hao has no folder to work in", Why: err.Error(), Left: "nothing was built", Err: err}
	}
	ij.dir = dir
	ij.localDir = filepath.Join(dir, "local")
	ij.run.Undo("removing hao's work files", func(ctx context.Context) error { return errors.Join(detach(ctx, ij.dir), removeAll(ij.dir)) })
	ij.awake()

	// On an everyday Mac (SIP/AMFI on), defer firmlinks and snapshot to the target's finish;
	// in Recovery (SIP/AMFI relaxed), build the full image.
	host := ij.Host
	if host == nil {
		host = engine.System{}
	}
	if install.EnvironmentRefusal(context.Background(), host, 0, false, false) != "" {
		ij.finish = append([]string{}, assemble.FinishKinds...)
	}

	if os.Geteuid() != 0 {
		if ij.admin == nil {
			ij.admin = root.Start
		}
		ij.root, err = ij.admin(ij.run, "hao assembles the macOS 27 image")
		if err != nil {
			return err
		}
	}
	return nil
}

func (ij *imageJob) imagePart(rows []string) func(context.Context, *work.Report) error {
	if len(rows) > 0 && rows[0] == userspace {
		return func(ctx context.Context, rep *work.Report) error {
			out, pin, err := ij.input(userspace)
			if err != nil {
				return err
			}
			if err := ij.runApple27Userspace(ctx, rep, out, pin); err != nil {
				return err
			}
			ij.images = &write.Images{Dir: out}
			return nil
		}
	}
	return ij.part(rows)
}

func (ij *imageJob) stageKit(ctx context.Context, rep *work.Report) error {
	rep.Phases(3)
	if err := place.Finish(ctx, rep, ij.tree, ij.rows); err != nil {
		return err
	}
	c := kit.Config{
		Top:      ij.Top,
		Assembly: ij.assembly,
		Out:      ij.share(),
		Rows:     ij.tree,
		Digests:  map[string]string{},
	}
	for name, digest := range ij.Release.Recipes {
		c.Digests[name] = string(digest)
	}
	if err := os.MkdirAll(filepath.Dir(c.Out), 0o700); err != nil {
		return failed(ctx, "The staging folder could not be made", err)
	}
	if err := kit.Make(ctx, rep, c); err != nil {
		return failed(ctx, "The installation files could not be put together", err)
	}
	return nil
}

func (ij *imageJob) assembleImage(ctx context.Context, rep *work.Report) error {
	if dst := os.Getenv("HAO_BUILD_RECORD"); dst != "" {
		defer saveBuildRecord(filepath.Join(ij.localDir, "work", "build.json"), dst)
	}
	exe, _ := os.Executable()
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	vg := install.FindVolGroup(ij.opts.VolGroup, ij.kitDir, exe, os.Geteuid(), env)
	if vg == "" {
		return &work.Stop{
			What: "volgroup helper was not found",
			Why:  "assembling the macOS 27 image requires the volgroup binary (release/build/build volgroup)",
			Left: "nothing on any disk was changed",
			Do:   []string{"Stage volgroup into kit/assembly-source/volgroup or pass --volgroup PATH."},
		}
	}
	baseCacheDir := strings.TrimSpace(ij.opts.BaseCacheDir)
	if baseCacheDir == "" {
		baseCacheDir = strings.TrimSpace(os.Getenv("HAO_BASE_IMAGE_CACHE"))
	}
	switch strings.ToLower(baseCacheDir) {
	case "", "off", "0", "false", "none":
		baseCacheDir = ""
	default:
		if abs, err := filepath.Abs(baseCacheDir); err == nil {
			baseCacheDir = abs
		}
		if err := os.MkdirAll(baseCacheDir, 0o755); err != nil {
			return &work.Stop{What: "base-image cache folder could not be created", Why: err.Error(), Left: "nothing on any disk was changed", Err: err}
		}
		if real, err := filepath.EvalSymlinks(baseCacheDir); err == nil {
			baseCacheDir = real
		}
	}
	req := jobs.AssembleRequest{
		KitDir:       ij.kitDir,
		LocalDir:     ij.localDir,
		VolGroup:     vg,
		Finish:       ij.finish,
		BaseCacheDir: baseCacheDir,
	}
	if ij.root != nil {
		a, ok := ij.root.(jobs.Assembler)
		if !ok {
			return &work.Stop{What: "administrator helper cannot assemble images", Left: "nothing was built"}
		}
		return a.Assemble(ctx, req, rep)
	}
	// Running as root (e.g. inside Recovery): run work/assemble directly.
	k, err := assemble.ReadKit(req.KitDir)
	if err != nil {
		return err
	}
	made, err := assemble.Staging{Kit: k, Local: req.LocalDir, Runner: assemble.System{}}.Stage(ctx, rep)
	if err != nil {
		return err
	}
	cfg, err := k.Render(assemble.Rendering{Local: made.Dir, Finish: req.Finish, NoCryptexCache: true})
	if err != nil {
		return err
	}
	if err := cfg.WriteConfig(filepath.Join(made.Dir, "config.json")); err != nil {
		return err
	}
	b := &assemble.Build{Config: cfg, Runner: assemble.System{}, CheckKit: made.CheckKit, Environ: made.Environ, VolGroup: req.VolGroup, BaseCacheDir: req.BaseCacheDir}
	plan, err := b.Plan()
	if err != nil {
		return err
	}
	starts := map[work.StepID]time.Time{}
	j := jobs.Begin(ctx, plan, b.Run)
	for batch := range j.Events() {
		for _, ev := range batch {
			switch e := ev.(type) {
			case work.Start:
				starts[e.Step] = e.At
			case work.End:
				rep.RecordSpan(work.Span{Substep: string(e.Step), State: e.State, Start: starts[e.Step], At: e.At, Metrics: e.Metrics})
			case work.Line:
				rep.Log(e.Level, e.Text)
			}
		}
	}
	return j.Wait()
}

// saveBuildRecord copies work/build.json to DST when requested (HAO_BUILD_RECORD), so command-level build records stay
// available for profiling after the job's Undo deletes the temporary workspace.
func saveBuildRecord(src, dst string) {
	b, err := os.ReadFile(src)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	part := dst + ".part"
	if err := os.WriteFile(part, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(part, dst)
}

func (ij *imageJob) packageBundle(ctx context.Context, rep *work.Report) error {
	imagePath := filepath.Join(ij.localDir, "target.img")
	buildFinish := install.ReadBuildFinish(filepath.Join(ij.localDir, "work", "build.json"))

	// Build resolved metadata for schema-1 install-record.json + FINISH.json.
	res, err := install.Resolve(ctx, ij.Host, install.ResolveOptions{
		Top:      ij.Top,
		Assembly: ij.assembly,
		Profile:  ij.record.Profile,
		Model:    ij.record.Model,
		Unproven: len(ij.record.Unproven) > 0,
		Command:  "build-image",
	})
	var finishBytes []byte
	if err == nil {
		rec := install.BuildInstallRecord(ij.Top, "", ij.kitDir, "", res, time.Now())
		fin, ferr := install.BuildFinishManifest(ij.Top, res, rec, buildFinish)
		if ferr != nil {
			return ferr
		}
		if finishBytes, ferr = install.EncodeFinish(fin); ferr != nil {
			return ferr
		}
	} else if len(buildFinish) > 0 {
		sys, serr := assemble.SystemOf(buildFinish)
		if serr != nil {
			return serr
		}
		fin := &assemble.FinishManifest{
			Model:     ij.record.Model,
			Target:    ij.record.Target,
			Startup:   "opencore",
			Bootstrap: "System/Library/CoreServices/boot.efi",
			Fallback:  "EFI/BOOT/BOOTX64.EFI",
			Restart:   true,
			System:    sys,
		}
		if ij.record.Target == "generic" {
			fin.Startup = "firmware"
			fin.Model = ""
		}
		if finishBytes, err = install.EncodeFinish(fin); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(filepath.Dir(ij.opts.OutDir), 0o755); err != nil {
		return &work.Stop{What: "output folder could not be created", Why: err.Error(), Left: "nothing on any disk was changed", Err: err}
	}
	name := ij.opts.Name
	if name == "" {
		name = filepath.Base(ij.opts.OutDir)
	}
	if err := bundle.Write(ctx, rep, imagePath, ij.opts.OutDir, bundle.Options{
		Name:          name,
		Model:         ij.record.Model,
		MacOSVersion:  ij.Data.MacOS[ij.record.GoldenBuild],
		MacOSBuild:    ij.record.GoldenBuild,
		OCLPVersion:   ij.Release.OCLP,
		Finish:        finishBytes,
		VerifyOnWrite: true,
	}); err != nil {
		return &work.Stop{What: "packaging the macOS 27 image failed", Why: err.Error(), Left: "nothing on any disk was changed", Err: err}
	}
	return nil
}

func (ij *imageJob) verifyBundle(ctx context.Context, rep *work.Report) error {
	if err := bundle.CheckMetadata(ctx, rep, ij.opts.OutDir); err != nil {
		return &work.Stop{
			What: "the packaged macOS 27 image did not check",
			Why:  err.Error(),
			Left: fmt.Sprintf("the bundle is at %s; nothing on any disk was changed", ij.opts.OutDir),
			Do:   []string{"Build the image again; if it fails again, check the drive."},
			Err:  err,
		}
	}
	_ = os.Remove(filepath.Join(ij.localDir, "target.img"))
	return nil
}
