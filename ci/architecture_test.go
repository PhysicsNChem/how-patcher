package ci_test

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lythka/hao/core/producer"
	_ "github.com/lythka/hao/internal/register"
)

const repoModulePrefix = "github.com/lythka/hao"

// narrowScreensPlanAPI locks the exact set of plan/* packages that screens/
// may import. Screens must consume only this narrow UI/job-control surface and
// never touch planner internals, assemble, kit, pipeline, or disk.
var narrowScreensPlanAPI = map[string]bool{
	repoModulePrefix + "/plan/jobs":  true,
	repoModulePrefix + "/plan/sys":   true,
	repoModulePrefix + "/plan/trust": true,
}

func classifyRelPath(relSlash string) (layer, sub string, ok bool) {
	parts := strings.Split(relSlash, "/")
	if len(parts) < 2 {
		return "", "", false
	}
	switch parts[0] {
	case "core", "disk", "producers", "plan", "screens", "cmd", "ci":
		return parts[0], strings.Join(parts[1:], "/"), true
	case "internal":
		if parts[1] == "register" || parts[1] == "genstamp" {
			return "internal/" + parts[1], strings.Join(parts[2:], "/"), true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

func isRepoImport(imp string) bool {
	return imp == repoModulePrefix || strings.HasPrefix(imp, repoModulePrefix+"/")
}

func isStdlibImport(imp string) bool {
	first, _, _ := strings.Cut(imp, "/")
	return !strings.Contains(first, ".")
}

// repoSkipRelDirs lists top-level non-Go or vendored directories excluded by
// repository-relative path (never by basename, so nested packages such as
// producers/runtime/ or plan/build/ are always checked).
var repoSkipRelDirs = map[string]bool{
	".git":        true,
	".gocache":    true,
	"store":       true,
	"build":       true,
	"runtime":     true,
	"third_party": true,
}

func checkLayerMatrix(root string) (checked, runtimeChecked int, errs []string) {
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if repoSkipRelDirs[relSlash] || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		layer, sub, ok := classifyRelPath(relSlash)
		if !ok {
			errs = append(errs, "unclassified Go file "+relSlash+": every Go package must belong to core, disk, producers, plan, screens, cmd, internal/{register,genstamp}, or ci")
			return nil
		}
		checked++
		if strings.HasPrefix(relSlash, "producers/runtime/") {
			runtimeChecked++
		}

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			errs = append(errs, "parse "+relSlash+": "+err.Error())
			return nil
		}
		for _, impSpec := range file.Imports {
			imp := strings.Trim(impSpec.Path.Value, `"`)
			if imp == "C" {
				continue
			}

			// internal/register may ONLY be imported by cmd/ and ci/.
			if imp == repoModulePrefix+"/internal/register" && layer != "cmd" && layer != "ci" {
				errs = append(errs, relSlash+": forbidden import of "+imp+" (only cmd/ and ci/ may wire producers)")
				continue
			}

			switch layer {
			case "core":
				if !isStdlibImport(imp) && !strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" {
					errs = append(errs, relSlash+" (core): forbidden import "+strconv.Quote(imp)+" (core must depend only on core + Go stdlib)")
				}
			case "disk":
				if isRepoImport(imp) &&
					!strings.HasPrefix(imp, repoModulePrefix+"/disk/") && imp != repoModulePrefix+"/disk" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" {
					errs = append(errs, relSlash+" (disk): forbidden repo import "+strconv.Quote(imp)+" (disk may import only disk + core)")
				}
			case "producers":
				if isRepoImport(imp) {
					if strings.HasPrefix(imp, repoModulePrefix+"/core/") || imp == repoModulePrefix+"/core" {
						continue
					}
					const pfx = repoModulePrefix + "/producers/"
					if !strings.HasPrefix(imp, pfx) {
						errs = append(errs, relSlash+" (producers): forbidden repo import "+strconv.Quote(imp)+" (producers may import only core + same producer family)")
						continue
					}
					srcFamily := strings.SplitN(sub, "/", 2)[0]
					dstRel := strings.TrimPrefix(imp, pfx)
					dstFamily := strings.SplitN(dstRel, "/", 2)[0]
					if dstFamily != srcFamily && dstRel != "edit/codesig" {
						errs = append(errs, relSlash+" (producers): forbidden cross-family producer import "+srcFamily+" -> "+dstRel)
					}
				}
			case "plan":
				if isRepoImport(imp) &&
					!strings.HasPrefix(imp, repoModulePrefix+"/plan/") && imp != repoModulePrefix+"/plan" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/disk/") && imp != repoModulePrefix+"/disk" {
					errs = append(errs, relSlash+" (plan): forbidden repo import "+strconv.Quote(imp)+" (plan may import only plan + core + disk)")
				}
			case "screens":
				if isRepoImport(imp) {
					if strings.HasPrefix(imp, repoModulePrefix+"/screens/") || imp == repoModulePrefix+"/screens" ||
						strings.HasPrefix(imp, repoModulePrefix+"/core/") || imp == repoModulePrefix+"/core" {
						continue
					}
					if narrowScreensPlanAPI[imp] {
						continue
					}
					errs = append(errs, relSlash+" (screens): forbidden repo import "+strconv.Quote(imp)+" (screens may import only screens, core, and narrow plan API: plan/jobs, plan/sys, plan/trust)")
				}
			case "cmd":
				if strings.HasPrefix(imp, repoModulePrefix+"/producers/") {
					errs = append(errs, relSlash+" (cmd): forbidden direct producer import "+strconv.Quote(imp)+" (cmd is wiring only; use internal/register)")
				}
			case "internal/genstamp":
				if !isStdlibImport(imp) {
					errs = append(errs, relSlash+" (internal/genstamp): forbidden non-stdlib import "+strconv.Quote(imp))
				}
			}
		}
		return nil
	})
	if err != nil {
		errs = append(errs, "walk repo: "+err.Error())
	}
	return checked, runtimeChecked, errs
}

