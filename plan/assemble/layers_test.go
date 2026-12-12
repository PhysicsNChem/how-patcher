package assemble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/plan/schema3"
	"github.com/lythka/hao/plan/jobs"
)

// These tests run the build's own loop with layers that do next to nothing: the order, the record, and what a failure or a
// stop leaves behind.

// began runs B as a job and waits for its end.
func began(t *testing.T, b *Build) error {
	t.Helper()
	plan, err := b.Plan()
	if err != nil {
		return err
	}
	return jobs.Begin(context.Background(), plan, b.Run).Wait()
}

func readRecord(t *testing.T, c *Config) *pyjson.Object {
	t.Helper()
	p, err := ReadPrior(c.Work)
	must(t, err)
	return p.raw
}

func stepNames(record *pyjson.Object) (names []string) {
	for _, s := range record.List("steps") {
		names = append(names, s.(*pyjson.Object).Str("name"))
	}
	return names
}

// loopBuild is a build whose layers only say that they ran. Its layout attaches the image and mounts two volumes, so the end
// has something to put back.
func loopBuild(t *testing.T) (*Build, *imageFake, *[]string) {
	t.Helper()
	root := t.TempDir()
	c := fixtureConfig(t, root)
	f := &imageFake{image: c.Image, listedAs: c.Image}
	var ran []string
	b := &Build{Config: c, Runner: f, CheckKit: Unchecked("a test"), VolGroup: "/staged/volgroup", Environ: fixtureEnviron, Source: "test", now: fixedClock(),
		pause: func(context.Context, time.Duration) error { return nil }, darwin: 25, layers: map[string]layerFunc{}}
	for _, l := range Layers {
		b.layers[l.Name] = func(a *assembler, ctx context.Context, rep *work.Report) error {
			ran = append(ran, l.Name)
			for _, it := range a.items[l.Name] {
				if err := a.step(ctx, it.step, func(context.Context, *work.Report) error { ran = append(ran, it.step); return nil }); err != nil {
					return err
				}
			}
			return nil
		}
	}
	b.layers["layout"] = func(a *assembler, ctx context.Context, rep *work.Report) error {
		ran = append(ran, "layout")
		if err := a.target.prepare(ctx, a.cmd); err != nil {
			return err
		}
		a.setDevice("system", "disk71s2")
		a.setDevice("data", "disk71s3")
		a.mounted = []string{"system", "data"}
		return nil
	}
	return b, f, &ran
}

func TestTheLayersRunInOrderAndTheRecordHasPythonsFields(t *testing.T) {
	b, f, ran := loopBuild(t)
	must(t, began(t, b))
	var want []string
	for _, l := range Layers {
		want = append(want, l.Name)
		switch l.Name {
		case "recipes":
			want = append(want, "recipe darwin27-kernel", "recipe golden-gate-userspace", "recipe hao", "recipe selectors", "recipe metal")
		case "posts":
			want = append(want, "post esp")
		}
	}
	if !reflect.DeepEqual(*ran, want) {
		t.Fatalf("ran %v", *ran)
	}
	record := readRecord(t, b.Config)
	if got := stepNames(record); !reflect.DeepEqual(got, want) {
		t.Fatalf("the record's steps: %v", got)
	}
	for _, s := range record.List("steps") {
		if row := s.(*pyjson.Object); !complete(row) || !row.Has("started") || !row.Has("seconds") {
			t.Fatalf("a step's row: %s", pyjson.Dumps(row, -1, false))
		}
	}
	wantKeys := []string{
		"attached_device", "commands", "configuration", "configuration_sha256", "date", "group_uuid",
		"manifests", "operation", "owners_fixed", "revision", "snapshot", "source_sha256",
		"status", "steps", "unit", "validation", "volumes",
	}
	if got := slices.Sorted(slices.Values(record.Keys())); !reflect.DeepEqual(got, wantKeys) {
		t.Fatalf("build.json has %v\nwant %v", got, wantKeys)
	}
	if record.Str("status") != "assembled" || record.Get("attached_device") != nil || record.Str("operation") != "golden-first-image" {
		t.Fatalf("status %q", record.Str("status"))
	}
	if got, want := record.Str("configuration_sha256"), work.SHA256(pyjson.Dumps(b.Config.raw, -1, true)); got != want {
		t.Fatalf("configuration_sha256 %s", got)
	}
	if !pyjson.Equal(record.Get("configuration"), b.Config.raw) {
		t.Fatal("the configuration is not in the record as it was given")
	}
	// the end: unmounted in reverse order, then the image detached
	calls := joined(f.calls)
	work := b.Config.Work
	if got := calls[len(calls)-3:]; !reflect.DeepEqual(got, []string{"diskutil unmount " + work + "/mnt/data", "diskutil unmount " + work + "/mnt/system",
		"hdiutil detach /dev/disk70"}) {
		t.Fatalf("the end: %v", got)
	}
	commands := record.List("commands")
	if len(commands) != len(calls) || commands[0].(*pyjson.Object).Str("log") != filepath.Join(work, "command-000.log") {
		t.Fatalf("%d commands recorded of %d", len(commands), len(calls))
	}
	if _, err := os.Stat(filepath.Join(work, "command-000.log")); err != nil {
		t.Fatal(err)
	}
}

