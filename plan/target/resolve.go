package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/plan/detect"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/plan/recipe"
)

const (
	blankProfile   = "blank"
	genericProfile = "generic"
	genericLine    = "This generic image is for virtual machines and non-Apple PCs, not for Mac hardware."
	genericNote    = "The generic image is an unsupported baseline for testing: it runs with software graphics on hardware hao does not know, and nothing about it is proven."
	genericFor     = "virtual machines and non-Apple PCs"
)

// Resolved holds the resolved Mac profile, assembly metadata, proof-gate verdict, and recipe plan.
type Resolved struct {
	Profile        *detect.Profile
	ImageProfile   string
	AssemblyPath   string
	AssemblyName   string
	AssemblyDoc    *pyjson.Object
	TargetFile     string
	SetFile        string
	GoldenBuild    string
	DonorBuild     string
	PatchSet       string
	TargetName     string
	SizeBytes      int64
	CacheRebuild   bool
	PacksOrder     []string
	RecipesByPack  map[string][]string
	PlanSteps      []recipe.Step
	Unproven       []string
	IsGeneric      bool
	GenericStandIn bool
}

// ResolveOptions configures Resolve.
type ResolveOptions struct {
	Top      string
	Assembly string
	Profile  string
	Model    string
	Unproven bool
	Command  string // "install", "build-image", "build-disk"
}

