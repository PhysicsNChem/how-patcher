// Package recipe turns hao's declared recipes into the files an image or a Recovery gets: it plans a set for a target
// (release/patches.py plan), finds every declared file's base and writers and refuses the chains nobody expected
// (release/ledger.py), and makes each file once into pack overlays (release/materialize.py), with its edits applied and
// signed (work/recipe/edit). The formats are the Python's: patch.json, edit specs, rows, packs, and the overlays written.
package recipe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/place"
	"github.com/lythka/hao/plan/schema3"
)

// Tree is a hao tree as the recipes see it. Its files are read once.
type Tree struct {
	Top     string // the tree: release/, packs/, release/host-tools/
	Patches string // the recipes' folder, Top/patches

	recipes map[string]*pyjson.Object
	packs   []Pack
	rows    *place.Tree
}

// Open is the tree at TOP.
func Open(top string) (*Tree, error) {
	top, err := filepath.Abs(top)
	if err != nil {
		return nil, err
	}
	return &Tree{Top: top, Patches: filepath.Join(top, "patches")}, nil
}

func (t *Tree) path(parts ...string) string {
	return filepath.Join(append([]string{t.Top}, parts...)...)
}

// rel is PATH as messages name it: from the tree's top.
func (t *Tree) rel(path string) string {
	if r, err := filepath.Rel(t.Top, path); err == nil {
		return r
	}
	return path
}

// RecipeFile resolves a recipe's declaration file: legacy patches/NAME/patch.json first,
// then categorized schema 3 patches/*/NAME.patch.json, then optional gitignored store/patches/.
func (t *Tree) RecipeFile(name string) (string, bool) {
	legacy := filepath.Join(t.Patches, name, "patch.json")
	if isFile(legacy) {
		return legacy, true
	}
	matches, _ := filepath.Glob(filepath.Join(t.Patches, "*", name+".patch.json"))
	if len(matches) > 0 {
		return matches[0], true
	}
	localRoot := t.path("store", "patches")
	for _, pat := range []string{
		filepath.Join(localRoot, "*", name+".patch.json"),
		filepath.Join(localRoot, name+".patch.json"),
	} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return m[0], true
		}
	}
	return legacy, false
}

// Recipe is patches/NAME/patch.json or categorized patches/*/NAME.patch.json.
func (t *Tree) Recipe(name string) (*pyjson.Object, error) {
	if p, ok := t.recipes[name]; ok {
		return p, nil
	}
	file, _ := t.RecipeFile(name)
	p, err := readObject(file)
	if err != nil {
		return nil, err
	}
	// Schema 3 uses stage "efi" for EFI post-stage patches; normalize to "post" for legacy stage ordering.
	if str(get(p, "stage")) == "efi" {
		p.Set("stage", "post")
	}
	if t.recipes == nil {
		t.recipes = map[string]*pyjson.Object{}
	}
	t.recipes[name] = p
	return p, nil
}

// The stages a recipe runs in.
var stages = []string{"oclp-hook", "post", "recovery"}

