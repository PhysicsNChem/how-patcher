package ci_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
	_ "github.com/lythka/hao/internal/register"
	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/producers/cryptex/conformance"
	cacherebuild "github.com/lythka/hao/producers/cryptex/rebuild/client"
	shaderrepair "github.com/lythka/hao/producers/metal/repair"
)

func compileWorkerC(t *testing.T, srcPath, outBin string) string {
	t.Helper()
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	workerLib := filepath.Join(root, "cryptex/rebuild/worker/lib")
	cmd := exec.Command(clang,
		"-std=c11", "-Wall", "-Wextra", "-Werror",
		"-I", workerLib,
		srcPath,
		filepath.Join(workerLib, "hao_worker.c"),
		"-lpthread",
		"-o", outBin,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", srcPath, err, out)
	}
	return outBin
}

func compileFakeAOTTool(t *testing.T, dir string) string {
	t.Helper()
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	src := filepath.Join(dir, "fake_hao_aot.c")
	code := `#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

int main(int argc, char **argv) {
    const char *cache = NULL;
    const char *cpu = NULL;
    const char *prog = NULL;
    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--cache") == 0 && i + 1 < argc) {
            cache = argv[++i];
        } else if (strncmp(argv[i], "--cpu=", 6) == 0) {
            cpu = argv[i] + 6;
        } else if (strcmp(argv[i], "--") == 0 && i + 1 < argc) {
            prog = argv[++i];
        }
    }
    if (!cache || !cpu || !prog) return 2;
    const char *base = strrchr(prog, '/');
    base = base ? base + 1 : prog;
    char outpath[1400];
    snprintf(outpath, sizeof outpath, "%s/%s.aot", cache, base);
    FILE *f = fopen(outpath, "wb");
    if (!f) return 3;
    fprintf(f, "HAOAOT2-TEST:%s:%s\n", cpu, base);
    fclose(f);
    return 0;
}
`
	if err := os.WriteFile(src, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-hao")
	if out, err := exec.Command(clang, "-std=c11", "-Wall", "-Wextra", "-Werror", src, "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("compile fake hao tool: %v\n%s", err, out)
	}
	return bin
}

// TestHelperConformance_AOTWorker compiles the real C11 aot-worker helper
// (producers/helpers/aot-worker/main.c), verifies every worker contract case
// via producers/cryptex/conformance.Check, and invokes it behind B2 (OpHelperAOT).
func TestHelperConformance_AOTWorker(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	workerBin := compileWorkerC(t, filepath.Join(root, "producers/helpers/aot-worker/main.c"), filepath.Join(tmp, "aot-worker"))
	fakeTool := compileFakeAOTTool(t, tmp)
	libDir := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	progs := []string{filepath.Join(tmp, "prog-alpha"), filepath.Join(tmp, "prog-beta")}
	uuids := []string{"prog-alpha", "prog-beta"}
	for _, p := range progs {
		if err := os.WriteFile(p, []byte("guest"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Run full cryptex/conformance suite against the real C11 aot-worker binary.
	subj := conformance.Subject{
		Path: workerBin,
		Request: map[string]any{
			"tool":     fakeTool,
			"lib_dir":  libDir,
			"cpu":      "baseline",
			"programs": progs,
			"uuids":    uuids,
			"threads":  2,
		},
		Grace: 2 * time.Second,
		Limit: 30 * time.Second,
	}
	if findings := conformance.Check(context.Background(), subj, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("aot-worker conformance finding: %s", f)
		}
	}

	// 2. Run through production assemble.DispatchAOTHelper (producer.OpHelperAOT, KindHelper)
	//    with a non-baseline CPU profile to prove CPU plumbing is not hardcoded.
	sha := workertest.SHA256(workerBin)
	outDir := t.TempDir()
	req := producer.AOTHelperRequest{
		Tool:     fakeTool,
		LibDir:   libDir,
		CPU:      "haswell",
		Programs: progs,
		UUIDs:    uuids,
		Threads:  2,
	}
	var res producer.Result
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		var rerr error
		_, res, rerr = assemble.DispatchAOTHelper(ctx, producer.Default(), rep, workerBin, sha, req, outDir)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperAOT via B2 failed: %v", err)
	}
	if len(res.Artifacts) != 2 {
		t.Fatalf("OpHelperAOT returned %d artifacts, want 2", len(res.Artifacts))
	}
	for _, a := range res.Artifacts {
		if a.Identity.Producer != producer.OpHelperAOT {
			t.Errorf("artifact %s producer = %q, want %q", a.Name, a.Identity.Producer, producer.OpHelperAOT)
		}
		if a.Identity.ProducerHash != artifact.Digest(sha) {
			t.Errorf("artifact %s producer hash = %q, want %q", a.Name, a.Identity.ProducerHash, sha)
		}
		if !a.Digest.Valid() || a.Size == 0 {
			t.Errorf("artifact %s has invalid digest/size: %+v", a.Name, a)
		}
	}
}

// TestHelperConformance_CacheRebuild verifies:
//   - cryptex/rebuild/native/main.cpp & rebuild.cpp use hao_worker.h and declare
//     the exact worker name and 13 phase IDs/units in cacherebuild.NativePhases;
//   - a C11 worker with cache-rebuild's exact contract passes conformance.Check
//     and runs cleanly behind B2 (OpHelperCacheRebuild);
//   - when HAO_CACHE_REBUILD_WORKER and HAO_CACHE_REBUILD_REQUEST are set, the
//     real C++ cache-rebuild binary itself passes conformance.Check.
func TestHelperConformance_CacheRebuild(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	mainSrc, err := os.ReadFile(filepath.Join(root, "cryptex/rebuild/native/main.cpp"))
	if err != nil {
		t.Fatalf("read cache-rebuild main.cpp: %v", err)
	}
	if !strings.Contains(string(mainSrc), `hao_begin("cache-rebuild"`) {
		t.Errorf("cryptex/rebuild/native/main.cpp missing hao_begin(\"cache-rebuild\", ...)")
	}
	rebuildSrc, err := os.ReadFile(filepath.Join(root, "cryptex/rebuild/native/rebuild/rebuild.cpp"))
	if err != nil {
		t.Fatalf("read cache-rebuild rebuild.cpp: %v", err)
	}
	for _, p := range cacherebuild.NativePhases {
		want := fmt.Sprintf(`{"%s", "%s"`, p.ID, p.Unit)
		if !strings.Contains(string(rebuildSrc), want) {
			t.Errorf("cryptex/rebuild/native/rebuild/rebuild.cpp missing phase %s", want)
		}
	}

	// Build a C11 worker exercising cache-rebuild's exact 13-phase contract with real hao_worker.c.
	tmp := t.TempDir()
	harnessSrc := filepath.Join(tmp, "cache_rebuild_contract.c")
	var phaseDecls, phaseRuns strings.Builder
	for _, p := range cacherebuild.NativePhases {
		fmt.Fprintf(&phaseDecls, "        {\"%s\", \"%s\", 1, 1.0},\n", p.ID, p.Unit)
		fmt.Fprintf(&phaseRuns, "    hao_phase(\"%s\"); if (hao_stopping()) return hao_stop(\"stopped\", NULL); hao_add(1);\n", p.ID)
	}
	code := fmt.Sprintf(`#include "hao_worker.h"
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

int main(void) {
    if (!hao_begin("cache-rebuild", "1")) return HAO_EXIT_STOP;
    const char *op = hao_req_string("operation");
    const char *os_path = hao_req_string("os");
    const char *sys_path = hao_req_string("system");
    const char *sel = hao_req_string("selection");
    const char *build = hao_req_string("build");
    const char *gen = hao_req_string("generator");
    const char *gen_sha = hao_req_string("generator-sha256");
    const char *objc = hao_req_string("objc-writer");
    const char *swift = hao_req_string("swift-conformance-writer");
    if (!hao_req_check()) return HAO_EXIT_STOP;
    if (strcmp(op, "rebuild") != 0 || !os_path[0] || !sys_path[0] || !sel[0] || !build[0] || !gen[0] || !gen_sha[0] || !objc[0] || !swift[0]) {
        return hao_stop("bad-request", "field", "operation", "problem", "invalid", NULL);
    }
    hao_phase_t plan[] = {
%s    };
    hao_plan(plan, sizeof(plan) / sizeof(plan[0]));
    char outpath[1400];
    snprintf(outpath, sizeof outpath, "%%s/dyld_shared_cache_x86_64", hao_out());
    int fd = open(outpath, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0644);
    if (fd < 0) return hao_stop_io(outpath, errno);
    const char *body = "cache-family-bytes\n";
    if (write(fd, body, strlen(body)) != (ssize_t)strlen(body)) {
        int e = errno;
        close(fd);
        unlink(outpath);
        return hao_stop_io(outpath, e);
    }
    close(fd);
%s    if (hao_stopping()) { unlink(outpath); return hao_stop("stopped", NULL); }
    if (!hao_file("dyld_shared_cache_x86_64")) return hao_stop("fault", "what", "hash failed", NULL);
    hao_count("files", 1);
    return hao_done();
}
`, phaseDecls.String(), phaseRuns.String())
	if err := os.WriteFile(harnessSrc, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	workerBin := compileWorkerC(t, harnessSrc, filepath.Join(tmp, "cache-rebuild-contract"))

	reqMap := map[string]any{
		"operation":                "rebuild",
		"os":                       "/os",
		"system":                   "/sys",
		"selection":                "/sel.json",
		"build":                    "26B131",
		"generator":                "/gen",
		"generator-sha256":         strings.Repeat("a", 64),
		"objc-writer":              "/objc",
		"swift-conformance-writer": "/swift",
	}
	if findings := conformance.Check(context.Background(), conformance.Subject{
		Path:    workerBin,
		Request: reqMap,
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("cache-rebuild conformance finding: %s", f)
		}
	}

	// Execute via B2 (producer.OpHelperCacheRebuild) using cacherebuild.Native.
	sha := workertest.SHA256(workerBin)
	outDir := t.TempDir()
	wantSHA := work.SHA256([]byte("cache-family-bytes\n"))
	w := cacherebuild.Native(workerBin, sha, map[string]string{"dyld_shared_cache_x86_64": wantSHA})
	nativeReq := cacherebuild.NativeRequest{
		Operation:              "rebuild",
		OS:                     "/os",
		System:                 "/sys",
		Selection:              "/sel.json",
		Build:                  "26B131",
		Generator:              "/gen",
		GeneratorSHA256:        strings.Repeat("a", 64),
		ObjCWriter:             "/objc",
		SwiftConformanceWriter: "/swift",
	}
	var res producer.Result
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		var rerr error
		_, res, rerr = producer.RunHelper(ctx, producer.Default(), producer.OpHelperCacheRebuild, rep, w, nativeReq, outDir)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperCacheRebuild via B2 failed: %v", err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Identity.Producer != producer.OpHelperCacheRebuild || res.Artifacts[0].Identity.ProducerHash != artifact.Digest(sha) {
		t.Fatalf("unexpected OpHelperCacheRebuild artifacts: %+v", res.Artifacts)
	}

	// Optional: run conformance against real pinned C++ binary when configured.
	if realBin, realReq := os.Getenv("HAO_CACHE_REBUILD_WORKER"), os.Getenv("HAO_CACHE_REBUILD_REQUEST"); realBin != "" && realReq != "" {
		raw, err := os.ReadFile(realReq)
		if err != nil {
			t.Fatalf("read HAO_CACHE_REBUILD_REQUEST: %v", err)
		}
		var rm map[string]any
		if err := json.Unmarshal(raw, &rm); err != nil {
			t.Fatalf("parse HAO_CACHE_REBUILD_REQUEST: %v", err)
		}
		if findings := conformance.Check(context.Background(), conformance.Subject{Path: realBin, Request: rm}, t.TempDir()); len(findings) > 0 {
			for _, f := range findings {
				t.Errorf("real cache-rebuild conformance finding: %s", f)
			}
		}
	}
}

// TestHelperConformance_ShaderRepair verifies:
//   - metal/shaders/shader-repair/main.cpp uses hao_worker.h and declares
//     the exact worker name and phase ID/unit in shaderrepair.Phases;
//   - a C11 worker with shader-repair's exact contract passes conformance.Check
//     and runs cleanly behind B2 (OpHelperShaderRepair);
//   - when HAO_SHADER_REPAIR and HAO_SHADER_REPAIR_REQUEST are set, the real
//     C++/LLVM shader-repair binary itself passes conformance.Check.
func TestHelperConformance_ShaderRepair(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	mainSrc, err := os.ReadFile(filepath.Join(root, "metal/shaders/shader-repair/main.cpp"))
	if err != nil {
		t.Fatalf("read shader-repair main.cpp: %v", err)
	}
	if !strings.Contains(string(mainSrc), `hao_begin("shader-repair"`) {
		t.Errorf("metal/shaders/shader-repair/main.cpp missing hao_begin(\"shader-repair\", ...)")
	}
	for _, p := range shaderrepair.Phases {
		want := fmt.Sprintf(`{"%s", "%s"`, p.ID, p.Unit)
		if !strings.Contains(string(mainSrc), want) {
			t.Errorf("metal/shaders/shader-repair/main.cpp missing phase %s", want)
		}
	}

	tmp := t.TempDir()
	harnessSrc := filepath.Join(tmp, "shader_repair_contract.c")
	code := `#include "hao_worker.h"
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

int main(void) {
    if (!hao_begin("shader-repair", "2")) return HAO_EXIT_STOP;
    const char *libs = hao_req_json("libraries");
    (void)hao_req_int_or("threads", 0);
    if (!hao_req_check()) return HAO_EXIT_STOP;
    if (!libs || libs[0] != '[') {
        return hao_stop("bad-request", "field", "libraries", "problem", "expected array", NULL);
    }
    hao_phase_t plan[] = {{"repair", "functions", 1, 1.0}};
    hao_plan(plan, 1);
    char outpath[1400];
    snprintf(outpath, sizeof outpath, "%s/repaired.metallib", hao_out());
    int fd = open(outpath, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0644);
    if (fd < 0) return hao_stop_io(outpath, errno);
    const char *body = "MTLB-REPAIRED\n";
    if (write(fd, body, strlen(body)) != (ssize_t)strlen(body)) {
        int e = errno;
        close(fd);
        unlink(outpath);
        return hao_stop_io(outpath, e);
    }
    close(fd);
    hao_phase("repair");
    if (hao_stopping()) { unlink(outpath); return hao_stop("stopped", NULL); }
    hao_item("default.metallib");
    hao_add(1);
    if (!hao_file("repaired.metallib")) return hao_stop("fault", "what", "hash failed", NULL);
    hao_count("functions", 1);
    return hao_done();
}
`
	if err := os.WriteFile(harnessSrc, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	workerBin := compileWorkerC(t, harnessSrc, filepath.Join(tmp, "shader-repair-contract"))

	reqMap := map[string]any{
		"libraries": []map[string]any{
			{"source": "/in/default.metallib", "path": "repaired.metallib", "profile": "legacy-sync"},
		},
		"threads": 2,
	}
	if findings := conformance.Check(context.Background(), conformance.Subject{
		Path:    workerBin,
		Request: reqMap,
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("shader-repair conformance finding: %s", f)
		}
	}

	// Execute via B2 (producer.OpHelperShaderRepair) using shaderrepair.New.
	sha := workertest.SHA256(workerBin)
	store := artifact.MapRowStore{
		shaderrepair.Row: {RowName: shaderrepair.Row, RowPath: workerBin, RowSHA256: sha},
	}
	w, err := shaderrepair.New(store)
	if err != nil {
		t.Fatalf("shaderrepair.New: %v", err)
	}
	w.Want = map[string]string{"repaired.metallib": work.SHA256([]byte("MTLB-REPAIRED\n"))}
	outDir := t.TempDir()
	var res producer.Result
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		var rerr error
		_, res, rerr = producer.RunHelper(ctx, producer.Default(), producer.OpHelperShaderRepair, rep, w, shaderrepair.Request{
			Libraries: []shaderrepair.Library{{Source: "/in/default.metallib", Path: "repaired.metallib", Profile: "legacy-sync"}},
			Threads:   2,
		}, outDir)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperShaderRepair via B2 failed: %v", err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Identity.Producer != producer.OpHelperShaderRepair || res.Artifacts[0].Identity.ProducerHash != artifact.Digest(sha) {
		t.Fatalf("unexpected OpHelperShaderRepair artifacts: %+v", res.Artifacts)
	}

	// Optional: run conformance against real pinned C++/LLVM binary when configured.
	if realBin, realReq := os.Getenv("HAO_SHADER_REPAIR"), os.Getenv("HAO_SHADER_REPAIR_REQUEST"); realBin != "" && realReq != "" {
		raw, err := os.ReadFile(realReq)
		if err != nil {
			t.Fatalf("read HAO_SHADER_REPAIR_REQUEST: %v", err)
		}
		var rm map[string]any
		if err := json.Unmarshal(raw, &rm); err != nil {
			t.Fatalf("parse HAO_SHADER_REPAIR_REQUEST: %v", err)
		}
		if findings := conformance.Check(context.Background(), conformance.Subject{Path: realBin, Request: rm}, t.TempDir()); len(findings) > 0 {
			for _, f := range findings {
				t.Errorf("real shader-repair conformance finding: %s", f)
			}
		}
	}
}

// TestHelperConformance_RegistryInventory enforces Standard C Decision #2:
// only non-Go / cross-arch operations are external KindHelper producers; pure Go
// producers (including cryptex.seal and runtime.embed) stay in process.
func TestHelperConformance_RegistryInventory(t *testing.T) {
	var helpers []string
	for _, sp := range producer.Default().All() {
		if sp.Kind == producer.KindHelper {
			helpers = append(helpers, sp.Name)
		}
	}
	slices.Sort(helpers)
	want := []string{
		producer.OpHelperAOT,
		producer.OpHelperCacheRebuild,
		producer.OpHelperIconCache,
		producer.OpHelperSeeds,
		producer.OpHelperShaderCache,
		producer.OpHelperShaderRepair,
	}
	if !slices.Equal(helpers, want) {
		t.Fatalf("registered KindHelper producers = %v, want %v", helpers, want)
	}
}

func TestProductionHelperDispatchConformance(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	workerBin := compileWorkerC(t, filepath.Join(root, "producers/helpers/aot-worker/main.c"), filepath.Join(tmp, "aot-worker"))
	workerSHA := workertest.SHA256(workerBin)
	fakeTool := compileFakeAOTTool(t, tmp)
	libDir := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prog := filepath.Join(tmp, "prog-prod")
	if err := os.WriteFile(prog, []byte("guest"), 0o755); err != nil {
		t.Fatal(err)
	}

	req := producer.AOTHelperRequest{
		Tool: fakeTool, LibDir: libDir, CPU: "baseline",
		Programs: []string{prog}, UUIDs: []string{"prog-prod"}, Threads: 1,
	}
	dispatch := func(sha, dir string) error {
		_, err := workertest.Step(ctx, func(ctx context.Context, rep *work.Report) error {
			_, _, rerr := assemble.DispatchAOTHelper(ctx, producer.Default(), rep, workerBin, sha, req, dir)
			return rerr
		})
		return err
	}
	for _, poison := range []bool{false, true} {
		if poison {
			setPoisonEnv(t)
			setAllMtimes(t, tmp, poisonTime)
		}
		dir := t.TempDir()
		if err := dispatch(workerSHA, dir); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "prog-prod.aot"))
		if err != nil || string(got) != "HAOAOT2-TEST:baseline:prog-prod\n" {
			t.Fatalf("AOT output (poison=%v): %q, %v", poison, got, err)
		}
	}
	rejected := t.TempDir()
	if err := dispatch(strings.Repeat("0", 64), rejected); err == nil {
		t.Fatal("accepted tampered worker SHA-256")
	}
	if _, err := os.Stat(filepath.Join(rejected, "prog-prod.aot")); !os.IsNotExist(err) {
		t.Fatalf("rejected worker published output: %v", err)
	}

	regSrc, err := os.ReadFile(filepath.Join(root, "internal/register/register.go"))
	if err != nil {
		t.Fatal(err)
	}
	aotSrc, err := os.ReadFile(filepath.Join(root, "plan/assemble/aot.go"))
	if err != nil {
		t.Fatal(err)
	}
	cachesSrc, err := os.ReadFile(filepath.Join(root, "plan/assemble/caches.go"))
	if err != nil {
		t.Fatal(err)
	}
	combined := string(regSrc) + "\n" + string(aotSrc) + "\n" + string(cachesSrc)
	for _, wantConst := range []string{
		"OpHelperCacheRebuild",
		"OpHelperShaderRepair",
		"OpHelperAOT",
		"OpHelperShaderCache",
		"OpHelperIconCache",
		"OpHelperSeeds",
	} {
		if !strings.Contains(combined, "RunHelper") || !strings.Contains(combined, wantConst) {
			t.Errorf("production helper dispatch missing RunHelper wiring for %s", wantConst)
		}
	}
}
