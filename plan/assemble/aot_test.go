package assemble

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/pyjson"
)

// A kit's set with the hao runtime gets the AOT caches step after its last recipe, before the snapshot: at the end of
// the recipes, or of the cache's install layer when the set rebuilds the cache. A set without the runtime, or a
// configuration that is not a kit's, has none.
func TestAOTCachesFollowTheLastRecipe(t *testing.T) {
	dir := t.TempDir()
	c := fixtureConfig(t, dir)
	hooks := slices.Clone(c.raw.List("hooks"))
	hooks = append(hooks, pyjson.New().Set("name", "hao-runtime").Set("kc_hook", "/staged/hao-runtime/kc-hook.sh"),
		pyjson.New().Set("name", "golden-gate-native-identities").Set("kc_hook", "/staged/ids/kc-hook.sh"))
	b := &Build{Config: c.with("hooks", hooks), Runner: &imageFake{}, CheckKit: Unchecked("a test"), VolGroup: "/staged/volgroup"}
	a, _, err := b.prepare()
	must(t, err)
	if slices.Contains(itemSteps(a.items["recipes"]), stepAOT) {
		t.Fatal("a configuration that is not a kit's has no AOT step")
	}
	b.Config.kitDir = "/kit"
	a, _, err = b.prepare()
	must(t, err)
	got := itemSteps(a.items["recipes"])
	if got[len(got)-1] != stepAOT || got[len(got)-2] != "recipe golden-gate-native-identities" {
		t.Fatalf("recipes: %v", got)
	}
	// with the cache rebuild: at the end of its install layer
	const testCacheHook = "golden-gate-shared-cache-install"
	split := append(slices.Clone(hooks[:2]), pyjson.New().Set("name", testCacheHook).Set("kc_hook", "/staged/cache/kc-hook.sh"))
	b.Config = c.with("hooks", append(split, hooks[2:]...)).with("cache_rebuild_hook", testCacheHook)
	b.Config.kitDir = "/kit"
	a, _, err = b.prepare()
	must(t, err)
	if got := itemSteps(a.items["cache-install"]); got[len(got)-1] != stepAOT || slices.Contains(itemSteps(a.items["recipes"]), stepAOT) {
		t.Fatalf("cache-install: %v; recipes: %v", got, itemSteps(a.items["recipes"]))
	}
	plan, err := b.Plan()
	must(t, err)
	var ids []string
	for _, s := range plan.Steps {
		ids = append(ids, string(s.ID))
	}
	at := slices.Index(ids, stepAOT)
	if at < 0 || ids[at+1] != "snapshot" {
		t.Fatalf("the AOT step is not just before the snapshot: %v", ids)
	}
	// no runtime, no step
	b.Config = c
	b.Config.kitDir = "/kit"
	a, _, err = b.prepare()
	must(t, err)
	for layer, items := range a.items {
		if slices.Contains(itemSteps(items), stepAOT) {
			t.Fatalf("%s has an AOT step without the runtime", layer)
		}
	}
}