// Resolve resolves the target Mac profile, enforces the proof gate (exit 5), loads the assembly,
// and computes the recipe plan grouped by pack (matching tools/hao/release/build/builder.py resolve()).
func Resolve(ctx context.Context, host engine.Host, o ResolveOptions) (*Resolved, error) {
	if o.Command == "" {
		o.Command = "install"
	}
	dt, err := detect.Open(o.Top)
	if err != nil {
		return nil, err
	}
	rt, err := recipe.Open(o.Top)
	if err != nil {
		return nil, err
	}

	// 1. Determine image profile name (if --profile NAME names release/profiles/NAME.json).
	var imageName string
	var profile *detect.Profile
	if o.Profile != "" && !strings.HasSuffix(o.Profile, ".json") && !strings.ContainsRune(o.Profile, filepath.Separator) && !isRegularFile(o.Profile) {
		pPath := filepath.Join(o.Top, "release", "profiles", o.Profile+".json")
		if !isRegularFile(pPath) {
			return nil, stopErr(ExitFailed, "no image profile "+o.Profile,
				"--profile takes an image profile by name or a profile file from hao detect",
				"nothing was downloaded or written")
		}
		imageName = o.Profile
	}

	// 2. Reject blank on gated commands (install / build-disk).
	gated := o.Command == "install" || o.Command == "build-disk" || o.Command == "create-installer"
	if imageName == blankProfile && gated {
		return nil, stopErr(ExitRefused, "the blank image has no platform: it does not start a Mac or PC by itself",
			"blank is the OS layer every image shares; a Mac needs its OpenCore and drivers composed onto it",
			"nothing was downloaded or written",
			"name your Mac instead: --model MODEL, or --profile FILE from `hao detect` on it")
	}

	// 3. Build or read the Mac profile.
	switch {
	case imageName != "":
		imgDoc, err := readObj(filepath.Join(o.Top, "release", "profiles", imageName+".json"))
		if err != nil {
			return nil, stopErr(ExitFailed, "image profile "+imageName+" could not be read", err.Error(), "nothing was written")
		}
		targetName := imgDoc.Str("target")
		targetDoc := readObjQuiet(filepath.Join(o.Top, "release", "targets", targetName+".json"))
		model := ""
		if targetDoc != nil {
			model = targetDoc.Str("model")
		}
		if o.Model != "" {
			model = o.Model
		}
		if model != "" {
			if profile, err = dt.ForModel(model); err != nil {
				return nil, err
			}
		}
		if profile == nil {
			profile = detect.Named(model)
		}
		profile.Target = targetName
		if isGenericTargetFile(o.Top, targetName) {
			packs, perr := rt.DetectPacks(filepath.Join(o.Top, "release", "targets", targetName+".json"))
			if perr != nil {
				return nil, perr
			}
			profile.Packs = packs
		}
	case o.Profile != "":
		profile, err = readProfileFile(o.Profile)
		if err != nil {
			return nil, stopErr(ExitFailed, "profile file could not be read", err.Error(), "nothing was written")
		}
		if profile.Target == "" {
			profile.Target = reviewedTargetForModel(o.Top, profile.Model)
		}
	case o.Model != "":
		profile, err = dt.ForModel(o.Model)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			profile = detect.Named(o.Model)
		}
	default:
		// Live machine (this Mac)
		facts, err := detect.Read(ctx, host)
		if err != nil {
			return nil, err
		}
		profile, err = dt.Profile(facts)
		if err != nil {
			return nil, err
		}
		profile.Target = reviewedTargetForModel(o.Top, profile.Model)
		// If --assembly names a composed target (target_file), check this Mac against it via composition.
		if asmPath := locateAssemblyPath(o.Top, o.Assembly); asmPath != "" {
			if doc := readObjQuiet(asmPath); doc != nil && doc.Str("target_file") != "" {
				profile.Target = ""
			}
		}
	}

	// 4. Compose target when profile has no reviewed target (e.g. another Intel Mac or composed stick).
	asmNameOrPath := o.Assembly
	if profile.Target == "" && imageName == "" {
		readP := profile
		if profile.From == "model" {
			readP = nil
		}
		comp, err := dt.Compose(readP, profile.Model, true)
		if err != nil {
			return nil, stopErr(ExitRefused, err.Error(), "", "nothing was written")
		}
		fitted, err := dt.Fit(comp)
		if err != nil {
			return nil, stopErr(ExitRefused, err.Error(), "", "nothing was written")
		}
		switch fitted.Support {
		case detect.Unsupported:
			return nil, stopErr(ExitRefused, fmt.Sprintf("%s is not supported (%s)", profile.Model, strings.Join(fitted.Lacking, ", ")),
				"its processor lacks instruction sets the hao runtime requires", "nothing was written")
		case detect.Generic:
			// Only allowed if assembly is generic (or --profile generic)
			if asmNameOrPath == "" {
				return nil, stopErr(ExitRefused, fmt.Sprintf("hao has no model data for %s", profile.Model),
					"use --profile generic for virtual machines and non-Apple PCs", "nothing was written")
			}
			// Check if the given assembly is generic; if so, match generic target.
			if ap := locateAssemblyPath(o.Top, asmNameOrPath); ap != "" {
				if ad := readObjQuiet(ap); ad != nil && isGenericTargetFile(o.Top, ad.Str("target")) {
					profile.Target = ad.Str("target")
				}
			}
			if profile.Target == "" {
				return nil, stopErr(ExitRefused, fmt.Sprintf("hao has no model data for %s", profile.Model),
					"this installer was not made for this machine", "nothing was written")
			}
		default:
			profile.Target = fitted.Name
			profile.Packs = slices.Clone(fitted.Packs)
			profile.ProvenModel = false
			if profile.Proven == nil {
				profile.Proven = map[string]bool{}
			}
			for _, pk := range profile.Packs {
				profile.Proven[pk] = isPackProven(rt, pk, profile.Model)
			}
		}
	}

	// 5. Proof gate (exit 5).
	isGen := slices.Contains(profile.Packs, genericProfile) || profile.Target == genericProfile || imageName == genericProfile
	genStandIn := profile.From == "model" && isGenericTargetFile(o.Top, profile.Target)
	reasons := unprovenReasons(o.Top, profile, isGen, genStandIn)
	if gated {
		if imageName != "" && isGenericTargetFile(o.Top, profile.Target) {
			if (strings.HasPrefix(profile.Firmware, "Apple") || o.Model != "") && !o.Unproven {
				return nil, stopErr(ExitRefused, "the generic image is for virtual machines and non-Apple PCs, not a Mac",
					genericLine, "nothing was downloaded or written",
					"choose your Mac model instead", "or add --unproven to make it anyway")
			}
			who := profile.Model
			if genStandIn || who == "" {
				who = genericFor
			}
			reasons = append([]string{fmt.Sprintf("the generic image (software graphics) for %s, not a proven Mac", who)}, reasons...)
		} else if len(reasons) > 0 && !o.Unproven {
			if isGen {
				return nil, stopErr(ExitRefused, "the generic image needs --unproven",
					genericNote, "nothing was downloaded or written",
					"to install it for testing, run the same command with --unproven")
			}
			return nil, stopErr(ExitRefused, fmt.Sprintf("%s is not a Mac hao has proven", profile.Model),
				strings.Join(reasons, "; "), "nothing was downloaded or written",
				"use a proven Mac (hao detect shows what it finds)",
				"or, to try it anyway, run the same command with --unproven")
		}
	}

	// 6. Load assembly JSON and verify target compatibility.
	asmPath, asmDoc, err := loadAssembly(o.Top, asmNameOrPath, profile, imageName)
	if err != nil {
		return nil, err
	}
	targetName := asmDoc.Str("target")
	if profile.Target != "" && targetName != "" && targetName != profile.Target {
		// Allow generic assembly on live Mac only when --unproven was given, or match exact target.
		if !(isGenericTargetFile(o.Top, targetName) && o.Unproven) {
			return nil, stopErr(ExitRefused,
				fmt.Sprintf("assembly %s is for target %s, this Mac is %s", strings.TrimSuffix(filepath.Base(asmPath), ".json"), targetName, profile.Target),
				"the installer was built for a different Mac target", "nothing was written")
		}
	}
	if imageName != "" && asmDoc.Str("patch_set") != "" && asmDoc.Str("patch_set") != imageName && !strings.HasSuffix(asmDoc.Str("patch_set"), ".json") {
		return nil, stopErr(ExitRefused,
			fmt.Sprintf("assembly %s uses set %s, not image profile %s", strings.TrimSuffix(filepath.Base(asmPath), ".json"), asmDoc.Str("patch_set"), imageName),
			"", "nothing was written")
	}

	targetFile := filepath.Join(o.Top, "release", "targets", targetName+".json")
	if tf := asmDoc.Str("target_file"); tf != "" {
		targetFile = filepath.Clean(filepath.Join(filepath.Dir(asmPath), tf))
	}
	patchSet := asmDoc.Str("patch_set")
	setFile := rt.SetPath(patchSet)
	if strings.HasSuffix(patchSet, ".json") && !filepath.IsAbs(patchSet) {
		cand := filepath.Clean(filepath.Join(filepath.Dir(asmPath), patchSet))
		if isRegularFile(cand) {
			setFile = cand
		}
	}

	goldenBuild := asmDoc.Str("golden_build")
	donorBuild := asmDoc.Str("donor_build")
	sizeBytes := objInt64(asmDoc, "size_bytes")

	// 7. Compute recipe plan and group by pack.
	plan, err := rt.Plan(ctx, setFile, targetFile, goldenBuild+"/"+donorBuild, recipe.PlanOptions{Packs: profile.Packs})
	if err != nil {
		return nil, stopErr(ExitFailed, "recipes could not be planned", err.Error(), "nothing was written")
	}
	packs, err := rt.Packs()
	if err != nil {
		return nil, err
	}
	owner := map[string]string{}
	for _, pk := range packs {
		for _, r := range pk.Recipes {
			owner[r] = pk.Name
		}
	}
	groups := map[string][]string{}
	order := append([]string{}, profile.Packs...)
	for _, pk := range order {
		groups[pk] = []string{}
	}
	for _, st := range plan.Steps {
		pk := owner[st.Name]
		if pk == "" {
			pk = "(no pack)"
		}
		if _, ok := groups[pk]; !ok {
			order = append(order, pk)
		}
		groups[pk] = append(groups[pk], st.Name)
	}

	return &Resolved{
		Profile:        profile,
		ImageProfile:   imageName,
		AssemblyPath:   asmPath,
		AssemblyName:   strings.TrimSuffix(filepath.Base(asmPath), ".json"),
		AssemblyDoc:    asmDoc,
		TargetFile:     targetFile,
		SetFile:        setFile,
		GoldenBuild:    goldenBuild,
		DonorBuild:     donorBuild,
		PatchSet:       patchSet,
		TargetName:     targetName,
		SizeBytes:      sizeBytes,
		CacheRebuild:   asmDoc.Str("cache_rebuild_hook") != "",
		PacksOrder:     order,
		RecipesByPack:  groups,
		PlanSteps:      plan.Steps,
		Unproven:       reasons,
		IsGeneric:      isGen,
		GenericStandIn: genStandIn,
	}, nil
}