func TestAFailedLayerLeavesEverythingUnmountedAndARecord(t *testing.T) {
	b, f, ran := loopBuild(t)
	b.layers["hardware"] = func(*assembler, context.Context, *work.Report) error { return errors.New("the overlay does not fit") }
	err := began(t, b)
	var stop *work.Stop
	if !errors.As(err, &stop) || stop.What != "building macOS 27 stopped in the step hardware" || stop.Why != "the overlay does not fit" ||
		!strings.HasPrefix(stop.Left, "everything is unmounted") || !strings.Contains(stop.Do[0], "goes on at this step") {
		t.Fatalf("got %#v", err)
	}
	if slices.Contains(*ran, "recipes") {
		t.Fatal("a layer ran after the failed one")
	}
	record := readRecord(t, b.Config)
	if record.Str("status") != "failed" || record.Str("error") != "the overlay does not fit" || record.Get("attached_device") != nil {
		t.Fatalf("record: status %q error %q", record.Str("status"), record.Str("error"))
	}
	steps := record.List("steps")
	if last := steps[len(steps)-1].(*pyjson.Object); last.Str("name") != "hardware" || complete(last) {
		t.Fatalf("the last step: %s", pyjson.Dumps(last, -1, false))
	}
	calls := joined(f.calls)
	if calls[len(calls)-1] != "hdiutil detach /dev/disk70" {
		t.Fatalf("the image was not detached: %v", calls)
	}
	// the record of a run that failed in a layer that can be run again lets another run go on
	prior, err := ReadPrior(b.Config.Work)
	must(t, err)
	if at, err := ResumePoint(b.Config, prior, false); err != nil || Layers[at].Name != "hardware" {
		t.Fatalf("resume: %d %v", at, err)
	}
}

// failing is a runner that lets some commands fail.
type failing struct {
	Runner
	fail func(argv []string) bool
}

func (f failing) Run(ctx context.Context, c Call) ([]byte, error) {
	out, err := f.Runner.Run(ctx, c)
	if err == nil && f.fail(c.Argv) {
		return nil, failed{c.Argv}
	}
	return out, err
}

func TestAnUnmountFailureKeepsTheImageAttachedAndFailsTheBuild(t *testing.T) {
	b, f, _ := loopBuild(t)
	data := filepath.Join(b.Config.Work, "mnt/data")
	b.Runner = failing{f, func(argv []string) bool { return strings.Join(argv, " ") == "diskutil unmount "+data }}
	err := began(t, b)
	var stop *work.Stop
	if !errors.As(err, &stop) || !strings.Contains(stop.Left, "still mounted") {
		t.Fatalf("got %v", err)
	}
	record := readRecord(t, b.Config)
	if record.Str("status") != "failed" || record.Str("attached_device") != "/dev/disk70" || len(record.List("cleanup_errors")) != 1 {
		t.Fatalf("status %q attached %v", record.Str("status"), record.Get("attached_device"))
	}
	if slices.ContainsFunc(joined(f.calls), func(c string) bool {
		return strings.HasPrefix(c, "hdiutil detach") || strings.HasPrefix(c, "diskutil eject")
	}) {
		t.Fatal("the image was detached with a volume mounted")
	}
}