// Names are a set's recipes in order: the lines of a set file, or what a profile (a .json file) generates.
func (t *Tree) Names(setfile string) ([]string, error) {
	if strings.HasSuffix(setfile, ".json") {
		return t.Generate(setfile)
	}
	b, err := os.ReadFile(setfile)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// SetPath is the set NAME: its profile when there is one, else release/sets/NAME.txt. NAME may be a profile file's path.
func (t *Tree) SetPath(name string) string {
	if strings.HasSuffix(name, ".json") && strings.ContainsRune(name, filepath.Separator) && isFile(name) {
		return name
	}
	if p := t.path("release", "profiles", name+".json"); isFile(p) {
		return p
	}
	if p := t.path("store", "profiles", "sets", name+".json"); isFile(p) {
		return p
	}
	return t.path("release", "sets", name+".txt")
}

// TargetPath is the file of the target NAME.
func (t *Tree) TargetPath(name string) string { return t.path("release", "targets", name+".json") }

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// Pack is packs/NAME.json with the recipes that name it, in build order.
type Pack struct {
	Name    string
	Def     *pyjson.Object
	Recipes []string
}

// OptIn reports a pack chosen only by name, never by detection.
func (p Pack) OptIn() bool { return truthy(get(p.Def, "opt_in")) }

// Phase is the pack's "phase", which its overlay's manifest repeats.
func (p Pack) Phase() any { return get(p.Def, "phase") }

// packsDir returns patches/packs when present, falling back to packs (synthetic test fixtures).
func (t *Tree) packsDir() string {
	if p := filepath.Join(t.Patches, "packs"); isDir(p) {
		return p
	}
	return t.path("packs")
}

// Packs are the packs in the order Python reads them: by file name.
func (t *Tree) Packs() ([]Pack, error) {
	if t.packs != nil {
		return t.packs, nil
	}
	out := []Pack{}
	pdir := t.packsDir()
	names, _ := os.ReadDir(pdir)
	for _, n := range names { // sorted by file name, ".json" included
		if !strings.HasSuffix(n.Name(), ".json") {
			continue
		}
		def, err := readObject(filepath.Join(pdir, n.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, Pack{Name: strings.TrimSuffix(n.Name(), ".json"), Def: def, Recipes: strs(get(def, "recipes"))})
	}
	rank := map[string]int{}
	order, err := t.orderNames()
	if err != nil {
		return nil, err
	}
	for i, n := range order {
		rank[n] = i // a name listed twice counts at its last place, as a dict does
	}
	declared := map[string][]string{}
	seen := map[string]bool{}
	for _, name := range t.patchNames() {
		f := filepath.Join(t.Patches, name, "patch.json")
		if !isFile(f) {
			continue
		}
		p, err := t.Recipe(name)
		if err != nil {
			return nil, err
		}
		seen[name] = true
		if pk := str(get(p, "pack")); pk != "" {
			declared[pk] = append(declared[pk], name)
		}
	}
	v3Matches, _ := filepath.Glob(filepath.Join(t.Patches, "*", "*.patch.json"))
	localRoot := t.path("store", "patches")
	if isDir(localRoot) {
		if m, _ := filepath.Glob(filepath.Join(localRoot, "*", "*.patch.json")); len(m) > 0 {
			v3Matches = append(v3Matches, m...)
		}
		if m, _ := filepath.Glob(filepath.Join(localRoot, "*.patch.json")); len(m) > 0 {
			v3Matches = append(v3Matches, m...)
		}
	}
	sort.Strings(v3Matches)
	for _, f := range v3Matches {
		id := strings.TrimSuffix(filepath.Base(f), ".patch.json")
		if seen[id] {
			continue
		}
		p, err := t.Recipe(id)
		if err != nil {
			return nil, err
		}
		seen[id] = true
		if pk := str(get(p, "pack")); pk != "" {
			declared[pk] = append(declared[pk], id)
		}
	}
	for i := range out {
		names := declared[out[i].Name]
		var more []string
		for _, n := range names {
			if !slices.Contains(out[i].Recipes, n) {
				more = append(more, n)
			}
		}
		at := func(n string) int {
			if r, ok := rank[n]; ok {
				return r
			}
			return len(rank)
		}
		sort.SliceStable(more, func(a, b int) bool {
			if at(more[a]) != at(more[b]) {
				return at(more[a]) < at(more[b])
			}
			return more[a] < more[b]
		})
		if names != nil {
			out[i].Recipes = append(slices.Clone(out[i].Recipes), more...)
		}
	}
	t.packs = out
	return out, nil
}

// patchNames are the folders of the recipes' folder, by name.
func (t *Tree) patchNames() []string {
	var out []string
	names, _ := os.ReadDir(t.Patches)
	for _, n := range names {
		if isDir(filepath.Join(t.Patches, n.Name())) {
			out = append(out, n.Name())
		}
	}
	return out
}

// orderNames returns every patch once in canonical build order derived from
// patches/*/*.patch.json for group ("image" or "recovery").
func (t *Tree) orderNamesGroup(group string) ([]string, error) {
	if group == "" {
		group = "image"
	}
	if ids, err := schema3.CanonicalOrderDirs(group, t.Patches, t.path("store", "patches")); err == nil && len(ids) > 0 {
		return ids, nil
	}
	if group == "image" {
		p := t.path("release", "order.txt")
		if isFile(p) {
			return t.Names(p)
		}
	}
	return nil, nil
}

func (t *Tree) orderNames() ([]string, error) {
	return t.orderNamesGroup("image")
}

// oclpProfile is the OCLP hardware profile of TARGET (a target file): beside a composed target, else the tree's.
func (t *Tree) oclpProfile(target string) string {
	name := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target)) + ".json"
	abs, _ := filepath.Abs(target)
	folder := filepath.Dir(abs)
	composed := filepath.Join(filepath.Dir(folder), "oclp", name)
	if filepath.Base(folder) == "targets" && folder != t.path("release", "targets") && isFile(composed) {
		return composed
	}
	return t.path("release", "host-tools", "oclp-hardware", "profiles", name)
}