// BuildInstallRecord builds schema-1 install-record.json matching tools/hao/release/build/builder.py install_record().
func BuildInstallRecord(top, stickDir, kitDir, disk string, res *Resolved, now time.Time) *pyjson.Object {
	if now.IsZero() {
		now = time.Now()
	}
	relName, patcher, runtimeRev, relRecipes := releaseInfo(top, stickDir, res.ImageProfile)
	recipesObj := pyjson.New()
	byPack := pyjson.New()
	for _, pk := range res.PacksOrder {
		names := res.RecipesByPack[pk]
		arr := make([]any, len(names))
		for i, n := range names {
			arr[i] = n
			if d, ok := relRecipes[n]; ok && d != "" {
				recipesObj.Set(n, d)
			} else {
				recipesObj.Set(n, nil)
			}
		}
		byPack.Set(pk, arr)
	}
	var kitObj any
	if kitDir != "" {
		if sum, err := fileSHA256(filepath.Join(kitDir, "kit.json")); err == nil {
			kitObj = pyjson.New().Set("kit_json_sha256", sum)
		}
	}
	cmd := "build-disk"
	if kitDir != "" {
		cmd = "install"
	}
	var diskVal any
	if disk != "" {
		diskVal = engine.Normalize(disk)
	}
	rec := pyjson.New().
		Set("schema", 1).
		Set("date", now.Format(time.RFC3339)).
		Set("release", strOrNil(relName)).
		Set("hao_patcher", strOrNil(patcher)).
		Set("hao_runtime", strOrNil(runtimeRev)).
		Set("assembly", res.AssemblyName).
		Set("patch_set", strOrNil(res.PatchSet)).
		Set("golden_build", strOrNil(res.GoldenBuild)).
		Set("donor_build", strOrNil(res.DonorBuild)).
		Set("model", strOrNil(res.Profile.Model)).
		Set("board_id", strOrNil(res.Profile.Board)).
		Set("packs", strList(res.Profile.Packs)).
		Set("recipes", recipesObj).
		Set("recipes_by_pack", byPack).
		Set("kit", kitObj).
		Set("disk", diskVal).
		Set("command", cmd).
		Set("manifests", "private/var/db/hao/manifests").
		Set("unproven", strList(res.Unproven))
	return rec
}

