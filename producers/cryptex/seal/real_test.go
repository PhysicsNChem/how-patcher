package cryptex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/producers/cryptex/seal/cachefix"
	"github.com/lythka/hao/producers/cryptex/rebuild/client"
	"howett.net/plist"
)

// The tests in this file read Apple's files and the records of real builds, which are not in the repository. Each
// names what it needs in the environment and is skipped without it. None needs root or changes a volume.
//
//	HAO_CRYPTEX_RECIPE   a copy of golden-gate-userspace's staged folder (the kit's hooks/NN-golden-gate-userspace)
//	HAO_CRYPTEX_PYTHON   the kit's Python
//	HAO_CRYPTEX_ENTRY    entry.json of a stored image pair the Python step built from the same rows
//	HAO_CRYPTEX_WORK     a folder for this test's own files, on the volume of the files it copies
//	HAO_TARGET_MODEL, HAO_TARGET_DATA   the target

func need(t *testing.T, names ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, n := range names {
		if out[n] = os.Getenv(n); out[n] == "" {
			t.Skip("no " + n)
		}
	}
	return out
}

// runPython starts the kit's Python for a reference answer, as the recipe's program would be started.
func runPython(ctx context.Context, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = errors.New(err.Error() + ": " + string(exit.Stderr))
	}
	return out, err
}

func realTarget(t *testing.T) cachefix.Target {
	target := cachefix.Target{Model: os.Getenv("HAO_TARGET_MODEL")}
	if name := os.Getenv("HAO_TARGET_DATA"); name != "" {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		target.Data = data
	}
	return target
}