// oclpPatchsets are the OCLP patch sets of TARGET's hardware profile. Without them every platform pack would go undetected.
func (t *Tree) oclpPatchsets(target string) ([]string, error) {
	profile := t.oclpProfile(target)
	if !isFile(profile) {
		return nil, fmt.Errorf("target %s has no OCLP hardware profile (%s): make it with release/host-tools/oclp-hardware before building",
			filepath.Base(target), t.rel(profile))
	}
	p, err := readObject(profile)
	if err != nil {
		return nil, err
	}
	order, ok := get(p, "patchset_order").([]any)
	if !ok {
		return nil, fmt.Errorf("%s has no \"patchset_order\" list", t.rel(profile))
	}
	return strs(order), nil
}

// DetectPacks are the packs TARGET (a target file) selects, from its OCLP profile's patch sets and its board id.
func (t *Tree) DetectPacks(target string) ([]string, error) {
	tg, err := readObject(target)
	if err != nil {
		return nil, err
	}
	sets, err := t.oclpPatchsets(target)
	if err != nil {
		return nil, err
	}
	return t.SelectPacks(sets, get(tg, "board_id"))
}

// SelectPacks are the packs a Mac selects from its OCLP patch sets and board id. An opt-in pack is never selected.
func (t *Tree) SelectPacks(patchsets []string, board any) ([]string, error) {
	packs, err := t.Packs()
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, p := range packs {
		if p.OptIn() {
			continue
		}
		d := get(p.Def, "detect")
		hit := truthy(get(d, "any_intel")) || slices.ContainsFunc(strs(get(d, "oclp_patchsets")), func(s string) bool { return slices.Contains(patchsets, s) })
		if b, ok := board.(string); ok && slices.Contains(strs(get(d, "board_ids")), b) {
			hit = true
		}
		if hit {
			out = append(out, p.Name)
		}
	}
	return out, nil
}

