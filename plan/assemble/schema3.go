package assemble

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/schema3"
)

// Schema3Config configures direct, overlay-free schema: 3 patch execution and 7-part delta
// verification inside the assembler.
type Schema3Config struct {
	// Plan points to a pre-resolved, digest-verified schema3-plan.json file.
	Plan string `json:"plan,omitempty"`
	// PatchesDir points to a directory of categorized patches/{system,kernel,...}/*.patch.json files
	// used to compute a plan on the fly when Plan is empty.
	PatchesDir string `json:"patches_dir,omitempty"`
	// RepoRoot resolves "file:<path>" install sources.
	RepoRoot string `json:"repo_root,omitempty"`
	// Artifacts maps input row names to staged files or directories for "artifact:<row>..." sources.
	Artifacts map[string]string `json:"artifacts,omitempty"`
	// Generated maps generator/patch IDs to output directories for "generated:<id>..." sources.
	Generated map[string]string `json:"generated,omitempty"`
	// StockDir optionally holds per-part pristine stock manifests (<part>.json) for checkpoint verification.
	StockDir string `json:"stock_dir,omitempty"`
	// Env specifies the target OS/donor/hardware axes when planning from PatchesDir.
	Env schema3.TargetEnv `json:"env,omitempty"`
	// Options controls status toggles (--experimental, --disable, release gating) when planning from PatchesDir.
	Options schema3.SelectOptions `json:"options,omitempty"`
}

func loadSchema3Plan(cfg *Schema3Config) (*schema3.PlanResult, error) {
	if cfg == nil {
		return nil, nil
	}
	if cfg.Plan != "" {
		return schema3.ReadPlanFile(cfg.Plan)
	}
	if cfg.PatchesDir != "" {
		patches, err := schema3.Discover(cfg.PatchesDir)
		if err != nil {
			return nil, err
		}
		return schema3.Plan(patches, cfg.Env, cfg.Options)
	}
	return nil, fmt.Errorf("schema3 config must name either plan or patches_dir")
}

func schema3HasDirectOps(p *schema3.Patch) bool {
	return p != nil && (len(p.Mkdir) > 0 || len(p.Install) > 0 || len(p.Edit) > 0 || len(p.Remove) > 0)
}

func schema3HasLateOps(p *schema3.Patch) bool {
	return p != nil && len(p.Late) > 0
}

func (a *assembler) schema3Patch(id string) *schema3.Patch {
	if a.schema3ByID == nil {
		return nil
	}
	return a.schema3ByID[id]
}

func (a *assembler) schema3Source() schema3.SourceResolver {
	if a.build != nil && a.build.Schema3Source != nil {
		return a.build.Schema3Source
	}
	donors := map[string]string{}
	for k, v := range a.config.Donors {
		donors[k] = v
	}
	if a.config.Hardware != nil && a.config.Hardware.Artifact != "" {
		donors["oclp"] = a.config.Hardware.Artifact
	}
	if a.config.KDK != "" {
		donors["kdk"] = a.config.KDK
	}
	ks := &schema3.KitSource{
		Donors: donors,
	}
	if a.config.Schema3 != nil {
		ks.RepoRoot = a.config.Schema3.RepoRoot
		ks.Artifacts = a.config.Schema3.Artifacts
		ks.Generated = a.config.Schema3.Generated
	}
	return ks
}

func (a *assembler) schema3Stock(part delta.Part) (*delta.StockManifest, error) {
	if a.stockManifests != nil {
		if sm, ok := a.stockManifests[part]; ok && sm != nil {
			return sm, nil
		}
	}
	if a.build != nil && a.build.StockManifests != nil {
		if sm, ok := a.build.StockManifests[part]; ok && sm != nil {
			if sm.Part != part {
				return nil, fmt.Errorf("stock baseline for %s has mismatched part %q", part, sm.Part)
			}
			a.cacheStock(part, sm)
			return sm, nil
		}
	}
	if a.config != nil && a.config.Schema3 != nil && a.config.Schema3.StockDir != "" {
		p := filepath.Join(a.config.Schema3.StockDir, string(part)+".json")
		sm, err := delta.ReadStockFile(p)
		if err != nil {
			return nil, fmt.Errorf("stock baseline for %s (%s): %w", part, p, err)
		}
		if sm.Part != part {
			return nil, fmt.Errorf("stock baseline for %s (%s) has mismatched part %q", part, p, sm.Part)
		}
		a.cacheStock(part, sm)
		return sm, nil
	}
	return nil, nil
}