// TestAllGoFilesClassifiedAndRespectLayerMatrix checks EVERY .go file in the
// repository — including *_test.go, producers/runtime/*, and build-tagged files —
// against the layer import matrix and rejects any unclassified package.
func TestAllGoFilesClassifiedAndRespectLayerMatrix(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	checked, runtimeChecked, errs := checkLayerMatrix(root)
	for _, msg := range errs {
		t.Error(msg)
	}
	if checked < 500 {
		t.Fatalf("expected to classify and check >500 Go files, only saw %d", checked)
	}
	if runtimeChecked < 30 {
		t.Fatalf("expected producers/runtime/ to be checked (>30 files), only saw %d", runtimeChecked)
	}
}

func checkNoProducerRegistryDispatch(root string) []string {
	producersRoot := filepath.Join(root, "producers")
	fset := token.NewFileSet()
	var errs []string
	err := filepath.WalkDir(producersRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		producerAliases := map[string]bool{}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == repoModulePrefix+"/core/producer" {
				if imp.Name != nil {
					producerAliases[imp.Name.Name] = true
				} else {
					producerAliases["producer"] = true
				}
			}
		}
		if len(producerAliases) == 0 {
			return nil
		}
		rel, _ := filepath.Rel(producersRoot, path)
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if producerAliases[id.Name] && sel.Sel.Name == "Default" {
				pos := fset.Position(sel.Pos())
				errs = append(errs, "producers/"+filepath.ToSlash(rel)+":"+strconv.Itoa(pos.Line)+": forbidden producer.Default() call inside producer package (plan owns composition)")
			}
			return true
		})
		return nil
	})
	if err != nil {
		errs = append(errs, "walk producers/: "+err.Error())
	}
	return errs
}