func entryOf(t *testing.T, path string) *pyjson.Object {
	t.Helper()
	o, err := readObject(path)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// TestRealRepair makes every repair of Apple's x86_64 family as the step makes them, all in Go, and compares the files
// with the Python step's on the same family and the record with the one the Python step wrote in a real build.
//
//	HAO_CRYPTEX_FAMILY     the x86_64 family as RosettaOS ships it
//	HAO_CRYPTEX_ARM64E     the folder of the arm64e family of the same build
//	HAO_CRYPTEX_REFERENCE  cachefix/testdata/reference.py's result for the same family
func TestRealRepair(t *testing.T) {
	e := need(t, "HAO_CRYPTEX_FAMILY", "HAO_CRYPTEX_ARM64E", "HAO_CRYPTEX_REFERENCE", "HAO_CRYPTEX_RECIPE", "HAO_CRYPTEX_ENTRY", "HAO_CRYPTEX_WORK")
	dir := filepath.Join(e["HAO_CRYPTEX_WORK"], "repair")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	names, _ := filepath.Glob(filepath.Join(e["HAO_CRYPTEX_FAMILY"], cachefix.Stem+"*"))
	for _, n := range names { // a new copy every run
		if out, err := exec.Command("/bin/cp", "-c", n, filepath.Join(dir, filepath.Base(n))).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	u := &Step{Tools: Tools{Say: func(s string) { t.Log(s) }}, Recipe: e["HAO_CRYPTEX_RECIPE"], Target: realTarget(t)}
	counts := pyjson.New()
	if err := u.repair(context.Background(), dir, e["HAO_CRYPTEX_ARM64E"], counts); err != nil {
		t.Fatal(err)
	}
	var reference struct{ Files map[string]string }
	if err := readJSON(e["HAO_CRYPTEX_REFERENCE"], &reference); err != nil {
		t.Fatal(err)
	}
	equal := 0
	for name, want := range reference.Files {
		got, err := work.HashFile(context.Background(), nil, filepath.Join(dir, name), nil)
		if err != nil || got != want {
			t.Errorf("%s: sha256 %s, the Python step's %s (%v)", name, got, want, err)
		} else {
			equal++
		}
	}
	built := entryOf(t, e["HAO_CRYPTEX_ENTRY"]).Obj("counts")
	var same []string
	for _, key := range counts.Keys() {
		got, want := pyjson.Dumps(counts.Get(key), 1, false), pyjson.Dumps(built.Get(key), 1, false)
		if string(got) != string(want) {
			t.Errorf("%s:\n%s\nthe build's record:\n%s", key, got, want)
		} else {
			same = append(same, key)
		}
	}
	// the keys come in the order the Python step records them
	order := slices.DeleteFunc(slices.Clone(built.Keys()), func(k string) bool { return !counts.Has(k) })
	if !slices.Equal(order, counts.Keys()) {
		t.Errorf("order of the record: %v, the build's %v", counts.Keys(), order)
	}
	t.Logf("%d of %d files as the Python step's; %d record entries byte for byte as the real build's: %s", equal, len(reference.Files), len(same), strings.Join(same, " "))
}

// TestRealGate asks the gate about Apple's System and cache and compares the answer with the Python module's.
//
//	HAO_CRYPTEX_SYSTEM   a mounted System volume
//	HAO_CRYPTEX_ROSETTA  RosettaOS, attached read-only
func TestRealGate(t *testing.T) {
	e := need(t, "HAO_CRYPTEX_SYSTEM", "HAO_CRYPTEX_ROSETTA", "HAO_CRYPTEX_RECIPE", "HAO_CRYPTEX_PYTHON")
	var data cachefix.Prespecialization
	if err := readJSON(filepath.Join(e["HAO_CRYPTEX_RECIPE"], "prespecialization.json"), &data); err != nil {
		t.Fatal(err)
	}
	dyld := filepath.Join(e["HAO_CRYPTEX_ROSETTA"], dyldDir)
	g, err := cachefix.GatePrespecialization(e["HAO_CRYPTEX_SYSTEM"], dyld, &data)
	code := "import json, sys\nsys.path.insert(0, sys.argv[1])\nimport prespecialization\ntry:\n    print(json.dumps(prespecialization.gate(sys.argv[2], sys.argv[3])))\n" +
		"except SystemExit as error:\n    print(json.dumps({'refused': str(error)}))\n"
	out, kitErr := runPython(context.Background(), e["HAO_CRYPTEX_PYTHON"], "-I", "-B", "-c", code, e["HAO_CRYPTEX_RECIPE"], e["HAO_CRYPTEX_SYSTEM"], dyld)
	if kitErr != nil {
		t.Fatal(kitErr)
	}
	var want struct {
		Refused    string
		Overridden int
		Dropped    int64    `json:"descriptor_slots_dropped"`
		Without    []string `json:"ignored_without_swift"`
		Gone       []string `json:"gone_null_slots"`
	}
	if err := json.Unmarshal(out, &want); err != nil {
		t.Fatal(err, string(out))
	}
	if want.Refused != "" {
		if err == nil || err.Error() != want.Refused {
			t.Fatalf("the gate: %v\nthe Python module refuses: %s", err, want.Refused)
		}
		t.Logf("refused in the Python module's words: %s", want.Refused)
		return
	}
	if err != nil || g.Overridden != want.Overridden || g.Dropped != want.Dropped || !slices.Equal(g.Without, want.Without) || !slices.Equal(g.Gone, want.Gone) {
		t.Fatalf("the gate: %+v %v\nthe Python module: %s", g, err, out)
	}
	t.Logf("as the Python module: %s", strings.TrimSpace(string(out)))
}

// realImages stands in for the tools that make, mount and seal a new image, on real data and without root: a new
// image's volume is a folder, mounted by a link. Apple's images are attached for real, read-only. A copy keeps
// contents, links and modes; owners, flags and attributes need root and are the builder's to show.
type realImages struct {
	t       *testing.T
	folders string            // one folder per new image
	devices map[string]string // device -> image file
	mounts  map[string]string // device -> mount point
	sealed  map[string]bool
	log     []string
	next    int
	fail    string // a command that starts with this fails
	apples  string // the folder with the clones of Apple's images
}

func (r *realImages) volume(image string) string {
	return filepath.Join(r.folders, strings.TrimLeft(filepath.Base(image), "."))
}

func (r *realImages) run(ctx context.Context, tool string, args ...string) ([]byte, error) {
	line := filepath.Base(tool) + " " + strings.Join(args, " ")
	r.log = append(r.log, line)
	if r.fail != "" && strings.Contains(line, r.fail) {
		return nil, errors.New(line + ": failed for the test")
	}
	last := args[len(args)-1]
	real := func(name string, args ...string) ([]byte, error) { return apple(ctx, name, args...) }
	switch filepath.Base(tool) {
	case "hdiutil":
		// only Apple's images, which are clones of one's own in the recipe's folder, are attached for real, read-only
		apples := strings.HasPrefix(last, r.apples+"/") && slices.Contains(args, "-readonly")
		switch {
		case args[0] == "attach" && !apples:
			r.next++
			device := fmt.Sprintf("/dev/disk9%d", r.next)
			r.devices[device] = last
			if i := slices.Index(args, "-mountpoint"); i >= 0 {
				r.mounts[device] = args[i+1]
				if err := errors.Join(os.Remove(args[i+1]), os.Symlink(r.volume(last), args[i+1])); err != nil {
					return nil, err
				}
			}
			return plist.Marshal(map[string]any{"system-entities": []any{map[string]any{"dev-entry": device, "content-hint": "41504653-0000-11AA-AA11-00306543ECAC"}}}, plist.XMLFormat)
		case args[0] == "info":
			out, err := real(tool, args...)
			var listed map[string]any
			if err == nil {
				_, err = plist.Unmarshal(out, &listed)
			}
			if err != nil {
				return nil, err
			}
			images, _ := listed["images"].([]any)
			for device, image := range r.devices {
				entity := map[string]any{"dev-entry": device}
				if at, ok := r.mounts[device]; ok {
					entity["mount-point"] = at
				}
				images = append(images, map[string]any{"image-path": image, "system-entities": []any{entity}})
			}
			listed["images"] = images
			return plist.Marshal(listed, plist.XMLFormat)
		case args[0] == "detach" && r.devices[last] != "":
			if at, ok := r.mounts[last]; ok {
				if err := errors.Join(os.Remove(at), os.Mkdir(at, 0o755)); err != nil {
					return nil, err
				}
			}
			delete(r.devices, last)
			delete(r.mounts, last)
			return nil, nil
		}
		if args[0] == "attach" && !apples || strings.HasPrefix(last, "/dev/disk9") {
			return nil, errors.New("the stand-in does not pass this on: " + line)
		}
		return real(tool, args...) // Apple's images, read-only
	case "newfs_apfs":
		r.sealed[r.devices[last]] = false
		return nil, os.MkdirAll(r.volume(r.devices[last]), 0o755)
	case "apfs_prepare_cryptex":
		r.sealed[r.devices[last]] = true
		return []byte("Root hash: a stand-in\n"), nil
	case "diskutil":
		if image, ours := r.devices[last]; args[0] == "info" && ours {
			return plist.Marshal(map[string]any{"VolumeName": "Cryptex", "Sealed": r.sealed[image]}, plist.XMLFormat)
		}
		if args[0] == "info" {
			return real(tool, args...)
		}
		return nil, nil // enableOwnership
	case "ditto": // contents, links and modes
		return real("/bin/cp", "-RPX", args[len(args)-2], last)
	case "cp":
		return real(tool, args...)
	case "chflags":
		return nil, nil
	}
	return nil, errors.New("the stand-in has no answer for: " + line)
}

// TestRealStep runs the whole step on real data, with the stand-in for the image tools: Apple's three images, the
// recipes' own programs, the real cache repairs, and with HAO_STEP_CACHE the source audit of a real System, the
// rebuild (HAO_STEP_REBUILD: the release's worker itself; otherwise the family HAO_STEP_FAMILIES stages) and the
// fold. The folder that would be the OS image stays in HAO_STEP_WORK/images/golden-gate-os.dmg for a listing.
//
//	HAO_CRYPTEX_RECIPE   a copy of golden-gate-userspace's staged folder (Apple's images in it: clones of one's own)
//	HAO_STEP_SYSTEM      a System one may change: a copy of a System before the fold
//	HAO_STEP_WORK        an empty folder for everything the step writes
//	HAO_STEP_DRIVERKIT   the Tahoe DriverKit donor folder
//	HAO_STEP_CACHE       a copy of golden-gate-shared-cache-install's staged folder; unset for RosettaOS's repaired cache
//	HAO_STEP_FAIL        a part of a command of the image tools, or "rebuild": that command fails, and the test shows
//	                     what the stop left
func TestRealStep(t *testing.T) {
	e := need(t, "HAO_CRYPTEX_RECIPE", "HAO_STEP_SYSTEM", "HAO_STEP_WORK", "HAO_STEP_DRIVERKIT")
	base := e["HAO_STEP_WORK"]
	preboot, data := filepath.Join(base, "preboot"), filepath.Join(base, "data")
	current := filepath.Join(preboot, group, "cryptex1/current")
	for path, body := range map[string]string{filepath.Join(current, "os.dmg"): "the earlier OS image", filepath.Join(current, "os.clone.dmg"): "the earlier OS image",
		filepath.Join(current, "app.dmg"): "the earlier App image", filepath.Join(data, "private/var/db/hao/.keep"): "", filepath.Join(base, "mounts/.keep"): ""} {
		put(t, path, body)
	}
	if err := os.Remove(filepath.Join(base, "mounts/.keep")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(preboot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	r := &realImages{t: t, folders: filepath.Join(base, "images"), devices: map[string]string{}, mounts: map[string]string{}, sealed: map[string]bool{}, fail: os.Getenv("HAO_STEP_FAIL"),
		apples: filepath.Join(e["HAO_CRYPTEX_RECIPE"], "inputs/golden_gate_userspace")}
	tools := Tools{DMG: testDMG{run: r.run}, Apple: r.run, Say: func(s string) { t.Log(s) }}
	var owned []string
	s := &Step{Tools: tools, System: e["HAO_STEP_SYSTEM"], Group: group,
		Recipe: e["HAO_CRYPTEX_RECIPE"], Cache: os.Getenv("HAO_STEP_CACHE"), Families: os.Getenv("HAO_STEP_FAMILIES"), DriverKit: ownDonor(t, e["HAO_STEP_DRIVERKIT"], base),
		Target: realTarget(t), Temp: filepath.Join(base, "mounts"),
		euid: func() int { return 0 }}
	if r.fail == "rebuild" || os.Getenv("HAO_STEP_REBUILD") == "" {
		s.rebuilds = func(context.Context, cacherebuild.NativeRequest, string) error {
			if r.fail == "rebuild" {
				return errors.New("the rebuild failed for the test")
			}
			return errors.New("no family is staged and HAO_STEP_REBUILD is not set")
		}
	}
	// not root: what the step would give a file is noted, not done
	setOwner = func(path string, uid, gid int) error {
		owned = append(owned, fmt.Sprintf("owner %d:%d %s", uid, gid, strings.TrimPrefix(path, base)))
		return nil
	}
	setFlags = func(path string, flags int) error {
		owned = append(owned, fmt.Sprintf("flags %#x %s", flags, strings.TrimPrefix(path, base)))
		return nil
	}
	defer func() { setOwner, setFlags = syscall.Chown, syscall.Chflags }()
	began := time.Now()
	prepStage := t.TempDir()
	var v views
	mounts, err := s.mountFolder(&v)
	if err != nil {
		t.Fatal(err)
	}
	rosetta, err := s.view(context.Background(), &v, filepath.Join(s.Recipe, "inputs/golden_gate_userspace/rosetta.dmg"), mounts, "rosetta", false)
	if err != nil {
		_ = v.close()
		t.Fatal(err)
	}
	if _, err := PrepareToStage(context.Background(), s.System, rosetta, s.Recipe, s.Group, prepStage); err != nil {
		_ = v.close()
		t.Fatal(err)
	}
	_ = v.close()
	if rec, rerr := os.ReadFile(filepath.Join(prepStage, filepath.FromSlash(recordPath))); rerr == nil {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(s.System, recordPath)), 0o755)
		_ = os.WriteFile(filepath.Join(s.System, recordPath), rec, 0o644)
	}
	sealStage := t.TempDir()
	_, _, _, err = s.ApplyToStage(context.Background(), nil, sealStage)
	t.Logf("%.0f s; %d commands of the image tools: %d images made, %d sealed", time.Since(began).Seconds(), len(r.log), count(r.log, "newfs_apfs "), count(r.log, "apfs_prepare_cryptex "))
	listed, _ := apple(context.Background(), "/usr/bin/hdiutil", "info")
	if left := must(os.ReadDir(s.Temp)); len(left) != 0 || len(r.devices) != 0 || strings.Contains(string(listed), base) {
		t.Errorf("mount points or attached images were left: %v %v", left, r.devices)
	}
	if r.fail != "" {
		var stop *work.Stop
		if !errors.As(err, &stop) {
			t.Fatalf("the failure is no stop: %v", err)
		}
		t.Logf("stopped: %s\n  why: %s\n  left: %s\n  do: %s", stop.What, stop.Why, stop.Left, stop.Do)
		for _, name := range []string{"os.dmg", "os.clone.dmg"} {
			if read(t, filepath.Join(current, name)) != "the earlier OS image" {
				t.Errorf("%s was replaced", name)
			}
		}
		t.Logf("on Preboot: %v; in the workspace: %v", names(current), names(filepath.Join(data, "private/var/db/hao/cache-install", group)))
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range owned {
		t.Log("as root the step gives: " + line)
	}
	t.Logf("on Preboot: %v; the workspace is gone: %v", names(current), !exists(filepath.Join(data, "private/var/db/hao/cache-install", group)))
	t.Logf("the step's record:\n%s", read(t, filepath.Join(s.System, recordPath)))
	if s.Cache != "" {
		t.Logf("the fold's record:\n%s", read(t, filepath.Join(s.System, foldRecord)))
	}
}

// ownDonor is a copy of the donor folder DONOR in BASE whose manifest gives the files to this account and no flags: the
// owners and system flags are root's to give, and are said in the log. The files are clones, their checksums the donor's.
func ownDonor(t *testing.T, donor, base string) string {
	dir := filepath.Join(base, "driverkit")
	if out, err := exec.Command("/bin/cp", "-c", "-R", donor+"/", dir).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	var m map[string]any
	if err := readJSON(filepath.Join(donor, "manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	for _, v := range m["entries"].([]any) {
		r := v.(map[string]any)
		t.Logf("as root the step gives %s: owner %v:%v, mode %v, flags %v", r["path"], r["uid"], r["gid"], r["mode"], r["flags"])
		r["uid"], r["gid"], r["flags"] = os.Getuid(), os.Getgid(), "0"
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func names(dir string) []string {
	var out []string
	for _, e := range must(os.ReadDir(dir)) {
		out = append(out, e.Name())
	}
	return out
}
