package assemble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/dmg"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/detect"
	"github.com/lythka/hao/plan/schema3"
	engine "github.com/lythka/hao/plan/sys"
)

func hookDir(it item) string {
	if it.folder != "" {
		return it.folder
	}
	return filepath.Dir(it.script)
}

func hookPath(h Hook) string {
	if h.Folder != "" {
		return h.Folder
	}
	return filepath.Dir(h.Script)
}

func (a *assembler) hasNativeHook(recipe string) bool {
	return producer.Default().HasHook(recipe)
}

func (a *assembler) hasNativePost(recipe string) bool {
	return producer.Default().HasPost(recipe)
}

func isKernelLinkHook(recipe string) bool {
	op, ok := producer.Default().HookOp(recipe)
	return ok && op == producer.OpKernelLink
}

func isRuntimeEmbedHook(recipe string) bool {
	op, ok := producer.Default().HookOp(recipe)
	return ok && op == producer.OpRuntimeEmbed
}

func isControlCenterHook(recipe string) bool {
	op, ok := producer.Default().HookOp(recipe)
	return ok && op == producer.OpControlCenterGuards
}

func isUserspaceHook(recipe string) bool {
	op, ok := producer.Default().HookOp(recipe)
	if !ok || op != producer.OpCryptexSeal {
		return false
	}
	_, hasShare := producer.Default().ReadFromShare(recipe)
	return hasShare
}

func isCacheRebuildHook(recipe string) bool {
	op, ok := producer.Default().HookOp(recipe)
	return ok && op == producer.OpCryptexSeal && !isUserspaceHook(recipe)
}

func (a *assembler) runNativeHook(ctx context.Context, rep *work.Report, it item) error {
	op, ok := producer.Default().HookOp(it.recipe)
	if !ok {
		return fmt.Errorf("no native hook producer registered for %q", it.recipe)
	}
	if isUserspaceHook(it.recipe) {
		if err := a.applyUserspaceFiles(ctx, it); err != nil {
			return err
		}
	}
	return a.runOp(ctx, rep, op, it, nil)
}

func (a *assembler) runNativePost(ctx context.Context, rep *work.Report, it item, env map[string]string) error {
	op, ok := producer.Default().PostOp(it.recipe)
	if !ok {
		return fmt.Errorf("no native post producer registered for %q", it.recipe)
	}
	return a.runOp(ctx, rep, op, it, env)
}

func (a *assembler) runOp(ctx context.Context, rep *work.Report, op string, it item, env map[string]string) error {
	p, found := producer.Default().Get(op)
	if !found {
		return fmt.Errorf("producer %q is not registered", op)
	}
	return a.runPureOp(ctx, rep, op, p.Spec(), it, env)
}