func TestCloseRetriesTransientUnmountFailure(t *testing.T) {
	b, f, _ := loopBuild(t)
	sys := filepath.Join(b.Config.Work, "mnt/system")
	tries := 0
	b.Runner = failing{f, func(argv []string) bool {
		if strings.Join(argv, " ") == "diskutil unmount "+sys {
			tries++
			return tries <= 2
		}
		return false
	}}
	must(t, began(t, b))
	if tries != 3 {
		t.Fatalf("expected 3 unmount attempts for system, got %d", tries)
	}
	record := readRecord(t, b.Config)
	if record.Str("status") != "assembled" || record.Get("attached_device") != nil {
		t.Fatalf("status %q attached %v", record.Str("status"), record.Get("attached_device"))
	}
	calls := joined(f.calls)
	if calls[len(calls)-1] != "hdiutil detach /dev/disk70" {
		t.Fatalf("expected image detach after retry succeeded, got %v", calls[len(calls)-1])
	}
}

func TestAStopInTheMiddleOfALayerPutsEverythingBack(t *testing.T) {
	b, f, ran := loopBuild(t)
	inLayer := make(chan struct{})
	b.layers["golden-finalize"] = func(_ *assembler, ctx context.Context, _ *work.Report) error {
		close(inLayer)
		<-ctx.Done()
		return context.Cause(ctx)
	}
	plan, err := b.Plan()
	must(t, err)
	job := jobs.Begin(context.Background(), plan, b.Run)
	<-inLayer
	job.Stop()
	err = job.Wait()
	if !errors.Is(err, work.ErrStopped) {
		t.Fatalf("got %v", err)
	}
	if slices.Contains(*ran, "boot-and-esp") {
		t.Fatal("a layer ran after the stop")
	}
	calls := joined(f.calls)
	work := b.Config.Work
	if got := calls[len(calls)-3:]; !reflect.DeepEqual(got, []string{"diskutil unmount " + work + "/mnt/data", "diskutil unmount " + work + "/mnt/system",
		"hdiutil detach /dev/disk70"}) {
		t.Fatalf("after the stop: %v", got)
	}
	record := readRecord(t, b.Config)
	if record.Str("status") != "failed" || record.Get("attached_device") != nil || !strings.Contains(record.Str("error"), "stopped") {
		t.Fatalf("record: %q %q", record.Str("status"), record.Str("error"))
	}
	if got := stepNames(record); got[len(got)-1] != "golden-finalize" {
		t.Fatalf("steps: %v", got)
	}
}

func TestTheRecordIsOnTheDiskAfterEveryStep(t *testing.T) {
	b, _, _ := loopBuild(t)
	var seen *pyjson.Object
	b.layers["hardware"] = func(a *assembler, _ context.Context, _ *work.Report) error {
		seen = readRecord(t, a.config) // as a run that lost power here would leave it
		return nil
	}
	must(t, began(t, b))
	if seen.Str("status") != "failed" || !strings.Contains(seen.Str("error"), "interrupted after step boot-and-esp") {
		t.Fatalf("status %q error %q", seen.Str("status"), seen.Str("error"))
	}
	at, err := ResumePoint(b.Config, &Prior{Work: b.Config.Work, raw: seen}, false)
	if err != nil || Layers[at].Name != "hardware" {
		t.Fatalf("a run that lost power in hardware resumes at %d: %v", at, err)
	}
}