// TestNoProducerRegistryDispatch enforces that NO producer package calls
// producer.Default() to dispatch another producer through the global registry.
// Plan exclusively owns composition and producer dependencies.
func TestNoProducerRegistryDispatch(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range checkNoProducerRegistryDispatch(root) {
		t.Error(msg)
	}
}

// TestRegisterIsPureWiringOnly verifies internal/register/register.go contains
// only producer wiring and no embedded implementation logic (no filesystem/exec I/O).
func TestRegisterIsPureWiringOnly(t *testing.T) {
	regPath := filepath.Join("..", "internal", "register", "register.go")
	data, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 220 {
		t.Errorf("internal/register/register.go grew to %d lines (limit 220): keep implementation logic inside owning producer packages", len(lines))
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, regPath, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	forbiddenCalls := map[string]map[string]bool{
		"os":   {"OpenRoot": true, "ReadFile": true, "WriteFile": true, "MkdirAll": true, "RemoveAll": true, "Create": true},
		"exec": {"Command": true, "CommandContext": true},
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if fns, ok := forbiddenCalls[id.Name]; ok && fns[sel.Sel.Name] {
			pos := fset.Position(sel.Pos())
			t.Errorf("internal/register/register.go:%d: forbidden I/O call %s.%s (register must be pure wiring)", pos.Line, id.Name, sel.Sel.Name)
		}
		return true
	})
}

// TestModuleGraphInvariants verifies that the 5 layer go.mod files preserve
// the compile-time module dependency rules (Standard A4):
//   - core: zero dependencies (stdlib only)
//   - disk: only core among repo modules
//   - producers: only core among repo modules
//   - plan: only core and disk among repo modules
//   - screens: only core and plan directly (disk may appear only as // indirect via plan); never producers or root
func TestModuleGraphInvariants(t *testing.T) {
	type rule struct {
		dir           string
		forbidAllDeps bool
		allowedDirect map[string]bool
		allowedIndir  map[string]bool
	}
	rules := []rule{
		{
			dir:           "core",
			forbidAllDeps: true,
		},
		{
			dir:           "disk",
			allowedDirect: map[string]bool{repoModulePrefix + "/core": true},
		},
		{
			dir:           "producers",
			allowedDirect: map[string]bool{repoModulePrefix + "/core": true},
		},
		{
			dir: "plan",
			allowedDirect: map[string]bool{
				repoModulePrefix + "/core": true,
				repoModulePrefix + "/disk": true,
			},
		},
		{
			dir: "screens",
			allowedDirect: map[string]bool{
				repoModulePrefix + "/core": true,
				repoModulePrefix + "/plan": true,
			},
			allowedIndir: map[string]bool{
				repoModulePrefix + "/disk": true,
			},
		},
	}

	for _, r := range rules {
		modFile := filepath.Join("..", r.dir, "go.mod")
		var mod struct {
			Require []struct {
				Path     string
				Indirect bool
			}
		}
		readGoManifest(t, "mod", modFile, &mod)
		for _, req := range mod.Require {
			dep := req.Path
			if r.forbidAllDeps {
				t.Errorf("%s must have zero dependencies (stdlib only), found %s", modFile, dep)
			} else if isRepoImport(dep) &&
				!r.allowedDirect[dep] && !(req.Indirect && r.allowedIndir[dep]) {
				t.Errorf("%s has forbidden repo dependency %s (indirect=%t)", modFile, dep, req.Indirect)
			}
		}
	}
}

// Use Go's parser for quoted paths, directive blocks and indirect requirements.
func readGoManifest(t *testing.T, kind, file string, dst any) {
	t.Helper()
	out, err := exec.Command("go", kind, "edit", "-json", file).CombinedOutput()
	if err != nil {
		t.Fatalf("read %s: %v\n%s", file, err, out)
	}
	if err := json.Unmarshal(out, dst); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
}

