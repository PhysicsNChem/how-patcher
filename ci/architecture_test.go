package ci_test

import (
	"encoding/json"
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

// TestAllGoFilesClassifiedAndRespectLayerMatrix checks EVERY .go file in the
// repository — including *_test.go and build-tagged / platform-specific files —
// against the layer import matrix and rejects any unclassified package.
func TestAllGoFilesClassifiedAndRespectLayerMatrix(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0

	skipDirs := map[string]bool{
		".git":     true,
		".gocache": true,
		"store":    true,
		"build":    true,
		"testdata": true,
		"runtime":  true,
	}

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		layer, sub, ok := classifyRelPath(relSlash)
		if !ok {
			t.Errorf("unclassified Go file %s: every Go package must belong to core, disk, producers, plan, screens, cmd, internal/{register,genstamp}, or ci", relSlash)
			return nil
		}
		checked++

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", relSlash, err)
			return nil
		}
		for _, impSpec := range file.Imports {
			imp := strings.Trim(impSpec.Path.Value, `"`)
			if imp == "C" {
				continue
			}

			// internal/register may ONLY be imported by cmd/ and ci/.
			if imp == repoModulePrefix+"/internal/register" && layer != "cmd" && layer != "ci" {
				t.Errorf("%s: forbidden import of %s (only cmd/ and ci/ may wire producers)", relSlash, imp)
				continue
			}

			switch layer {
			case "core":
				if !isStdlibImport(imp) && !strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" {
					t.Errorf("%s (core): forbidden import %q (core must depend only on core + Go stdlib)", relSlash, imp)
				}
			case "disk":
				if isRepoImport(imp) &&
					!strings.HasPrefix(imp, repoModulePrefix+"/disk/") && imp != repoModulePrefix+"/disk" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" {
					t.Errorf("%s (disk): forbidden repo import %q (disk may import only disk + core)", relSlash, imp)
				}
			case "producers":
				if isRepoImport(imp) {
					if strings.HasPrefix(imp, repoModulePrefix+"/core/") || imp == repoModulePrefix+"/core" {
						continue
					}
					const pfx = repoModulePrefix + "/producers/"
					if !strings.HasPrefix(imp, pfx) {
						t.Errorf("%s (producers): forbidden repo import %q (producers may import only core + same producer family)", relSlash, imp)
						continue
					}
					srcFamily := strings.SplitN(sub, "/", 2)[0]
					dstRel := strings.TrimPrefix(imp, pfx)
					dstFamily := strings.SplitN(dstRel, "/", 2)[0]
					if dstFamily != srcFamily && dstRel != "edit/codesig" {
						t.Errorf("%s (producers): forbidden cross-family producer import %s -> %s", relSlash, srcFamily, dstRel)
					}
				}
			case "plan":
				if isRepoImport(imp) &&
					!strings.HasPrefix(imp, repoModulePrefix+"/plan/") && imp != repoModulePrefix+"/plan" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/core/") && imp != repoModulePrefix+"/core" &&
					!strings.HasPrefix(imp, repoModulePrefix+"/disk/") && imp != repoModulePrefix+"/disk" {
					t.Errorf("%s (plan): forbidden repo import %q (plan may import only plan + core + disk)", relSlash, imp)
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
					t.Errorf("%s (screens): forbidden repo import %q (screens may import only screens, core, and narrow plan API: plan/jobs, plan/sys, plan/trust)", relSlash, imp)
				}
			case "cmd":
				if strings.HasPrefix(imp, repoModulePrefix+"/producers/") {
					t.Errorf("%s (cmd): forbidden direct producer import %q (cmd is wiring only; use internal/register)", relSlash, imp)
				}
			case "internal/genstamp":
				if !isStdlibImport(imp) {
					t.Errorf("%s (internal/genstamp): forbidden non-stdlib import %q", relSlash, imp)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if checked < 100 {
		t.Fatalf("expected to classify and check >100 Go files, only saw %d", checked)
	}
}

// TestNoProducerRegistryDispatch enforces that NO producer package calls
// producer.Default() to dispatch another producer through the global registry.
// Plan exclusively owns composition and producer dependencies.
func TestNoProducerRegistryDispatch(t *testing.T) {
	producersRoot := filepath.Join("..", "producers")
	fset := token.NewFileSet()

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
				t.Errorf("producers/%s:%d: forbidden producer.Default() call inside producer package (plan owns composition)", filepath.ToSlash(rel), pos.Line)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk producers/: %v", err)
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

// TestTransitionalExceptionLedger explicitly tracks every remaining transitional
// exception from Steps 1–5. It FAILS if:
//   - ANY new exception is introduced (prohibits growth), OR
//   - ANY listed exception has already been fixed (prohibits stale entries so
//     the ledger shrinks monotonically to zero as Steps 6–8 land).
func TestTransitionalExceptionLedger(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	// (A) Legacy non-pure in-process producers (must shrink to 0; every NEW
	// in-process producer MUST set Spec.Pure = true!).
	t.Run("NonPureInProcessProducers", func(t *testing.T) {
		allowedLegacyNonPure := map[string]bool{}
		seen := map[string]bool{}
		for _, sp := range producer.Default().All() {
			if sp.Kind == producer.KindHelper || sp.Pure {
				continue
			}
			seen[sp.Name] = true
			if !allowedLegacyNonPure[sp.Name] {
				t.Errorf("NEW non-pure producer %q registered! All new in-process producers must be Pure: true (read-only Views + StageDir + Delta)", sp.Name)
			}
		}
		for name := range allowedLegacyNonPure {
			if !seen[name] {
				t.Errorf("stale transitional exception %q in allowedLegacyNonPure: remove it from the ledger!", name)
			}
		}
	})

	// (B) Producers must NEVER invoke hdiutil/diskutil directly: disk exclusively
	// owns mounting, raw image creation, ownership, and APFS sealing.
	t.Run("ProducersDirectDiskTools", func(t *testing.T) {
		allowedDiskToolFiles := map[string]bool{}
		seen := map[string]bool{}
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
				rel = filepath.ToSlash(rel)
				seen[rel] = true
				if !allowedDiskToolFiles[rel] {
					t.Errorf("NEW producer file %s invokes hdiutil/diskutil directly (disk exclusively owns mounting/mutation)", rel)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for rel := range allowedDiskToolFiles {
			if !seen[rel] {
				t.Errorf("stale transitional exception %s in allowedDiskToolFiles: remove it from the ledger!", rel)
			}
		}
	})

	// (C) Hardcoded recipe/model/build string literals are forbidden across all of plan/.
	t.Run("LegacyHardcodedRecipeDispatchInPlan", func(t *testing.T) {
		allowedLegacyPlanFiles := map[string]bool{}
		forbiddenTokens := []string{
			"MacBookPro9,2",
			"26B131",
			"darwin27-kernel",
			"hao-opencore",
			"gen-icons",
			"gen-seeds",
			"gen-shaders",
			"golden-gate-userspace",
		}
		seen := map[string]bool{}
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
				for _, tok := range forbiddenTokens {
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
				rel = filepath.ToSlash(rel)
				seen[rel] = true
				if !allowedLegacyPlanFiles[rel] {
					t.Errorf("NEW hardcoded recipe/model/build literal in %s (%v): engine code must stay profile/recipe-agnostic", rel, hits)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for rel := range allowedLegacyPlanFiles {
			if !seen[rel] {
				t.Errorf("stale transitional exception %s in allowedLegacyPlanFiles: remove it from the ledger!", rel)
			}
		}
	})
}

func TestScreenChangesInvalidateZeroProducerStamps(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-f", "{{.ImportPath}}\t{{join .Deps \" \"}}", "./producers/...")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list ./producers/... failed: %v\n%s", err, out)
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

// A parallel planner can pass all its own tests without building a single image.
// Require command reachability for new plan and disk packages on the CI host.
func TestBuildPackagesReachableFromCommands(t *testing.T) {
	list := func(args ...string) []string {
		t.Helper()
		cmd := exec.Command("go", append([]string{"list"}, args...)...)
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list %v: %v\n%s", args, err, out)
		}
		return strings.Fields(string(out))
	}
	reachable := map[string]bool{}
	for _, pkg := range list("-deps", "./cmd/...") {
		reachable[pkg] = true
	}
	exceptions := map[string]bool{}
	for _, pkg := range list("-f", "{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}", "./plan/...", "./disk/...") {
		if reachable[pkg] {
			continue
		}
		name := strings.TrimPrefix(pkg, repoModulePrefix+"/")
		if !exceptions[name] {
			t.Errorf("%s has no command caller. Put test helpers in _test.go or use the production path", name)
		}
		delete(exceptions, name)
	}
	for name := range exceptions {
		t.Errorf("remove stale reachability exception for %s", name)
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