func TestStageAOTToolCopiesGeneratorAndLibsPlain(t *testing.T) {
	sysDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(sysDir, "usr/libexec"), 0o755))
	must(t, os.MkdirAll(filepath.Join(sysDir, "usr/lib/hao"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, "usr/libexec/hao"), []byte("hao-bin"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, "usr/lib/hao/libhao.dylib"), []byte("libhao"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, "usr/lib/hao/libhao_identity.dylib"), []byte("libid"), 0o755))
	must(t, os.WriteFile(filepath.Join(sysDir, "usr/lib/hao/unrelated.txt"), []byte("ignore"), 0o644))

	sys, err := os.OpenRoot(sysDir)
	must(t, err)
	defer sys.Close()

	dir, tool, err := stageAOTTool(sys)
	must(t, err)
	defer os.RemoveAll(dir)

	if filepath.Dir(tool) != dir || filepath.Base(tool) != "hao" {
		t.Fatalf("unexpected tool path %q in %q", tool, dir)
	}
	for name, want := range map[string]string{"hao": "hao-bin", "libhao.dylib": "libhao", "libhao_identity.dylib": "libid"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		must(t, err)
		if string(got) != want {
			t.Fatalf("%s: got %q, want %q", name, got, want)
		}
		st, err := os.Stat(filepath.Join(dir, name))
		must(t, err)
		if st.Mode().Perm() != 0o755 {
			t.Fatalf("%s mode %o, want 0755", name, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated.txt")); !os.IsNotExist(err) {
		t.Fatalf("unrelated file should not be copied: %v", err)
	}

	// Missing libhao.dylib must fail and clean up scratch.
	must(t, os.Remove(filepath.Join(sysDir, "usr/lib/hao/libhao.dylib")))
	if badDir, _, err := stageAOTTool(sys); err == nil {
		_ = os.RemoveAll(badDir)
		t.Fatal("expected error when libhao.dylib is missing")
	}
}

func TestAssemblePreflightChecksAOTGeneratorBeforeLayout(t *testing.T) {
	b, w := firstLayers(t)
	b.darwin = 27
	b.machine = "arm64"
	b.Config.kitDir = "/kit"

	stage := t.TempDir()
	filesDir := filepath.Join(stage, "overlay-files")
	must(t, os.MkdirAll(filepath.Join(filesDir, "usr/libexec"), 0o755))
	must(t, os.MkdirAll(filepath.Join(filesDir, "usr/lib/hao"), 0o755))
	must(t, os.WriteFile(filepath.Join(filesDir, "usr/libexec/hao"), []byte("hao-bin"), 0o755))
	must(t, os.WriteFile(filepath.Join(filesDir, "usr/lib/hao/libhao.dylib"), []byte("libhao"), 0o755))
	planFile := filepath.Join(stage, "overlay-plan.json")
	must(t, os.WriteFile(planFile, []byte(`{"format": 1, "steps": [{"name": "hao-runtime-fold-catalog", "mode": "hook"}]}`), 0o644))

	b.Config = b.Config.with("hooks", []any{
		pyjson.New().Set("name", "hao-runtime-fold-catalog").Set("folder", "/staged/rt").Set("kc_hook", "/staged/rt/kc-hook.sh"),
	}).with("overlays", pyjson.New().Set("plan", planFile).Set("files", filesDir))
	w.config = b.Config
	w.fail = func(a []string) bool { return len(a) == 2 && filepath.Base(a[0]) == "hao" && a[1] == "--defs-formats" }

	err := began(t, b)
	var stop *work.Stop
	if !errors.As(err, &stop) || !strings.Contains(stop.What, "AOT cache generator") {
		t.Fatalf("expected AOT generator preflight Stop, got %v", err)
	}
	calls := joined(w.calls)
	if index(calls, "hdiutil attach") >= 0 || index(calls, "diskutil partitionDisk") >= 0 {
		t.Fatalf("layout ran despite AOT preflight failure:\n%s", strings.Join(calls, "\n"))
	}
}

func TestRefreshAOTRequiresWorkerAndCPU(t *testing.T) {
	sysDir := t.TempDir()
	sysRoot, err := os.OpenRoot(sysDir)
	must(t, err)
	defer sysRoot.Close()
	a := &assembler{
		config: &Config{},
		roots:  map[string]*os.Root{"system": sysRoot},
		mounts: map[string]string{"system": sysDir},
		cmd:    &commands{say: func(string) {}},
	}
	// Missing aot_cpu MUST fail (no hardcoded baseline fallback).
	_, err = work.RunStep(t.Context(), "aot", a.refreshAOT)
	if err == nil || !strings.Contains(err.Error(), "aot_cpu") {
		t.Fatalf("negative control FAILED: refreshAOT accepted missing aot_cpu: %v", err)
	}
}