// TestAllWorkspaceModulesBuildStandaloneWithGoWorkOff verifies every module in
// go.work builds and passes go vet independently with GOWORK=off so go.work
// cannot mask broken module boundaries.
func TestAllWorkspaceModulesBuildStandaloneWithGoWorkOff(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	var workspace struct{ Use []struct{ DiskPath string } }
	readGoManifest(t, "work", filepath.Join(root, "go.work"), &workspace)
	if len(workspace.Use) == 0 {
		t.Fatal("go.work listed zero modules")
	}
	for _, entry := range workspace.Use {
		mod := entry.DiskPath
		t.Run(mod, func(t *testing.T) {
			cmd := exec.Command("go", "vet", "./...")
			cmd.Dir = filepath.Join(root, filepath.FromSlash(mod))
			cmd.Env = append(os.Environ(),
				"GOWORK=off",
				"GOPROXY=off",
				"GOTOOLCHAIN=local",
				"GOFLAGS=-mod=readonly",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("standalone GOWORK=off go vet ./... failed in %s: %v\n%s", mod, err, out)
			}
		})
	}
}

func checkNonPureInProcessProducers(reg *producer.Registry) []string {
	var errs []string
	for _, sp := range reg.All() {
		if sp.Kind == producer.KindHelper || sp.Pure {
			continue
		}
		errs = append(errs, "non-pure producer "+strconv.Quote(sp.Name)+" registered: all in-process producers must be Pure: true")
	}
	return errs
}

func checkProducersDirectDiskTools(root string) []string {
	var errs []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "producers"), func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		found := false
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if strings.Contains(s, "hdiutil") || strings.Contains(s, "diskutil") {
				found = true
				return false
			}
			return true
		})
		if found {
			rel, _ := filepath.Rel(root, path)
			errs = append(errs, "producer file "+filepath.ToSlash(rel)+" invokes hdiutil/diskutil directly (disk exclusively owns mounting/mutation)")
		}
		return nil
	})
	if err != nil {
		errs = append(errs, "walk producers/: "+err.Error())
	}
	return errs
}

var forbiddenPlanTokens = []string{
	"MacBookPro9,2",
	"26B131",
	"darwin27-kernel",
	"hao-opencore",
	"gen-icons",
	"gen-seeds",
	"gen-shaders",
	"golden-gate-userspace",
	"hd4000-planes",
	"golden-gate-hd4000-planes",
	"hao-runtime-fold-catalog",
	"golden-gate-shared-cache-install",
	"golden-gate-control-center-guards",
	"golden-gate-model-gates-mbp92",
}

func checkHardcodedPlanLiterals(root string) []string {
	var errs []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "plan"), func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		var hits []string
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, tok := range forbiddenPlanTokens {
				if strings.Contains(s, tok) {
					hits = append(hits, tok)
				}
			}
			return true
		})
		if len(hits) > 0 {
			slices.Sort(hits)
			hits = slices.Compact(hits)
			rel, _ := filepath.Rel(root, path)
			errs = append(errs, "hardcoded recipe/model/build literal in "+filepath.ToSlash(rel)+" ("+strings.Join(hits, ", ")+"): engine code must stay profile/recipe-agnostic")
		}
		return nil
	})
	if err != nil {
		errs = append(errs, "walk plan/: "+err.Error())
	}
	return errs
}

// TestStructuralInvariantsZeroExceptions enforces zero structural exceptions across
// producer purity, direct disk tool avoidance, and recipe/model-agnostic plan code.
func TestStructuralInvariantsZeroExceptions(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("NonPureInProcessProducers", func(t *testing.T) {
		for _, msg := range checkNonPureInProcessProducers(producer.Default()) {
			t.Error(msg)
		}
	})
	t.Run("ProducersDirectDiskTools", func(t *testing.T) {
		for _, msg := range checkProducersDirectDiskTools(root) {
			t.Error(msg)
		}
	})
	t.Run("NoHardcodedRecipeDispatchInPlan", func(t *testing.T) {
		for _, msg := range checkHardcodedPlanLiterals(root) {
			t.Error(msg)
		}
	})
}