// BuildFinishManifest creates the schema-1 FinishManifest for RES and RECORD, incorporating build.json's "finish" when present.
func BuildFinishManifest(top string, res *Resolved, record *pyjson.Object, buildFinish []byte) (*assemble.FinishManifest, error) {
	var sys *assemble.FinishSystem
	if len(buildFinish) > 0 {
		var err error
		if sys, err = assemble.SystemOf(buildFinish); err != nil {
			return nil, err
		}
	}
	firmware := isGenericTargetFile(top, res.Profile.Target) || isGenericTargetFile(top, res.TargetName)
	startup := "opencore"
	model := res.Profile.Model
	if firmware {
		startup = "firmware"
		model = ""
	}
	return &assemble.FinishManifest{
		Model:         model,
		Target:        res.Profile.Target,
		Startup:       startup,
		Bootstrap:     "System/Library/CoreServices/boot.efi",
		Fallback:      "EFI/BOOT/BOOTX64.EFI",
		InstallRecord: record,
		Restart:       true,
		System:        sys,
	}, nil
}

// EncodeFinish serializes M to FINISH.json bytes and validates it through assemble.ParseFinish.
func EncodeFinish(m *assemble.FinishManifest) ([]byte, error) {
	o := pyjson.New().
		Set("schema", 1).
		Set("kind", "hao-finish").
		Set("model", strOrNil(m.Model)).
		Set("target", strOrNil(m.Target)).
		Set("startup", m.Startup).
		Set("bootstrap", m.Bootstrap).
		Set("fallback", m.Fallback).
		Set("install_record", m.InstallRecord).
		Set("restart", m.Restart)
	if m.System != nil {
		links := make([]any, len(m.System.Firmlinks))
		for i, pair := range m.System.Firmlinks {
			links[i] = []any{pair[0], pair[1]}
		}
		o.Set("system", pyjson.New().
			Set("volume", m.System.Volume).
			Set("firmlinks", links).
			Set("snapshot", m.System.Snapshot))
	}
	raw := append(pyjson.Dumps(o, 1, true), '\n')
	if _, err := assemble.ParseFinish(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// ReadBuildFinish extracts the "finish" object from LOCAL/work/build.json, or nil if absent.
func ReadBuildFinish(buildJSONPath string) []byte {
	b, err := os.ReadFile(buildJSONPath)
	if err != nil {
		return nil
	}
	v, err := pyjson.Decode(b)
	o, _ := v.(*pyjson.Object)
	if err != nil || o == nil || o.Obj("finish") == nil {
		return nil
	}
	return pyjson.Dumps(o.Obj("finish"), -1, false)
}

func unprovenReasons(top string, p *detect.Profile, isGen, standIn bool) []string {
	var out []string
	if isGen {
		out = append(out, "the generic image is an unsupported testing baseline")
		if strings.HasPrefix(p.Firmware, "Apple") {
			out = append(out, "this is a Mac (Apple firmware): the generic image is for virtual machines and non-Apple PCs")
		}
	}
	for _, u := range p.Unknown {
		if u.Role == "gpu" {
			suffix := ""
			if u.Name != "" {
				suffix = " (" + u.Name + ")"
			}
			out = append(out, fmt.Sprintf("unknown GPU %s%s: no rule picks its packs", u.Device, suffix))
		}
	}
	if standIn {
		return out
	}
	var notProven []string
	for _, pk := range p.Packs {
		if ok, exists := p.Proven[pk]; exists && !ok {
			notProven = append(notProven, pk)
		}
	}
	if len(notProven) > 0 {
		out = append(out, fmt.Sprintf("packs not proven on %s: %s", p.Model, strings.Join(notProven, ", ")))
	} else if !p.ProvenModel {
		out = append(out, p.Model+" is not a proven model")
	}
	_ = top
	return out
}

func loadAssembly(top, name string, profile *detect.Profile, imageName string) (string, *pyjson.Object, error) {
	if name != "" {
		p := locateAssemblyPath(top, name)
		if p == "" {
			return "", nil, stopErr(ExitFailed, "no assembly "+name, "", "nothing was written")
		}
		doc, err := readObj(p)
		if err != nil {
			return "", nil, stopErr(ExitFailed, "assembly "+name+" could not be read", err.Error(), "nothing was written")
		}
		return p, doc, nil
	}
	dir := filepath.Join(top, "profiles")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", nil, stopErr(ExitFailed, "assemblies folder could not be read", err.Error(), "nothing was written")
	}
	type cand struct {
		path string
		doc  *pyjson.Object
	}
	var found []cand
	for _, e := range entries {
		stem, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		doc, derr := readObj(p)
		if derr != nil {
			continue
		}
		if runner := doc.Str("runner"); runner != "" && runner != "golden" {
			continue
		}
		if imageName != "" {
			if doc.Str("patch_set") != imageName {
				continue
			}
		} else {
			if doc.Str("target") != profile.Target || stem != doc.Str("target")+"-"+doc.Str("golden_build") {
				continue
			}
		}
		found = append(found, cand{p, doc})
	}
	if len(found) != 1 {
		return "", nil, stopErr(ExitFailed, fmt.Sprintf("expected 1 assembly for %s, found %d", profile.Model, len(found)),
			"name one with --assembly", "nothing was written")
	}
	return found[0].path, found[0].doc, nil
}

func locateAssemblyPath(top, name string) string {
	if name == "" {
		return ""
	}
	if strings.HasSuffix(name, ".json") {
		if filepath.IsAbs(name) && isRegularFile(name) {
			return name
		}
		if p := filepath.Join(top, name); isRegularFile(p) {
			return p
		}
	}
	if p := filepath.Join(top, "profiles", name+".json"); isRegularFile(p) {
		return p
	}
	if p := filepath.Join(top, "store", "profiles", name+".json"); isRegularFile(p) {
		return p
	}
	return ""
}

func reviewedTargetForModel(top, model string) string {
	if model == "" {
		return ""
	}
	dir := filepath.Join(top, "release", "targets")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".json"); ok && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		doc := readObjQuiet(filepath.Join(dir, n+".json"))
		if doc == nil {
			continue
		}
		if doc.Str("model") == model {
			if g, _ := doc.Get("generic").(bool); g {
				continue
			}
			if c, _ := doc.Get("composed").(bool); c {
				continue
			}
			return n
		}
	}
	return ""
}

