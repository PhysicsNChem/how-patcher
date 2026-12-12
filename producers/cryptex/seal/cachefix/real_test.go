package cachefix

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestRealFamily repairs Apple's own x86_64 cache family and compares each step with the recipe's Python on the same
// files. It needs, and is skipped without:
//
//	HAO_CACHEFIX_PRISTINE   a folder with the family as RosettaOS ships it
//	HAO_CACHEFIX_ARM64E     the folder with the arm64e family of the same build
//	HAO_CACHEFIX_RECIPE     the recipe's staged folder (its data files)
//	HAO_CACHEFIX_REFERENCE  what testdata/reference.py wrote for the same family (run it with the kit's Python, -B)
//	HAO_CACHEFIX_WORK       a folder on the pristine family's volume; the test makes a new copy there
//	HAO_TARGET_MODEL, HAO_TARGET_DATA   the target, as the recipe's step gets them
func TestRealFamily(t *testing.T) {
	pristine, work := os.Getenv("HAO_CACHEFIX_PRISTINE"), os.Getenv("HAO_CACHEFIX_WORK")
	if pristine == "" || work == "" {
		t.Skip("no real cache family")
	}
	recipe := os.Getenv("HAO_CACHEFIX_RECIPE")
	var want struct {
		Plans      map[string]map[string][][]any
		Resigned   []string
		Swift      map[string]int64
		Files      map[string]string
		ImagePaths []string `json:"image_paths"`
	}
	load(t, os.Getenv("HAO_CACHEFIX_REFERENCE"), &want)
	var locators Locators
	var gates Gates
	var data Prespecialization
	load(t, filepath.Join(recipe, "compat-locators.json"), &locators)
	load(t, filepath.Join(recipe, "model-gates.json"), &gates)
	load(t, filepath.Join(recipe, "prespecialization.json"), &data)
	target := Target{Model: os.Getenv("HAO_TARGET_MODEL")}
	if name := os.Getenv("HAO_TARGET_DATA"); name != "" {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		target.Data = b
	}
	// a new copy every run: a result of an earlier run proves nothing
	dir := filepath.Join(work, "family")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(pristine, Stem+"*"))
	if err != nil || len(names) == 0 {
		t.Fatal("no family", err)
	}
	for _, n := range names {
		if out, err := exec.Command("/bin/cp", "-c", n, filepath.Join(dir, filepath.Base(n))).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	x, err := OpenX86(dir)
	if err != nil {
		t.Fatal(err)
	}
	planners := []struct {
		name string
		plan func() (*Plan, error)
	}{
		{"trackpad", func() (*Plan, error) { return x.Trackpad(locators) }},
		{"endpoint", func() (*Plan, error) { return x.EndpointSecurity(locators) }},
		{"routine", func() (*Plan, error) { return x.CoreRoutine(locators) }},
		{"matrix", x.MPSMatrix}, {"audio", x.AudioNoConsole},
		{"gates", func() (*Plan, error) { return x.ModelGates(gates, target) }},
		{"swift", func() (*Plan, error) { return PlanSwift(dir, os.Getenv("HAO_CACHEFIX_ARM64E")) }},
		{"carrier", nil},
		{"prespecialization", func() (*Plan, error) { return PlanPrespecialization(dir, &data) }},
	}
	merged := &Plan{}
	for _, p := range planners {
		theirs := &Plan{}
		for _, name := range slices.Sorted(mapKeys(want.Plans[p.name])) {
			for _, e := range want.Plans[p.name][name] {
				before, _ := hex.DecodeString(e[1].(string))
				after, _ := hex.DecodeString(e[2].(string))
				theirs.Add(name, Edit{int64(e[0].(float64)), before, after, e[3].(string)})
			}
		}
		if p.plan == nil { // the carrier is planned in package identity: its plan is taken as it is
			merged.Merge(theirs)
			continue
		}
		ours, err := p.plan()
		if err != nil {
			t.Fatalf("%s: %v", p.name, err)
		}
		if got, want := slices.Sorted(slices.Values(ours.Names())), slices.Sorted(slices.Values(theirs.Names())); !slices.Equal(got, want) {
			t.Fatalf("%s: files %v, the reference has %v", p.name, got, want)
		}
		count := 0
		for _, name := range ours.Names() {
			if !reflect.DeepEqual(ours.Edits(name), theirs.Edits(name)) {
				t.Errorf("%s: %s: the edits differ from the reference\n%v\n%v", p.name, name, ours.Edits(name), theirs.Edits(name))
			}
			count += len(ours.Edits(name))
		}
		t.Logf("%s: %d edits in %v, equal to the reference", p.name, count, ours.Names())
		merged.Merge(ours)
	}
	x.Close()
	if t.Failed() {
		return
	}
	var resigned []string
	files, _ := familyFiles(dir, Stem)
	files = append(files, Stem+".symbols") // the reference re-signs every file but .map and .atlas
	slices.Sort(files)
	for _, name := range files {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		if merged.Has(name) {
			if err := Apply(path, merged.Edits(name)); err != nil {
				t.Fatal(name, err)
			}
		}
		wrote, err := Resign(path, merged.Has(name))
		if err != nil {
			t.Fatal(name, err)
		}
		if wrote {
			resigned = append(resigned, name)
		}
	}
	if !slices.Equal(resigned, want.Resigned) {
		t.Errorf("re-signed %v, the reference %v", resigned, want.Resigned)
	}
	images, totals, issues, err := VerifySwift(dir, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{"images": int64(images), "types": totals.Types, "proto": totals.Proto, "protos": totals.Protos, "bad": int64(len(issues))}
	if !reflect.DeepEqual(got, want.Swift) {
		t.Errorf("Swift check %v, the reference %v", got, want.Swift)
	}
	paths, err := ImagePaths(dir)
	if err != nil || !slices.Equal(paths, want.ImagePaths) {
		t.Errorf("image paths differ from the reference (%d, %d) %v", len(paths), len(want.ImagePaths), err)
	}
	equal := 0
	for name, sum := range want.Files {
		if have := hash(t, filepath.Join(dir, name)); have != sum {
			t.Errorf("%s: sha256 %s, the reference %s", name, have, sum)
		} else {
			equal++
		}
	}
	t.Logf("%d of %d files have the reference's sha256; re-signed %s; Swift %v", equal, len(want.Files), strings.Join(resigned, " "), got)
}

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		t.Fatal(name, err)
	}
}

func hash(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}