// runPureOp executes a Pure: true producer strictly through read-only artifact.Views and a
// private StageDir, then hands its returned plan or Delta to disk/image (exclusive disk
// ownership of mounted volume mutations).
func (a *assembler) runPureOp(ctx context.Context, rep *work.Report, op string, sp producer.Spec, it item, env map[string]string) error {
	if op == producer.OpCryptexSeal {
		return a.runCryptexSeal(ctx, rep, it)
	}

	stageBase := a.work
	if stageBase == "" {
		stageBase = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(stageBase, "stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	views := map[string]artifact.View{}
	var closers []func() error
	defer func() {
		for _, fn := range closers {
			_ = fn()
		}
	}()
	addView := func(name, dir string) error {
		v, verr := diskimg.OpenReadOnlyView(name, dir)
		if verr != nil {
			return fmt.Errorf("pure producer %s: open view %q: %w", op, name, verr)
		}
		views[name] = v
		closers = append(closers, v.Close)
		return nil
	}

	needPristine := false
	for _, name := range sp.Reads {
		switch name {
		case "system", "esp", "data", "preboot", "recovery":
			mnt := a.mounts[name]
			if mnt == "" {
				return fmt.Errorf("pure producer %s: required mount %q is missing", op, name)
			}
			if err := addView(name, mnt); err != nil {
				return err
			}
		case "recipe":
			dir := hookDir(it)
			if dir == "" {
				return fmt.Errorf("pure producer %s: recipe folder is missing", op)
			}
			if err := addView("recipe", dir); err != nil {
				return err
			}
		case "native_donor":
			if a.config.Donors["native"] == "" {
				return fmt.Errorf("pure producer %s: kit names no Tahoe native donors", op)
			}
			if err := addView("native_donor", filepath.Join(a.config.Donors["native"], "payload/system")); err != nil {
				return err
			}
		case "pristine":
			needPristine = true
		}
	}

	execAndApply := func(pctx context.Context) error {
		var settings any
		switch op {
		case producer.OpKernelLink:
			settings = producer.KernelLinkSettings{Group: a.group}
		case producer.OpRuntimeEmbed:
			settings = producer.RuntimeEmbedSettings{Recipe: it.recipe}
		}
		res, rerr := producer.Default().Run(pctx, op, producer.Request{
			Views:    views,
			StageDir: stageDir,
			Report:   rep,
			Say:      a.cmd.say,
			Settings: settings,
		})
		for _, line := range res.Lines {
			a.cmd.say(line)
		}
		if rerr != nil {
			return rerr
		}
		if kp, ok := res.Output.(*producer.KernelLinkPlan); ok {
			if err := a.refreshMount(pctx, "preboot"); err != nil {
				return err
			}
			sysRoot, err := a.root(pctx, "system")
			if err != nil {
				return err
			}
			preRoot, err := a.root(pctx, "preboot")
			if err != nil {
				return err
			}
			if stock, serr := a.schema3Stock(delta.PartSystem); serr == nil && stock != nil && a.deltas != nil {
				a.deltas.AttachStock(stock)
			}
			runTool := func(tctx context.Context, tool string, args ...string) error {
				if filepath.IsAbs(tool) {
					return a.kit(tctx, a.environment, append([]string{tool}, args...)...)
				}
				return a.cmd.run(tctx, append([]string{tool}, args...)...)
			}
			if err := diskimg.ApplyKernelLinkPlan(pctx, stageDir, sysRoot, preRoot, kp, runTool, a.deltas, it.recipe); err != nil {
				return err
			}
			return a.writeDeltas()
		}
		if rp, ok := res.Output.(*producer.RuntimeEmbedPlan); ok {
			if stock, serr := a.schema3Stock(delta.PartSystem); serr == nil && stock != nil && a.deltas != nil {
				a.deltas.AttachStock(stock)
			}
			applyErr := diskimg.ApplyRuntimeEmbedPlan(pctx, stageDir, a.mounts["system"], rp, a.deltas, it.recipe)
			if werr := a.writeDeltas(); werr != nil && applyErr == nil {
				return werr
			}
			return applyErr
		}
		if res.Delta != nil && len(res.Delta.Entries) > 0 {
			volKey := volumeKeyForPart(res.Delta.Part)
			mountPath := a.mounts[volKey]
			if mountPath == "" {
				return fmt.Errorf("pure producer %s: no mount for delta part %q", op, res.Delta.Part)
			}
			if stock, serr := a.schema3Stock(res.Delta.Part); serr == nil && stock != nil && a.deltas != nil {
				a.deltas.AttachStock(stock)
			}
			if err := diskimg.ApplyDelta(pctx, stageDir, mountPath, res.Delta, a.deltas, it.recipe); err != nil {
				return err
			}
			if err := a.writeDeltas(); err != nil {
				return err
			}
			if res.Delta.Part == delta.PartEFI {
				cfgPath := filepath.Join(mountPath, producer.OpenCoreConfigRel)
				if _, serr := os.Stat(cfgPath); serr == nil {
					if err := a.cmd.run(pctx, "plutil", "-lint", cfgPath); err != nil {
						return err
					}
				}
				if err := diskimg.CleanAppleDouble(pctx, mountPath); err != nil {
					return err
				}
			}
		}
		if br, ok := res.Output.(producer.OpenCoreBindRepairsResult); ok {
			if outDir := env["PATCH_OUTPUT_DIR"]; outDir != "" {
				for name, body := range br.Records {
					if err := os.WriteFile(filepath.Join(outDir, name), body, 0o644); err != nil {
						return err
					}
				}
			}
			_, targetData, err := readTargetInfo(env)
			if err != nil {
				return err
			}
			espView, err := diskimg.OpenReadOnlyView("esp", a.mounts["esp"])
			if err != nil {
				return err
			}
			defer espView.Close()
			reasonsView, err := diskimg.OpenReadOnlyView("reasons", filepath.Join(hookDir(it), "src"))
			if err != nil {
				return err
			}
			defer reasonsView.Close()
			if _, err := producer.Default().Run(pctx, producer.OpOpenCoreAudit, producer.Request{
				Views:    map[string]artifact.View{"esp": espView, "reasons": reasonsView},
				Settings: producer.OpenCoreAuditSettings{TargetData: targetData},
			}); err != nil {
				return err
			}
		}
		return nil
	}

	if needPristine {
		return a.withPristine(ctx, it, func(pristine *os.Root) error {
			views["pristine"] = artifact.WrapRoot("pristine", pristine)
			return execAndApply(ctx)
		})
	}
	return execAndApply(ctx)
}

func volumeKeyForPart(part delta.Part) string {
	switch part {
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
	default:
		return ""
	}
}

// runCryptexSeal executes pure OpCryptexSeal with strictly read-only views and private staging,
// handing every mounted volume mutation (Preboot, System, Data) exclusively to disk/image.
func (a *assembler) runCryptexSeal(ctx context.Context, rep *work.Report, it item) error {
	hookEnv := a.hookEnvironment(it)
	targetModel, targetData, err := readTargetInfo(hookEnv)
	if err != nil {
		return err
	}
	for _, key := range []string{"preboot", "data"} {
		if err := a.refreshMount(ctx, key); err != nil {
			return err
		}
	}
	var userspaceDir, cacheRecipeDir string
	for _, h := range a.config.Hooks {
		switch {
		case isUserspaceHook(h.Name):
			userspaceDir = hookPath(h)
		case isCacheRebuildHook(h.Name):
			cacheRecipeDir = hookPath(h)
		}
	}
	if userspaceDir == "" {
		userspaceDir = hookDir(it)
	}
	sysMount, preMount, dataMount := a.mounts["system"], a.mounts["preboot"], a.mounts["data"]
	if sysMount == "" || preMount == "" || dataMount == "" {
		return errors.New("cryptex.seal: mounted system, preboot, and data volumes are required")
	}

	doPrepare := it.phase == "prepare" || isUserspaceHook(it.recipe)
	doSeal := !doPrepare || cacheRecipeDir == ""

	if doPrepare {
		stageBase := a.work
		if stageBase == "" {
			stageBase = os.TempDir()
		}
		prepStage, err := os.MkdirTemp(stageBase, "stage-cryptex-prep-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(prepStage)

		rosettaDMG := filepath.Join(userspaceDir, "inputs/golden_gate_userspace/rosetta.dmg")
		if err := a.attachReadOnly(ctx, rosettaDMG, filepath.Join(stageBase, "rosetta-prepare"), func(rosRoot *os.Root) error {
			sysView, err := diskimg.OpenReadOnlyView("system", sysMount)
			if err != nil {
				return err
			}
			defer sysView.Close()
			recView, err := diskimg.OpenReadOnlyView("recipe", userspaceDir)
			if err != nil {
				return err
			}
			defer recView.Close()
			res, err := producer.Default().Run(ctx, producer.OpCryptexSeal, producer.Request{
				Views: map[string]artifact.View{
					"system":  sysView,
					"recipe":  recView,
					"rosetta": artifact.WrapRoot("rosetta", rosRoot),
				},
				StageDir: prepStage,
				Report:   rep,
				Say:      a.cmd.say,
				Settings: producer.CryptexSealSettings{
					Recipe: it.recipe,
					Phase:  "prepare",
					Group:  a.group,
				},
			})
			if err != nil {
				return err
			}
			if plan, ok := res.Output.(*producer.CryptexPreparePlan); ok && plan != nil {
				if stock, serr := a.schema3Stock(delta.PartSystem); serr == nil && stock != nil && a.deltas != nil {
					a.deltas.AttachStock(stock)
				}
				if err := diskimg.ApplyCryptexPreparePlan(ctx, prepStage, sysMount, preMount, hookEnv["PBU"], dmg.Engine{}, nil, plan, res.Delta, a.deltas, it.recipe); err != nil {
					return err
				}
				return a.writeDeltas()
			}
			if res.Output != nil {
				return fmt.Errorf("cryptex.seal(prepare): unexpected output %T", res.Output)
			}
			doSeal = false
			return nil
		}); err != nil {
			return err
		}
	}

	if !doSeal {
		return nil
	}

	stageBase := a.work
	if stageBase == "" {
		stageBase = os.TempDir()
	}
	sealStage, err := os.MkdirTemp(stageBase, "stage-cryptex-seal-*")
	if err != nil {
		return err
	}
	if err := os.Chmod(sealStage, 0o700); err != nil {
		_ = os.RemoveAll(sealStage)
		return err
	}
	defer os.RemoveAll(sealStage)
	if unsafe, err := detect.OthersCanChange(ctx, engine.System{}, sealStage, 0); err != nil {
		return err
	} else if unsafe != "" {
		return fmt.Errorf("cache workspace is not private: %s", unsafe)
	}

	views := map[string]artifact.View{}
	var closers []func() error
	defer func() {
		for _, fn := range closers {
			_ = fn()
		}
	}()
	addRO := func(name, dir string) error {
		v, err := diskimg.OpenReadOnlyView(name, dir)
		if err != nil {
			return fmt.Errorf("cryptex.seal: open view %q: %w", name, err)
		}
		views[name] = v
		closers = append(closers, v.Close)
		return nil
	}
	if err := addRO("system", sysMount); err != nil {
		return err
	}
	if err := addRO("recipe", userspaceDir); err != nil {
		return err
	}
	if err := addRO("data", dataMount); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		{"cache", cacheRecipeDir},
		{"families", a.config.CacheFamily},
		{"driverkit", hookEnv["TAHOE_DRIVERKIT_ARTIFACT"]},
	} {
		if kv[1] != "" {
			if err := addRO(kv[0], kv[1]); err != nil {
				return err
			}
		}
	}

	cs := producer.CryptexSealSettings{
		Recipe:      it.recipe,
		Phase:       "apply",
		Group:       a.group,
		TargetModel: targetModel,
		TargetData:  targetData,
	}
	if a.build != nil && a.build.BaseCacheDir != "" && a.target != nil && a.target.Kind() == "image" && cacheRecipeDir != "" {
		if dig, derr := a.cryptexKitInputsDigest(userspaceDir, cacheRecipeDir, hookEnv["TAHOE_DRIVERKIT_ARTIFACT"]); derr == nil && dig != "" {
			cs.SealedCacheDir = filepath.Join(a.build.BaseCacheDir, "cryptex-v1")
			cs.KitInputsDigest = dig
		}
	}
	res, err := producer.Default().Run(ctx, producer.OpCryptexSeal, producer.Request{
		Views:    views,
		StageDir: sealStage,
		Report:   rep,
		Say:      a.cmd.say,
		Settings: cs,
	})
	if err != nil {
		return err
	}
	if plan, ok := res.Output.(*producer.CryptexSealPlan); ok && plan != nil {
		if stock, serr := a.schema3Stock(delta.PartSystem); serr == nil && stock != nil && a.deltas != nil {
			a.deltas.AttachStock(stock)
		}
		if err := diskimg.ApplyCryptexSealPlan(ctx, rep, sealStage, sysMount, preMount, hookEnv["PBU"], dataMount, hookEnv["DATU"], dmg.Engine{}, nil, plan, res.Delta, a.deltas, it.recipe); err != nil {
			return err
		}
		return a.writeDeltas()
	}
	if res.Output != nil {
		return fmt.Errorf("cryptex.seal(apply): unexpected output %T", res.Output)
	}
	return nil
}

// withPristine attaches the build's pristine System (filesystem.dmg), preferring the recipe's own staged
// golden_gate_userspace input when present and otherwise using the kit's single shared a.config.Payload copy.
func (a *assembler) withPristine(ctx context.Context, it item, use func(*os.Root) error) error {
	dmg := filepath.Join(hookDir(it), "inputs/golden_gate_userspace/filesystem.dmg")
	if _, err := os.Stat(dmg); errors.Is(err, os.ErrNotExist) && a.config.Payload != "" {
		dmg = filepath.Join(a.config.Payload, "filesystem.dmg")
	}
	return a.attachReadOnly(ctx, dmg, filepath.Join(a.work, it.recipe+"-pristine"), use)
}

// hookScript starts an oclp-hook recipe's own script as golden-image.py starts it.
func (a *assembler) hookScript(ctx context.Context, it item) error {
	return a.kit(ctx, a.hookEnvironment(it), "sh", "-eu", it.script, a.mounts["system"])
}

func readTargetInfo(env map[string]string) (model string, data []byte, err error) {
	model = env["HAO_TARGET_MODEL"]
	if name := env["HAO_TARGET_DATA"]; name != "" {
		if st, serr := os.Stat(name); serr == nil && st.Mode().IsRegular() {
			data, err = os.ReadFile(name)
			if err != nil {
				return model, nil, err
			}
		}
	}
	return model, data, nil
}

func filterDirectUserspacePatch(p *schema3.Patch, inputsDir string) (schema3.Patch, map[string]string) {
	direct := *p
	direct.Late = nil
	direct.Install = nil
	artifacts := map[string]string{}
	for _, ins := range p.Install {
		if row, ok := strings.CutPrefix(ins.From, "artifact:"); ok {
			row, _, _ = strings.Cut(row, "/")
			direct.Install = append(direct.Install, ins)
			if row != "" {
				artifacts[row] = filepath.Join(inputsDir, row)
			}
		}
	}
	direct.Edit = nil
	directEditPaths := map[string]bool{}
	for _, ed := range p.Edit {
		isDSC := false
		for _, op := range ed.Ops {
			if op.Op == "dsc.replace" {
				isDSC = true
				break
			}
		}
		if !isDSC {
			direct.Edit = append(direct.Edit, ed)
			directEditPaths[ed.Path] = true
		}
	}
	direct.Tests = nil
	for _, pt := range p.Tests {
		switch pt.Kind {
		case "inventory":
			direct.Tests = append(direct.Tests, pt)
		case "bytes":
			if directEditPaths[pt.Path] {
				direct.Tests = append(direct.Tests, pt)
			}
		case "producer":
			// direct.Late is cleared above; late producer ops run in OpCryptexSeal.
		}
	}
	return direct, artifacts
}

// applyUserspaceFiles applies golden-gate-userspace's System-volume Group 1 installs (display_state_shim,
// corewifi_compat) and edits (CoreWiFiTahoe.dylib, WindowServer, hybridsearchd, launchd.plist) before
// buildCryptexes seals the OS and App cryptexes.
func (a *assembler) applyUserspaceFiles(ctx context.Context, it item) error {
	p := a.schema3Patch(it.recipe)
	if p == nil {
		return nil
	}
	direct, artifacts := filterDirectUserspacePatch(p, filepath.Join(hookDir(it), "inputs"))
	if len(direct.Install) == 0 && len(direct.Edit) == 0 && len(direct.Mkdir) == 0 && len(direct.Remove) == 0 {
		return nil
	}
	return a.withPristine(ctx, it, func(pristine *os.Root) error {
		donors := map[string]string{
			"apple": pristine.Name(),
		}
		if a.config.Donors["native"] != "" {
			donors["tahoe"] = filepath.Join(a.config.Donors["native"], "payload/system")
		}
		src := &schema3.KitSource{
			Artifacts: artifacts,
			Donors:    donors,
		}
		var dataRoot *os.Root
		if r, err := a.root(ctx, "data"); err == nil {
			dataRoot = r
		}
		stock, err := a.schema3Stock(delta.PartSystem)
		if err != nil {
			return err
		}
		if stock != nil && a.deltas != nil {
			a.deltas.AttachStock(stock)
		}
		opts := &schema3.ApplyOptions{
			Privileged: os.Geteuid() == 0,
			DataRoot:   dataRoot,
		}
		rep, err := schema3.ApplyToRootWithOptions(ctx, &direct, a.mounts["system"], src, a.deltas, stock, opts)
		if err != nil {
			return err
		}
		if err := a.writeDeltas(); err != nil {
			return err
		}
		a.cmd.say(fmt.Sprintf("schema3: %s: %d installed, %d edited", direct.ID, len(rep.Installed), len(rep.Edited)))
		return nil
	})
}