// Generate is a profile's patch list: canonical order filtered to detected/selected packs
// and named recipes, with variants replacing their targets. Profiles with "exact": true select
// only their listed recipes; profiles with "order_group": "recovery" select recovery-stage patches.
func (t *Tree) Generate(profile string) ([]string, error) {
	prof, err := readObject(profile)
	if err != nil {
		return nil, err
	}
	variants, named := strs(get(prof, "variants")), strs(get(prof, "recipes"))
	group := str(get(prof, "order_group"))
	if group == "" {
		group = "image"
	}
	order, err := t.orderNamesGroup(group)
	if err != nil {
		return nil, err
	}
	if truthy(get(prof, "exact")) {
		var out []string
		for _, name := range order {
			if slices.Contains(named, name) {
				out = append(out, name)
			}
		}
		return out, nil
	}
	abs, _ := filepath.Abs(profile)
	target := t.targetFile(prof, filepath.Dir(abs))
	if !isFile(target) {
		return nil, fmt.Errorf("profile names unknown target %s (no %s)", pyStr(get(prof, "target")), t.rel(target))
	}
	packs, err := t.Packs()
	if err != nil {
		return nil, err
	}
	var selected []string
	if group != "recovery" {
		selected, err = t.DetectPacks(target)
		if err != nil {
			return nil, err
		}
	}
	var unknown []string
	for _, p := range strs(get(prof, "packs")) {
		selected = append(selected, p)
		if !slices.ContainsFunc(packs, func(k Pack) bool { return k.Name == p }) {
			unknown = append(unknown, p)
		}
	}
	if unknown != nil {
		return nil, fmt.Errorf("profile names unknown packs: %s", strings.Join(unknown, ", "))
	}
	var out, replaced []string
	for _, name := range order {
		p, err := t.Recipe(name)
		if err != nil {
			return nil, err
		}
		if group != "recovery" && str(get(p, "stage")) == "recovery" {
			continue
		}
		if pack, ok := get(p, "pack").(string); !(ok && slices.Contains(selected, pack)) && !slices.Contains(named, name) {
			continue
		}
		variant := get(p, "variant")
		if truthy(variant) && !slices.Contains(variants, str(variant)) {
			continue
		}
		if truthy(variant) && truthy(get(p, "replaces")) {
			replaced = append(replaced, str(get(p, "replaces")))
		}
		out = append(out, name)
	}
	return slices.DeleteFunc(out, func(n string) bool { return slices.Contains(replaced, n) }), nil
}

// targetFile is the target file of SPEC (an assembly or a profile read from BASE): its "target_file", else the tree's.
func (t *Tree) targetFile(spec *pyjson.Object, base string) string {
	if f := str(get(spec, "target_file")); f != "" {
		return filepath.Clean(filepath.Join(base, f))
	}
	return t.TargetPath(str(get(spec, "target")))
}

// targetInfo is what "requires" is checked against on a target.
type targetInfo struct {
	model    any
	cpu, gpu []string
	firmware any
}

func targetFacts(target *pyjson.Object) targetInfo {
	f := get(target, "facts")
	cpu := get(f, "cpu")
	if has(target, "oclp_hardware_profile") {
		cpu = get(get(target, "oclp_hardware_profile"), "cpu")
	}
	out := targetInfo{model: get(target, "model"), gpu: strs(get(f, "gpu")), firmware: get(f, "firmware")}
	for _, x := range append(strs(get(cpu, "flags")), strs(get(cpu, "leafs"))...) {
		out.cpu = append(out.cpu, strings.ToLower(x))
	}
	return out
}

// unmet is why REQ is not met on F with the two builds (nothing: it is). An unknown fact never meets a requirement.
func unmet(req any, f targetInfo, osBuild, donor any) ([]string, error) {
	for _, k := range []string{"os", "donor", "gpu", "firmware", "cpu"} {
		if !has(req, k) {
			return nil, fmt.Errorf("'%s'", k) // Python's KeyError
		}
	}
	any_ := func(k string) bool { return str(get(req, k)) == "any" }
	var why []string
	for _, kv := range []struct {
		key  string
		have any
	}{{"os", osBuild}, {"donor", donor}} {
		h, _ := kv.have.(string)
		if !any_(kv.key) && !(kv.have != nil && slices.Contains(strs(get(req, kv.key)), h)) {
			if h == "" {
				h = "(not given: plan OS/BUILD)"
			}
			why = append(why, fmt.Sprintf("%s %s is not one of %s", kv.key, h, strings.Join(strs(get(req, kv.key)), ", ")))
		}
	}
	if !any_("gpu") && !slices.ContainsFunc(f.gpu, func(g string) bool { return slices.Contains(strs(get(req, "gpu")), g) }) {
		have := strings.Join(slices.Sorted(slices.Values(f.gpu)), ", ")
		if have == "" {
			have = "(unknown)"
		}
		why = append(why, fmt.Sprintf("gpu %s is not one of %s", have, strings.Join(strs(get(req, "gpu")), ", ")))
	}
	if fw, _ := f.firmware.(string); !any_("firmware") && !(f.firmware != nil && slices.Contains(strs(get(req, "firmware")), fw)) {
		if fw == "" {
			fw = "(unknown)"
		}
		why = append(why, fmt.Sprintf("firmware %s is not one of %s", fw, strings.Join(strs(get(req, "firmware")), ", ")))
	}
	if !any_("cpu") && len(f.cpu) == 0 {
		why = append(why, fmt.Sprintf("cpu (unknown: the target has no OCLP cpu profile) cannot meet %s", strings.Join(strs(get(req, "cpu")), ", ")))
	}
	if !any_("cpu") && len(f.cpu) > 0 {
		for _, x := range strs(get(req, "cpu")) {
			name, absent := strings.TrimLeft(x, "!"), strings.HasPrefix(x, "!")
			if slices.Contains(f.cpu, name) == absent {
				why = append(why, fmt.Sprintf("cpu %s %s", name, map[bool]string{true: "is present", false: "is missing"}[absent]))
			}
		}
	}
	return why, nil
}