// TestArchitectureNegativeControls proves every structural invariant genuinely FAILS
// when violated — including inside producers/runtime/ and nested directories named
// build/ or store/.
func TestArchitectureNegativeControls(t *testing.T) {
	write := func(t *testing.T, root, rel, src string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("ForbiddenImportInsideProducersRuntime", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "producers/runtime/evil/evil.go",
			"package evil\nimport _ \"github.com/lythka/hao/plan/assemble\"\n")
		_, rtChecked, errs := checkLayerMatrix(tmp)
		if rtChecked != 1 {
			t.Fatalf("expected producers/runtime file to be checked, got runtimeChecked=%d", rtChecked)
		}
		if len(errs) == 0 {
			t.Fatal("negative control FAILED: forbidden import inside producers/runtime was not caught")
		}
	})

	t.Run("CrossFamilyImportInsideProducersRuntime", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "producers/runtime/evil/evil.go",
			"package evil\nimport _ \"github.com/lythka/hao/producers/kernel\"\n")
		_, _, errs := checkLayerMatrix(tmp)
		if len(errs) == 0 {
			t.Fatal("negative control FAILED: cross-family import inside producers/runtime was not caught")
		}
	})

	t.Run("ForbiddenImportInsideNestedBuildOrStoreDir", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "plan/build/evil.go",
			"package build\nimport _ \"github.com/lythka/hao/producers/kernel\"\n")
		write(t, tmp, "core/store/evil.go",
			"package store\nimport _ \"github.com/lythka/hao/disk/vol\"\n")
		_, _, errs := checkLayerMatrix(tmp)
		if len(errs) < 2 {
			t.Fatalf("negative control FAILED: expected 2 errors in nested build/store dirs, got %v", errs)
		}
	})

	t.Run("RegistryDispatchInsideProducersRuntime", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "producers/runtime/evil/evil.go",
			"package evil\nimport \"github.com/lythka/hao/core/producer\"\nfunc f() { _ = producer.Default() }\n")
		if errs := checkNoProducerRegistryDispatch(tmp); len(errs) == 0 {
			t.Fatal("negative control FAILED: producer.Default() inside producers/runtime was not caught")
		}
	})

	t.Run("DirectDiskToolInsideProducersRuntime", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "producers/runtime/evil/evil.go",
			"package evil\nvar tool = \"hdiutil\"\n")
		if errs := checkProducersDirectDiskTools(tmp); len(errs) == 0 {
			t.Fatal("negative control FAILED: direct hdiutil inside producers/runtime was not caught")
		}
	})

	t.Run("HardcodedRecipeInPlan", func(t *testing.T) {
		tmp := t.TempDir()
		write(t, tmp, "plan/evil/evil.go",
			"package evil\nvar m = \"MacBookPro9,2\"\n")
		if errs := checkHardcodedPlanLiterals(tmp); len(errs) == 0 {
			t.Fatal("negative control FAILED: hardcoded model literal in plan/ was not caught")
		}
	})

	t.Run("NonPureInProcessProducer", func(t *testing.T) {
		reg := producer.NewRegistry()
		reg.MustRegister(producer.NewFunc(producer.Spec{Name: "test.impure", Pure: false}, nil))
		if errs := checkNonPureInProcessProducers(reg); len(errs) == 0 {
			t.Fatal("negative control FAILED: non-pure in-process producer was not caught")
		}
	})
}