func (a *assembler) cacheStock(part delta.Part, sm *delta.StockManifest) {
	if a.stockManifests == nil {
		a.stockManifests = make(map[delta.Part]*delta.StockManifest, 3)
	}
	a.stockManifests[part] = sm
}

// stockVerificationRequired reports whether stage checkpoints must enforce
// stock verification for this build (always true for schema: 3 builds or
// whenever StockManifests are supplied).
func (a *assembler) stockVerificationRequired() bool {
	if a.build != nil && len(a.build.StockManifests) > 0 {
		return true
	}
	return a.config != nil && a.config.Schema3 != nil
}

// ensureStockBaseline guarantees a trusted pre-mutation stock baseline exists
// for part before any recipe or post mutates volKey. If StockDir or StockManifests
// supply one, it is validated immediately (failing on missing/corrupt/mismatched
// manifests); otherwise the pristine mounted volume is snapshotted before edits.
func (a *assembler) ensureStockBaseline(ctx context.Context, volKey string, part delta.Part) error {
	if !a.stockVerificationRequired() {
		return nil
	}
	sm, err := a.schema3Stock(part)
	if err != nil {
		return err
	}
	if sm != nil {
		if a.deltas != nil {
			a.deltas.AttachStock(sm)
		}
		return nil
	}
	mountPath := a.mounts[volKey]
	if mountPath == "" {
		return fmt.Errorf("stock baseline for %s: required mount %q is missing", part, volKey)
	}
	osBuild := ""
	if a.schema3Plan != nil {
		osBuild = a.schema3Plan.Env.OS
	}
	sm, err = delta.SnapshotRoot(ctx, part, osBuild, mountPath, delta.DefaultIgnorePrefixes)
	if err != nil {
		return fmt.Errorf("capture pre-mutation stock baseline for %s (%s): %w", part, mountPath, err)
	}
	a.cacheStock(part, sm)
	if a.deltas != nil {
		a.deltas.AttachStock(sm)
	}
	return nil
}

// volumeKeyForPatch chooses the mounted target volume for a schema3 patch.
func volumeKeyForPatch(p *schema3.Patch) string {
	switch p.Part {
	case delta.PartEFI:
		return "esp"
	case delta.PartData:
		return "data"
	case delta.PartPreboot:
		return "preboot"
	case delta.PartRecovery:
		return "recovery"
	case delta.PartSystem, delta.PartKernel, delta.PartCryptex:
		return "system"
	}
	switch p.Stage {
	case schema3.StageEFI:
		return "esp"
	case schema3.StageRecovery:
		return "recovery"
	case schema3.StagePost:
		return "data"
	default:
		return "system"
	}
}

func partForVolumeKey(volKey string, p *schema3.Patch) delta.Part {
	if p != nil && delta.ValidPart(p.Part) {
		return p.Part
	}
	return diskimg.PartForVolumePath(volKey, "")
}

// applySchema3Patch executes a schema3 patch's Group 1 operations directly onto the mounted target
// volume (zero intermediate overlay staging trees) and records every change in a.deltas.
func (a *assembler) applySchema3Patch(ctx context.Context, _ *work.Report, p *schema3.Patch) error {
	if p == nil {
		return fmt.Errorf("schema3 patch is nil")
	}
	volKey := volumeKeyForPatch(p)
	mountPath := a.mounts[volKey]
	if mountPath == "" {
		return fmt.Errorf("schema3 patch %s: no mount point for volume %q", p.ID, volKey)
	}
	part := partForVolumeKey(volKey, p)
	stock, err := a.schema3Stock(part)
	if err != nil {
		return err
	}
	if stock != nil && a.deltas != nil {
		a.deltas.AttachStock(stock)
	}
	var dataRoot *os.Root
	if r, err := a.root(ctx, "data"); err == nil {
		dataRoot = r
	}
	opts := &schema3.ApplyOptions{
		Privileged: os.Geteuid() == 0,
		DataRoot:   dataRoot,
	}
	rep, err := schema3.ApplyToRootWithOptions(ctx, p, mountPath, a.schema3Source(), a.deltas, stock, opts)
	if err != nil {
		return err
	}
	if err := a.writeDeltas(); err != nil {
		return err
	}
	a.cmd.say(fmt.Sprintf("schema3: %s: %d installed, %d edited, %d removed, %d dirs",
		p.ID, len(rep.Installed), len(rep.Edited), len(rep.Removed), len(rep.Mkdirs)))
	return nil
}