func isGenericTargetFile(top, target string) bool {
	if target == "" {
		return false
	}
	doc := readObjQuiet(filepath.Join(top, "release", "targets", target+".json"))
	if doc == nil {
		return false
	}
	g, _ := doc.Get("generic").(bool)
	return g
}

func isPackProven(rt *recipe.Tree, packName, model string) bool {
	packs, err := rt.Packs()
	if err != nil {
		return false
	}
	for _, pk := range packs {
		if pk.Name == packName {
			for _, m := range pk.Def.List("proven_on") {
				if s, ok := m.(string); ok && s == model {
					return true
				}
			}
		}
	}
	return false
}

func readProfileFile(path string) (*detect.Profile, error) {
	o, err := readObj(path)
	if err != nil {
		return nil, err
	}
	p := &detect.Profile{
		Model:    o.Str("model"),
		Board:    o.Str("board_id"),
		CPU:      o.Str("cpu"),
		Machine:  o.Str("machine"),
		Firmware: o.Str("firmware_vendor"),
		Target:   o.Str("target"),
		From:     o.Str("from"),
		Proven:   map[string]bool{},
	}
	p.ProvenModel, _ = o.Get("proven_model").(bool)
	for _, x := range o.List("packs") {
		if s, ok := x.(string); ok {
			p.Packs = append(p.Packs, s)
		}
	}
	for _, x := range o.List("cpu_features") {
		if s, ok := x.(string); ok {
			p.Features = append(p.Features, s)
		}
	}
	if pr := o.Obj("proven"); pr != nil {
		for k, v := range pr.All() {
			if b, ok := v.(bool); ok {
				p.Proven[k] = b
			}
		}
	}
	for _, x := range o.List("unknown") {
		if u, ok := x.(*pyjson.Object); ok {
			p.Unknown = append(p.Unknown, detect.Unknown{Role: u.Str("role"), Device: u.Str("device"), Name: u.Str("name")})
		}
	}
	return p, nil
}