// applies is the older rule "applies": "any", or the models and builds a recipe is for.
func applies(rule, model any, build string) (bool, error) {
	if s, ok := rule.(string); ok && s == "any" {
		return true, nil
	}
	o, ok := rule.(*pyjson.Object)
	bad := !ok || o.Len() == 0
	for _, k := range o.Keys() {
		bad = bad || k != "models" && k != "builds"
	}
	if bad {
		return false, fmt.Errorf("applies must be \"any\" or an object with models and/or builds, not %s", pyRepr(rule))
	}
	okModel := !o.Has("models") || slices.ContainsFunc(list(get(o, "models")), func(m any) bool { return m == model })
	return okModel && (!o.Has("builds") || slices.Contains(strs(get(o, "builds")), build)), nil
}

// Step is one recipe of a plan.
type Step struct {
	Stage, Name string
	Inputs      []string // its input rows
}

// Skip is why an optional recipe does not run.
type Skip struct{ Group, Reason string }

// Plan is a set resolved for a target and its builds: the recipes that run, in set order.
type Plan struct {
	Steps   []Step
	Ran     map[string]string // each optional recipe that runs, with its group
	Skipped map[string]Skip   // and each that does not
	Said    []string          // what patches.py plan prints while it plans, a line each
}

// Names are the recipes that run, in order.
func (p *Plan) Names() []string {
	out := make([]string, len(p.Steps))
	for i, s := range p.Steps {
		out[i] = s.Name
	}
	return out
}

// PlanPacks are the packs of the plan's recipes, opt-in ones included, by name: the packs a build of this plan makes overlays
// for (golden-run's set_packs).
func (t *Tree) PlanPacks(p *Plan) ([]string, error) {
	var out []string
	for _, s := range p.Steps {
		r, err := t.Recipe(s.Name)
		if err != nil {
			return nil, err
		}
		if pack := str(get(r, "pack")); pack != "" && !slices.Contains(out, pack) {
			out = append(out, pack)
		}
	}
	slices.Sort(out)
	return out, nil
}

// Text is what `patches.py plan` prints: a line for each recipe with its stage, its name and its rows.
func (p *Plan) Text() string {
	var b strings.Builder
	for _, s := range p.Steps {
		b.WriteString(strings.Join(append([]string{s.Stage, s.Name}, s.Inputs...), " ") + "\n")
	}
	return b.String()
}

// Record is the plan's optional.json: which optional recipes ran or were skipped, and the groups SKIP left out.
func (p *Plan) Record(skip []string) []byte {
	ran, skipped := map[string]any{}, map[string]any{}
	for n, g := range p.Ran {
		ran[n] = g
	}
	for n, s := range p.Skipped {
		skipped[n] = map[string]any{"group": s.Group, "reason": s.Reason}
	}
	return append(pyjson.Dumps(map[string]any{"ran": ran, "skipped": skipped, "skip_optional": append([]string{}, skip...)}, 1, true), '\n')
}