// patchHasLateOp reports whether recipe's schema3 patch declares at least one late op of kind.
func (a *assembler) patchHasLateOp(recipe string, kind string) bool {
	p := a.schema3Patch(recipe)
	if p == nil {
		return false
	}
	for _, op := range p.Late {
		if op.Op == kind {
			return true
		}
	}
	return false
}

// isFinalKCLinkItem reports whether it is the final schema3-late item in the recipes layer
// declaring kc.link, so multiple kc.link declarations coalesce into one kmutil link pass.
func (a *assembler) isFinalKCLinkItem(it item) bool {
	last := ""
	for _, cand := range a.items["recipes"] {
		if cand.kind == "schema3-late" && a.patchHasLateOp(cand.recipe, schema3.LateKCLink) {
			last = cand.recipe
		}
	}
	return last == "" || last == it.recipe
}

// dispatchSchema3Late runs Group 2 typed late ops declared by a schema3 patch through native Go handlers.
func (a *assembler) dispatchSchema3Late(ctx context.Context, rep *work.Report, it item, env map[string]string) error {
	p := a.schema3Patch(it.recipe)
	if p == nil || len(p.Late) == 0 {
		if a.hasNativeHook(it.recipe) && a.config.kitDir != "" {
			return a.runNativeHook(ctx, rep, it)
		}
		if a.hasNativePost(it.recipe) && a.config.kitDir != "" {
			return a.runNativePost(ctx, rep, it, env)
		}
		if it.script != "" {
			return a.hookScript(ctx, it)
		}
		return fmt.Errorf("schema3 patch %s has no late ops or native handler", it.recipe)
	}
	kcLinked := false
	for _, op := range p.Late {
		switch op.Op {
		case schema3.LateKCLink:
			if kcLinked {
				continue
			}
			if !a.isFinalKCLinkItem(it) {
				a.cmd.say(fmt.Sprintf("schema3: %s: coalescing kc.link into final kernel-linking recipe", p.ID))
				kcLinked = true
				continue
			}
			if err := a.runOp(ctx, rep, producer.OpKernelLink, it, env); err != nil {
				return err
			}
			kcLinked = true
		case schema3.LateHaoEmbedStubs:
			if err := a.runOp(ctx, rep, producer.OpRuntimeEmbed, it, env); err != nil {
				return err
			}
		case schema3.LateHaoRecordIdentities:
			if err := a.runOp(ctx, rep, producer.OpNativeIdentities, it, env); err != nil {
				return err
			}
		case schema3.LateHaoStamp:
			dataRoot, err := a.root(ctx, "data")
			if err != nil {
				return err
			}
			if err := diskimg.SecureDataFolders(ctx, rep, dataRoot); err != nil {
				return err
			}
		case schema3.LateOCBindKernelRepairs:
			if err := a.runOp(ctx, rep, producer.OpOpenCoreBindRepairs, it, env); err != nil {
				return err
			}
		case schema3.LateCryptexRebuild:
			if err := a.runOp(ctx, rep, producer.OpCryptexSeal, it, env); err != nil {
				return err
			}
		case schema3.LateAOTBuild:
			if err := a.refreshAOT(ctx, rep); err != nil {
				return err
			}
		case schema3.LateRecoveryDevSSH:
			if err := a.applyDevRecoveryBaseSystem(ctx, p.ID); err != nil {
				return err
			}
		default:
			if a.hasNativeHook(p.ID) {
				if err := a.runNativeHook(ctx, rep, it); err != nil {
					return err
				}
			} else if a.hasNativePost(p.ID) {
				if err := a.runNativePost(ctx, rep, it, env); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("schema3 patch %s: unhandled late op %q", p.ID, op.Op)
			}
		}
	}
	return nil
}