func releaseInfo(top, stickDir, imageProfile string) (rel, patcher, runtimeRev string, recipes map[string]string) {
	recipes = map[string]string{}
	var paths []string
	if stickDir != "" {
		paths = append(paths, filepath.Join(stickDir, "release.json"))
	}
	if top != "" {
		paths = append(paths, filepath.Join(top, "tools", "hao", "release.json"))
	}
	for _, p := range paths {
		doc := readObjQuiet(p)
		if doc == nil {
			continue
		}
		rel = doc.Str("version")
		if rel == "" {
			rel = doc.Str("release")
		}
		patcher = doc.Str("hao_patcher")
		runtimeRev = doc.Str("hao_runtime")
		if rObj := doc.Obj("recipes"); rObj != nil {
			for k, v := range rObj.All() {
				if s, ok := v.(string); ok {
					recipes[k] = s
				}
			}
		}
		if imageProfile != "" {
			if prof := doc.Obj("profiles"); prof != nil {
				if entry := prof.Obj(imageProfile); entry != nil {
					if rObj := entry.Obj("recipes"); rObj != nil {
						for k, v := range rObj.All() {
							if s, ok := v.(string); ok {
								recipes[k] = s
							}
						}
					}
				}
			}
		}
		return rel, patcher, runtimeRev, recipes
	}
	if stickDir != "" {
		if doc := readObjQuiet(filepath.Join(stickDir, "stick.json")); doc != nil {
			if commit := doc.Str("hao_commit"); commit != "" {
				short := commit
				if len(short) > 8 {
					short = short[:8]
				}
				return "dev " + short, commit, "", recipes
			}
		}
	}
	return "", "", "", recipes
}

func readObj(path string) (*pyjson.Object, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(b)
	if err != nil {
		return nil, err
	}
	o, ok := v.(*pyjson.Object)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return o, nil
}

func readObjQuiet(path string) *pyjson.Object {
	o, _ := readObj(path)
	return o
}

func objInt64(o *pyjson.Object, key string) int64 {
	if o == nil {
		return 0
	}
	switch v := o.Get(key).(type) {
	case json.Number:
		n, _ := strconv.ParseInt(v.String(), 10, 64)
		return n
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

func isRegularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func strOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func strList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