// PlanOptions are what decides more than the set, the target and the builds do.
type PlanOptions struct {
	// Locks are the folders of rows, searched in order, that decide which optional recipes run: one whose row or file is
	// missing is skipped, one whose file is not its sha256 stops the plan. Nil: the rows are not looked at.
	Locks []string
	Skip  []string // optional groups to leave out
	// Packs are the selected packs: a recipe of another pack that is not opt-in is left out. Nil: no pack is looked at.
	Packs []string
	Count func(int64) // the bytes hashed while rows are checked
}

var buildID = regexp.MustCompile(`^(.*)/([^/]*)$`)

// Plan resolves the set SETFILE (a set file or a profile) for the target file TARGET and BUILD: the Tahoe donor build, or
// OS/DONOR ("26B131/25G342") so that each recipe's "requires" is checked against both. It refuses a recipe that would run
// where its requirements are not met.
func (t *Tree) Plan(ctx context.Context, setfile, target, build string, o PlanOptions) (*Plan, error) {
	p, err := t.plan(ctx, setfile, target, build, o)
	if err != nil {
		return nil, refuse("the recipes of this set cannot be used here", err)
	}
	return p, nil
}

func (t *Tree) plan(ctx context.Context, setfile, target, build string, o PlanOptions) (*Plan, error) {
	tg, err := readObject(target)
	if err != nil {
		return nil, err
	}
	if !tg.Has("model") {
		return nil, errors.New("'model'")
	}
	model := get(tg, "model")
	f := targetFacts(tg)
	var osBuild any
	if m := buildID.FindStringSubmatch(build); m != nil {
		osBuild, build = m[1], m[2]
	}
	names, err := t.Names(setfile)
	if err != nil {
		return nil, err
	}
	p := &Plan{Ran: map[string]string{}, Skipped: map[string]Skip{}}
	say := func(format string, a ...any) { p.Said = append(p.Said, fmt.Sprintf(format, a...)) }
	type opt struct{ name, group, needs string }
	var optional []opt
	for _, name := range names {
		r, err := t.Recipe(name)
		if err != nil {
			return nil, err
		}
		stage, _ := get(r, "stage").(string)
		if !slices.Contains(stages, stage) {
			return nil, fmt.Errorf("%s: stage %s is not one of %s", name, pyRepr(get(r, "stage")), strings.Join(stages, ", "))
		}
		rule := get(r, "applies")
		if r.Has("requires") {
			rule = "any"
		}
		ok, err := applies(rule, model, build)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !ok {
			say("patches: %s does not apply to %s %s; skipped", name, pyStr(model), build)
			continue
		}
		if o.Packs != nil {
			packs, err := t.Packs()
			if err != nil {
				return nil, err
			}
			// an opt-in pack's recipe runs when the set names it; detection never selects those packs
			if i := slices.IndexFunc(packs, func(k Pack) bool { return slices.Contains(k.Recipes, name) }); i >= 0 &&
				!slices.Contains(o.Packs, packs[i].Name) && !packs[i].OptIn() {
				say("patches: %s is in pack %s, not selected; skipped", name, packs[i].Name)
				continue
			}
		}
		if r.Has("requires") {
			why, err := unmet(get(r, "requires"), f, osBuild, build)
			if err != nil {
				return nil, err
			}
			if why != nil {
				return nil, fmt.Errorf("%s: requires not met on %s (%s/%s): %s", name, pyStr(model), pyStr(osBuild), build, strings.Join(why, "; "))
			}
		}
		inputs := append([]string{}, strs(get(r, "inputs"))...)
		if group := str(get(r, "optional")); group != "" {
			reason := ""
			if slices.Contains(o.Skip, group) {
				reason = fmt.Sprintf("group %s skipped (--skip-optional)", group)
			} else if o.Locks != nil {
				for _, row := range inputs {
					if reason, err = t.missingRow(ctx, row, o.Locks, o.Count); err != nil {
						return nil, err
					}
					if reason != "" {
						break
					}
				}
			}
			if reason != "" {
				p.Skipped[name] = Skip{group, reason}
				say("patches: optional %s skipped: %s", name, reason)
				continue
			}
			if i := slices.IndexFunc(optional, func(x opt) bool { return x.name == name }); i >= 0 {
				optional[i] = opt{name, group, str(get(r, "needs_any"))}
			} else {
				optional = append(optional, opt{name, group, str(get(r, "needs_any"))})
			}
		}
		p.Steps = append(p.Steps, Step{stage, name, inputs})
	}
	for _, x := range optional {
		if x.needs == "" {
			continue
		}
		provided := slices.ContainsFunc(optional, func(y opt) bool {
			_, skipped := p.Skipped[y.name]
			return y.group == x.needs && y.needs == "" && !skipped
		})
		if !provided {
			reason := fmt.Sprintf("no provider of optional group %s runs", x.needs)
			p.Skipped[x.name] = Skip{x.group, reason}
			say("patches: optional %s skipped: %s", x.name, reason)
		}
	}
	p.Steps = slices.DeleteFunc(p.Steps, func(s Step) bool { _, skipped := p.Skipped[s.Name]; return skipped })
	groups := map[string]bool{}
	for _, x := range optional {
		groups[x.group] = true
		if _, skipped := p.Skipped[x.name]; !skipped {
			p.Ran[x.name] = x.group
		}
	}
	for _, s := range p.Skipped {
		groups[s.Group] = true
	}
	for _, g := range o.Skip {
		if !groups[g] {
			say("patches: no patch of optional group %s in %s", g, filepath.Base(setfile))
		}
	}
	return p, nil
}