func TestTheKitIsCheckedBeforeAnythingElse(t *testing.T) {
	b, f, ran := loopBuild(t)
	b.CheckKit = nil
	if err := began(t, b); err == nil || !strings.Contains(err.Error(), "how the kit's files are checked") {
		t.Fatalf("a build without a kit check: %v", err)
	}
	b.CheckKit = func(context.Context, *work.Report) error { return errors.New("kernel differs from the list") }
	err := began(t, b)
	if err == nil || !strings.Contains(err.Error(), "kernel differs from the list") || len(*ran) != 0 || len(f.calls) != 0 {
		t.Fatalf("got %v after %v and %d commands", err, *ran, len(f.calls))
	}
	if readRecord(t, b.Config).Str("status") != "failed" {
		t.Fatal("no record of the refused kit")
	}
}

func TestAWorkFolderThatIsThereBelongsToAnotherRun(t *testing.T) {
	b, f, _ := loopBuild(t)
	must(t, os.MkdirAll(b.Config.Work, 0o755))
	if err := began(t, b); err == nil || len(f.calls) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestRunnerOnlyFactsNeverComeFromTheEnvironment(t *testing.T) {
	b, _, _ := loopBuild(t)
	b.Environ = append(slices.Clone(fixtureEnviron), "GOLDEN_CRYPTEX_CACHE=/elsewhere/cryptex", "HAO_CACHE_FAMILY_STORE=/elsewhere/family",
		"HAO_TARGET_DATA=/elsewhere/target.json", "HAO_TARGET_MODEL=Elsewhere1,1", "HAO_CACHE_PHASE=install")
	b.Config = b.Config.with("environment", pyjson.New().Set("HAO_TARGET_MODEL", "MacBookPro9,2").Set("PYTHONPATH", "/staged/site"))
	a, _, err := b.prepare()
	must(t, err)
	want := map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "HOME": "/var/root", "LANG": "C", "PYTHONPATH": "/staged/site",
		"HAO_TARGET_MODEL": "MacBookPro9,2", "OCLP_PYTHON": "/staged/python"}
	if !reflect.DeepEqual(a.environment, want) {
		t.Fatalf("environment: %v", a.environment)
	}
}

func TestFinishKinds(t *testing.T) {
	c := fixtureConfig(t, "/r")
	if kinds, err := finishKinds(c); err != nil || len(kinds) != 0 {
		t.Fatalf("none: %v %v", kinds, err)
	}
	for _, bad := range [][]any{{"firmlinks"}, {"seal"}, {"flags", "snapshot"}} {
		if _, err := finishKinds(c.with("finish", bad)); err == nil {
			t.Errorf("finish %v was taken", bad)
		}
	}
	if kinds, err := finishKinds(c.with("finish", []any{"snapshot", "firmlinks"})); err != nil || !reflect.DeepEqual(kinds, FinishKinds) {
		t.Fatalf("both: %v %v", kinds, err)
	}
	// a disk the assembly writes is the target itself: nothing can be left to it
	disk := diskConfig(t).with("finish", []any{"snapshot"})
	b := &Build{Config: disk, Runner: &diskOnly{disk: newDiskFake()}, CheckKit: Unchecked("a test"), VolGroup: "/staged/volgroup"}
	if _, _, err := b.prepare(); err == nil || !strings.Contains(err.Error(), "finish steps are for an image") {
		t.Fatalf("finish with a disk: %v", err)
	}
}

func TestAnInterruptedRecordWriteKeepsThePreviousOne(t *testing.T) {
	dir := t.TempDir()
	must(t, writeRecord(dir, pyjson.New().Set("status", "failed").Set("step", "cache-build")))
	replaceFile = func(string, string) error { return errors.New("interrupted") }
	defer func() { replaceFile = os.Rename }()
	if err := writeRecord(dir, pyjson.New().Set("status", "assembled")); err == nil {
		t.Fatal("no error")
	}
	got, err := os.ReadFile(filepath.Join(dir, "build.json"))
	must(t, err)
	if string(got) != "{\n  \"status\": \"failed\",\n  \"step\": \"cache-build\"\n}\n" {
		t.Fatalf("build.json: %s", got)
	}
}