// TestLOCAccountingIncludesProducersRuntime verifies ci/loc.py produces valid,
// reproducible totals and includes producers/runtime in production and test counts.
func TestLOCAccountingIncludesProducersRuntime(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3.14", "-I", filepath.Join(root, "ci", "loc.py"), "--repo", root, "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ci/loc.py --json failed: %v\n%s", err, out)
	}
	var report struct {
		Categories map[string]struct {
			Files int `json:"files"`
			Lines int `json:"lines"`
		} `json:"categories"`
		ProducersRuntime struct {
			ProdFiles int `json:"prod_files"`
			ProdLines int `json:"prod_lines"`
			TestFiles int `json:"test_files"`
			TestLines int `json:"test_lines"`
		} `json:"producers_runtime"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("parse ci/loc.py json: %v\n%s", err, out)
	}
	if report.ProducersRuntime.ProdFiles == 0 || report.ProducersRuntime.ProdLines < 1000 {
		t.Fatalf("ci/loc.py omitted producers/runtime prod files: %+v", report.ProducersRuntime)
	}
	if report.ProducersRuntime.TestFiles == 0 || report.ProducersRuntime.TestLines < 500 {
		t.Fatalf("ci/loc.py omitted producers/runtime test files: %+v", report.ProducersRuntime)
	}
	if report.Categories["go_prod"].Lines <= report.ProducersRuntime.ProdLines {
		t.Fatalf("go_prod total (%d) must include producers/runtime (%d)", report.Categories["go_prod"].Lines, report.ProducersRuntime.ProdLines)
	}
}

func TestScreenChangesInvalidateZeroProducerStamps(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-f", "{{.ImportPath}}\t{{join .Deps \" \"}}", "./producers/...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("go list ./producers/... failed: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("go list ./producers/... failed: %v", err)
	}
	forbidden := []string{
		"github.com/lythka/hao/screens",
		"github.com/lythka/hao/cmd",
		"github.com/lythka/hao/plan",
		"github.com/lythka/hao/disk",
	}
	checked := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		checked++
		pkg, deps, _ := strings.Cut(line, "\t")
		for _, dep := range strings.Fields(deps) {
			for _, bad := range forbidden {
				if dep == bad || strings.HasPrefix(dep, bad+"/") {
					t.Errorf("producer %s transitively depends on %s (would invalidate producer stamps on %s edits)", pkg, dep, bad)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one discovered producer package")
	}
}

// A parallel planner or dead producer can pass its own tests without building a single image.
// Require command or helper reachability for every plan, disk, and producer package with zero exceptions.
func TestBuildPackagesReachableFromCommands(t *testing.T) {
	list := func(args ...string) []string {
		t.Helper()
		cmd := exec.Command("go", append([]string{"list"}, args...)...)
		cmd.Dir = ".."
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("go list %v: %v\n%s", args, err, ee.Stderr)
			}
			t.Fatalf("go list %v: %v", args, err)
		}
		return strings.Fields(string(out))
	}
	reachable := map[string]bool{}
	for _, pkg := range list("-deps", "./cmd/...", "./producers/helpers/...") {
		reachable[pkg] = true
	}
	for _, pkg := range list("-f", "{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}", "./plan/...", "./disk/...", "./producers/...") {
		if reachable[pkg] {
			continue
		}
		name := strings.TrimPrefix(pkg, repoModulePrefix+"/")
		t.Errorf("%s has no command or helper caller. Put test helpers in _test.go or use the production path", name)
	}
}

// TestRetiredLegacyArtifactsAbsent prevents reintroduction of deleted legacy
// metadata files once their production callers have migrated (Step 6).
func TestRetiredLegacyArtifactsAbsent(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"release/order.txt",
		"release/sets",
		"release/assemblies",
		"cryptex/seal/cachefix/data/prespecialization-26B131.json",
		"patches/system/hao-runtime-fold.patch.json",
		"patches/cryptex/golden-gate-shared-cache.patch.json",
		"patches/cryptex/golden-gate-shared-cache-catalog.patch.json",
	} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("retired legacy artifact %s must not exist (ordering/selection lives in patches/*/*.patch.json and release/profiles/)", rel)
		}
	}
}