// lock reads the rows of a folder of rows.
func (t *Tree) lock(dir string) (map[string]place.Row, error) {
	if t.rows == nil {
		rows, err := place.NewTree(t.Top)
		if err != nil {
			return nil, err
		}
		t.rows = rows
	}
	return t.rows.Rows(dir)
}

// missingRow is why ROW cannot be used (nothing: it can): no row file in LOCKS, or its path is not there. A row whose file
// is there but is not its sha256 is an error: an optional recipe is skipped for a missing input, never for a damaged one.
func (t *Tree) missingRow(ctx context.Context, row string, locks []string, count func(int64)) (string, error) {
	if count == nil {
		count = func(int64) {}
	}
	for _, d := range locks {
		if !isFile(filepath.Join(d, row)) {
			continue
		}
		rows, err := t.lock(d)
		if err != nil {
			return "", err
		}
		r := rows[row]
		if _, err := os.Stat(r.Path); err != nil {
			return fmt.Sprintf("row %s: %s is not there", row, r.Path), nil
		}
		if r.SHA256 != "-" {
			got, err := r.Hash(ctx, r.Path, count)
			if err != nil {
				return "", err
			}
			if got != r.SHA256 {
				return "", fmt.Errorf("row %s: %s is not %s (a corrupted input stops, it is not skipped)", row, r.Path, r.SHA256)
			}
		}
		return "", nil
	}
	where := make([]string, len(locks))
	for i, d := range locks {
		where[i] = d
		if strings.HasPrefix(d, t.Top) {
			where[i] = t.rel(d)
		}
	}
	return fmt.Sprintf("no row %s in %s", row, strings.Join(where, ", ")), nil
}

// refuse is ERR as a failure a person reads; a *work.Stop and the end of the job pass as they are.
func refuse(what string, err error) error {
	var s *work.Stop
	if errors.As(err, &s) || errors.Is(err, context.Canceled) || errors.Is(err, work.ErrStopped) {
		return err
	}
	return &work.Stop{What: what, Why: err.Error(), Left: "nothing was changed", Err: err}
}

// HardwareSets reports the OCLP patch sets the target's hardware profile selects.
func (t *Tree) HardwareSets(target string) ([]string, error) { return t.oclpPatchsets(target) }