// prior is the record of a run of the fixture's configuration, under OLD, that completed the layers before STOPPED and then
// the EXTRA steps.
func priorAt(t *testing.T, old, stopped string, extra ...string) *Prior {
	t.Helper()
	c := fixtureConfig(t, old)
	steps := []any{}
	for _, l := range Layers {
		if l.Name == stopped {
			steps = append(steps, pyjson.New().Set("name", l.Name).Set("started", 1.0))
			break
		}
		steps = append(steps, pyjson.New().Set("name", l.Name).Set("started", 1.0).Set("seconds", 1.0).Set("complete", true))
	}
	for _, name := range extra {
		row := pyjson.New().Set("name", strings.TrimSuffix(name, "!")).Set("started", 1.0)
		if strings.HasSuffix(name, "!") {
			row.Set("complete", true)
		}
		steps = append(steps, row)
	}
	raw := pyjson.New().Set("status", "failed").Set("configuration", c.raw).Set("steps", steps)
	return &Prior{Work: c.Work, raw: raw}
}

func TestResumePoint(t *testing.T) {
	c := fixtureConfig(t, "/local-b") // another LOCAL: the paths below it differ, and are the same paths
	at := func(p *Prior, after bool) string {
		i, err := ResumePoint(c, p, after)
		if err != nil {
			return err.Error()
		}
		return "at " + Layers[i].Name
	}
	for _, name := range []string{"boot-and-esp", "hardware", "cache-build", "posts"} {
		if got := at(priorAt(t, "/local-a", name), false); got != "at "+name {
			t.Errorf("%s: %s", name, got)
		}
	}
	for _, name := range []string{"layout", "golden-system", "group-volumes", "golden-finalize", "recipes", "cache-install", "snapshot", "efi-bundle"} {
		if got := at(priorAt(t, "/local-a", name), false); !strings.Contains(got, "stopped in step "+name+", which cannot be run again") ||
			!strings.HasSuffix(got, "resumable: cache-build, boot-and-esp, hardware, posts") {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := at(priorAt(t, "/local-a", "posts", "post esp"), false); !strings.Contains(got, "stopped in step posts after post esp started") {
		t.Errorf("posts after a post started: %s", got)
	}
	if got := at(priorAt(t, "/local-a", "posts", "overlay esp!"), false); !strings.Contains(got, "after overlay esp started") {
		t.Errorf("posts after an overlay: %s", got)
	}
	done := priorAt(t, "/local-a", "none")
	if got := at(done, false); !strings.Contains(got, "nothing to resume") {
		t.Errorf("every step complete: %s", got)
	}
	done.raw.Set("status", "assembled")
	if got := at(done, false); got != "the run to resume did not fail (status assembled)" {
		t.Errorf("a run that did not fail: %s", got)
	}
	// another kit
	other := priorAt(t, "/local-a", "hardware")
	hooks := other.raw.Obj("configuration").List("hooks")
	other.raw.Obj("configuration").Set("hooks", hooks[:len(hooks)-1]).Set("cache_family", "/local-a/family")
	if got := at(other, false); got != "the kit's configuration differs from the failed run's (cache_family, hooks): start from an empty disk" {
		t.Errorf("another kit: %s", got)
	}
	// the disk may have another name after a restart, and the image is the failed run's
	renamed := priorAt(t, "/local-a", "boot-and-esp")
	renamed.raw.Obj("configuration").Set("disk", "disk0").Set("confirm_disk", "disk0").Set("image", "/elsewhere.img")
	if got := at(renamed, false); got != "at boot-and-esp" {
		t.Errorf("another disk name: %s", got)
	}
}

func TestResumePointAfterTheSnapshot(t *testing.T) {
	c := fixtureConfig(t, "/local-b")
	try := func(p *Prior) string {
		i, err := ResumePoint(c, p, true)
		if err != nil {
			return err.Error()
		}
		return "at " + Layers[i].Name
	}
	snapshot := pyjson.New().Set("volume_uuid", "SYSTEM-UUID").Set("snapshots", []any{}).Set("sealed", nil)
	p := priorAt(t, "/local-a", "posts", "post esp!", "post second")
	if got := try(p); !strings.Contains(got, "recorded no snapshot") {
		t.Errorf("no snapshot recorded: %s", got)
	}
	p.raw.Set("snapshot", snapshot)
	if got := try(p); got != "at posts" {
		t.Errorf("after the snapshot: %s", got)
	}
	if got := try(priorAt(t, "/local-a", "efi-bundle")); !strings.Contains(got, "recorded no snapshot") {
		t.Errorf("efi-bundle without a snapshot: %s", got)
	}
	// a run from before that record: its bless --create-snapshot with status 0
	old := priorAt(t, "/local-a", "posts", "post esp")
	old.raw.Set("commands", []any{pyjson.New().Set("command", toList([]string{"bless", "--mount", "/local-a/work/mnt/system", "--create-snapshot"})).Set("returncode", 1)})
	if got := try(old); !strings.Contains(got, "recorded no snapshot") {
		t.Errorf("a failed bless: %s", got)
	}
	v, _ := pyjson.Decode([]byte(`[{"command": ["bless", "--mount", "/local-a/work/mnt/system", "--create-snapshot"], "returncode": 0}]`))
	old.raw.Set("commands", v)
	if got := try(old); got != "at posts" {
		t.Errorf("a successful bless: %s", got)
	}
	for _, name := range []string{"hardware", "recipes", "snapshot"} {
		if got := try(priorAt(t, "/local-a", name)); !strings.Contains(got, "stopped in step "+name+", before its snapshot completed") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestRecipeStepsFollowSchema3Plan(t *testing.T) {
	dir := t.TempDir()
	anyReq := schema3.Requires{
		OS:       schema3.Constraint{Any: true},
		Donor:    schema3.Constraint{Any: true},
		CPU:      schema3.Constraint{Any: true},
		GPU:      schema3.Constraint{Any: true},
		Firmware: schema3.Constraint{Any: true},
	}
	plan, err := schema3.Plan([]*schema3.Patch{
		{
			Schema: schema3.SchemaVersion, ID: "golden-gate-userspace", Version: 1, Summary: "userspace",
			Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Requires: anyReq,
			Mkdir: []schema3.MkdirItem{{Path: "usr/lib/hao", Mode: "0755", Reason: "dir"}},
		},
		{
			Schema: schema3.SchemaVersion, ID: "selectors", Version: 1, Summary: "selectors",
			Status: delta.StatusTested, Pack: "base", Stage: schema3.StageOCLPHook, Requires: anyReq,
			Mkdir: []schema3.MkdirItem{{Path: "usr/lib/selectors", Mode: "0755", Reason: "dir"}},
		},
		{
			Schema: schema3.SchemaVersion, ID: "esp", Version: 1, Summary: "esp",
			Status: delta.StatusTested, Pack: "base", Stage: schema3.StageEFI, Part: delta.PartEFI, Requires: anyReq,
			Mkdir: []schema3.MkdirItem{{Path: "EFI/OC", Mode: "0755", Reason: "dir"}},
		},
	}, schema3.TargetEnv{OS: "26B131", Donor: "25G342"}, schema3.SelectOptions{})
	must(t, err)
	planFile := filepath.Join(dir, "schema3-plan.json")
	must(t, schema3.WritePlanFile(planFile, plan))

	c := fixtureConfig(t, dir).with("schema3", pyjson.New().Set("plan", planFile))
	// Mark selectors and esp as direct-only (no legacy hook/post script) so schema3 drives them.
	hooks0 := slices.Clone(c.raw.List("hooks"))
	hooks0[3] = pyjson.New().Set("name", "selectors").Set("kc_hook", nil)
	c = c.with("hooks", hooks0).with("posts", []any{pyjson.New().Set("name", "esp").Set("script", nil)})

	b := &Build{Config: c, Runner: &imageFake{}, CheckKit: Unchecked("a test"), VolGroup: "/staged/volgroup"}
	a, _, err := b.prepare()
	must(t, err)
	if got := itemSteps(a.items["recipes"]); !reflect.DeepEqual(got, []string{"recipe darwin27-kernel", "schema3 golden-gate-userspace",
		"recipe golden-gate-userspace", "recipe hao", "schema3 selectors", "recipe metal"}) {
		t.Fatalf("recipes: %v", got)
	}
	if got := itemSteps(a.items["posts"]); !reflect.DeepEqual(got, []string{"schema3 esp"}) {
		t.Fatalf("posts: %v", got)
	}
	// the cache rebuild splits the set
	hooks := append(slices.Clone(c.raw.List("hooks")[:2]), pyjson.New().Set("name", "cache").Set("kc_hook", "/staged/cache/kc-hook.sh"))
	hooks = append(hooks, c.raw.List("hooks")[2:]...)
	b.Config = c.with("hooks", hooks).with("cache_rebuild_hook", "cache")
	a, _, err = b.prepare()
	must(t, err)
	if got := itemSteps(a.items["recipes"]); len(got) != 3 || got[2] != "recipe golden-gate-userspace" {
		t.Fatalf("recipes before the cache: %v", got)
	}
	if got := itemSteps(a.items["cache-build"]); !reflect.DeepEqual(got, []string{"recipe cache build"}) {
		t.Fatalf("cache-build: %v", got)
	}
	if got := itemSteps(a.items["cache-install"]); !reflect.DeepEqual(got, []string{"recipe cache install", "recipe hao", "schema3 selectors", "recipe metal"}) {
		t.Fatalf("cache-install: %v", got)
	}
	// a kit's own cache recipe is one step of this program, at the install layer's turn: nothing to go on from
	split := b.Config
	const testCacheHook = "golden-gate-shared-cache-install"
	hooks[2] = pyjson.New().Set("name", testCacheHook).Set("kc_hook", "/staged/cache/kc-hook.sh")
	b.Config = c.with("hooks", hooks).with("cache_rebuild_hook", testCacheHook)
	b.Config.kitDir = "/kit"
	a, _, err = b.prepare()
	must(t, err)
	if got := itemSteps(a.items["cache-install"]); len(a.items["cache-build"]) != 0 || got[0] != "recipe "+testCacheHook+" install" {
		t.Fatalf("a kit's cache layers: %v, %v", itemSteps(a.items["cache-build"]), got)
	}
	b.Config = split
	plan2, err := b.Plan()
	must(t, err)
	if len(plan2.Steps) != 1+len(Layers)+3+1+4+1 || plan2.Steps[0].ID != stepCheckKit {
		t.Fatalf("the plan has %d steps", len(plan2.Steps))
	}
	// Pure schema3 mode (empty Hooks & Posts) builds the full plan directly from schema3-plan.json.
	b.Config = c.with("hooks", []any{}).with("posts", []any{}).with("cache_rebuild_hook", "")
	a, _, err = b.prepare()
	must(t, err)
	if got := itemSteps(a.items["recipes"]); !reflect.DeepEqual(got, []string{"schema3 golden-gate-userspace", "schema3 selectors"}) {
		t.Fatalf("pure schema3 recipes: %v", got)
	}
	if got := itemSteps(a.items["posts"]); !reflect.DeepEqual(got, []string{"schema3 esp"}) {
		t.Fatalf("pure schema3 posts: %v", got)
	}
	// refusals, before anything is touched
	for why, change := range map[string]func() *Config{
		"no src/kc-hook.sh and the schema3 plan does not install it: required-fix": func() *Config {
			return c.with("hooks", append(slices.Clone(c.raw.List("hooks")), pyjson.New().Set("name", "required-fix").Set("kc_hook", nil)))
		},
		"cache rebuild hook must appear exactly once":               func() *Config { return c.with("cache_rebuild_hook", "absent") },
		"cache rebuild must follow source recipes and run its hook": func() *Config { return c.with("cache_rebuild_hook", "golden-gate-userspace") },
		"post recipe has no apply.sh":                               func() *Config { return c.with("posts", []any{pyjson.New().Set("name", "later").Set("script", nil)}) },
	} {
		b.Config = change()
		if _, err := b.Plan(); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("want %q, got %v", why, err)
		}
	}
}