// verifyStageCheckpoint enforces the Zero Unexplained Diffs From Stock invariant on volKey.
// For schema: 3 builds or any build with StockDir / StockManifests configured, missing mounts
// or missing/corrupt/mismatched baselines fail hard rather than skipping silently.
func (a *assembler) verifyStageCheckpoint(ctx context.Context, volKey string, part delta.Part) error {
	if !a.stockVerificationRequired() {
		return nil
	}
	mountPath := a.mounts[volKey]
	if mountPath == "" {
		return fmt.Errorf("delta checkpoint %s: required mount %q is missing", part, volKey)
	}
	stock, err := a.schema3Stock(part)
	if err != nil {
		return err
	}
	if stock == nil {
		return fmt.Errorf("delta checkpoint %s: missing pre-mutation stock baseline for mount %q", part, volKey)
	}
	rep, err := diskimg.VerifyPartCheckpoint(ctx, stock, mountPath, a.deltas)
	if err != nil {
		return err
	}
	a.cmd.say(fmt.Sprintf("delta checkpoint %s: ok (%d added, %d modified, %d replaced, %d removed, 0 unexplained)",
		part, rep.Declared.Added, rep.Declared.Modified, rep.Declared.Replaced, rep.Declared.Removed))
	return nil
}

// preflightSchema3 validates every scheduled schema3 patch and verifies that all static
// install/edit/entitlement source references resolve against the staged kit BEFORE the build
// creates or writes any disk image. Collects all failures in a single pass.
func (a *assembler) preflightSchema3(ctx context.Context) (bool, error) {
	if len(a.schema3ByID) == 0 {
		return false, nil
	}
	src := a.schema3Source()
	checkSource := func(s schema3.SourceResolver, from, to string) error {
		if strings.HasPrefix(from, "apple:") {
			// Pristine macOS 27 System DMG is mounted on demand during assembly.
			return nil
		}
		if sc, ok := s.(schema3.SourceChecker); ok {
			return sc.CheckFor(from, to)
		}
		if tr, ok := s.(schema3.TargetSourceResolver); ok {
			_, err := tr.ResolveFor(from, to)
			return err
		}
		_, err := s.Resolve(from)
		return err
	}
	hasProducer := func(op string) bool {
		return schema3.DefaultLateOpRegistered(producer.Default(), op)
	}

	var problems []string
	checkPatchSources := func(label string, p *schema3.Patch, s schema3.SourceResolver, checkTests bool) {
		if err := p.Validate(); err != nil {
			problems = append(problems, fmt.Sprintf("%s: validate: %v", label, err))
			return
		}
		if checkTests && len(p.Tests) > 0 {
			if err := schema3.EvaluateTests(ctx, p, schema3.TestContext{HasProducer: hasProducer}); err != nil {
				problems = append(problems, fmt.Sprintf("%s: applicability: %v", label, err))
			}
		}
		for _, ins := range p.Install {
			if ins.Unpack && strings.Contains(ins.From, ".cpio!") {
				ar, ok := s.(schema3.ArchiveSourceResolver)
				if !ok {
					problems = append(problems, fmt.Sprintf("%s: unpack %s: source resolver does not support archives", label, ins.To))
					continue
				}
				archPath, _, found := ar.ArchivePath(ins.From)
				if !found {
					problems = append(problems, fmt.Sprintf("%s: unpack %s: archive %q could not be resolved", label, ins.To, ins.From))
					continue
				}
				if _, err := os.Stat(archPath); err != nil {
					problems = append(problems, fmt.Sprintf("%s: unpack %s: %v", label, ins.To, err))
				}
				continue
			}
			if ins.Tree && !ins.Unpack {
				dr, ok := s.(schema3.DirSourceResolver)
				if !ok {
					problems = append(problems, fmt.Sprintf("%s: tree install %s: source resolver does not support directories", label, ins.To))
					continue
				}
				if _, err := dr.ResolveDir(ins.From); err != nil {
					problems = append(problems, fmt.Sprintf("%s: tree install %s: %v", label, ins.To, err))
				}
				continue
			}
			if err := checkSource(s, ins.From, ins.To); err != nil {
				problems = append(problems, fmt.Sprintf("%s: install %s: %v", label, ins.To, err))
			}
		}
		for _, ed := range p.Edit {
			if ed.InputFrom != "" {
				if err := checkSource(s, ed.InputFrom, ed.Path); err != nil {
					problems = append(problems, fmt.Sprintf("%s: edit %s input_from: %v", label, ed.Path, err))
				}
			}
			if ed.Sign != nil && len(ed.Sign.EntitlementsFrom) > 0 {
				kind := ed.Sign.EntitlementsFrom["kind"]
				refPath := ed.Sign.EntitlementsFrom["path"]
				if kind != "" && refPath != "" {
					if err := checkSource(s, kind+":"+refPath, ed.Path); err != nil {
						problems = append(problems, fmt.Sprintf("%s: edit %s entitlements_from: %v", label, ed.Path, err))
					}
				}
			}
		}
	}

	checkedAny := false
	for _, layer := range []string{"recipes", "cache-build", "cache-install", "posts"} {
		for _, it := range a.items[layer] {
			p := a.schema3Patch(it.recipe)
			if p == nil {
				continue
			}
			switch it.kind {
			case "schema3":
				checkedAny = true
				checkPatchSources(p.ID, p, src, true)
			case "schema3-late", "recipe":
				checkedAny = true
				if err := p.Validate(); err != nil {
					problems = append(problems, fmt.Sprintf("%s: validate: %v", p.ID, err))
					continue
				}
				if len(p.Tests) > 0 {
					if err := schema3.EvaluateTests(ctx, p, schema3.TestContext{HasProducer: hasProducer}); err != nil {
						problems = append(problems, fmt.Sprintf("%s: applicability: %v", p.ID, err))
					}
				}
				if a.patchHasLateOp(it.recipe, schema3.LateRecoveryDevSSH) {
					for _, row := range []string{"test_host_key", "test_authorized_key"} {
						if a.config.Schema3 == nil || a.config.Schema3.Artifacts[row] == "" {
							problems = append(problems, fmt.Sprintf("%s: missing required artifact %q for recovery.dev-ssh", p.ID, row))
						} else if _, err := os.Stat(a.config.Schema3.Artifacts[row]); err != nil {
							problems = append(problems, fmt.Sprintf("%s: artifact %q: %v", p.ID, row, err))
						}
					}
				}
				// Patches with OpCryptexSeal + direct files run applyUserspaceFiles before sealing.
				if a.patchHasLateOp(it.recipe, schema3.LateCryptexRebuild) {
					inputsDir := filepath.Join(hookDir(it), "inputs")
					if _, err := os.Stat(inputsDir); err != nil && a.config.kitDir != "" {
						kitInputs := filepath.Join(a.config.kitDir, "hooks", filepath.Base(hookDir(it)), "inputs")
						if _, kerr := os.Stat(kitInputs); kerr == nil {
							inputsDir = kitInputs
						}
					}
					direct, artifacts := filterDirectUserspacePatch(p, inputsDir)
					if len(direct.Install) > 0 || len(direct.Edit) > 0 || len(direct.Mkdir) > 0 || len(direct.Remove) > 0 {
						for row := range artifacts {
							if a.config.Schema3 != nil && a.config.Schema3.Artifacts[row] != "" {
								artifacts[row] = a.config.Schema3.Artifacts[row]
							}
						}
						donors := map[string]string{}
						if a.config.Donors["native"] != "" {
							donors["tahoe"] = filepath.Join(a.config.Donors["native"], "payload/system")
						}
						uSrc := &schema3.KitSource{
							Artifacts: artifacts,
							Donors:    donors,
						}
						checkPatchSources(p.ID+" (direct)", &direct, uSrc, true)
					}
				}
			}
		}
	}

	if len(problems) > 0 {
		return false, &work.Stop{
			What: "build preflight failed before touching the disk",
			Why:  strings.Join(problems, "; "),
			Left: "nothing was erased or written",
			Do:   []string{"Fix the reported patch or staged kit input, then run the build again."},
		}
	}
	return checkedAny, nil
}
