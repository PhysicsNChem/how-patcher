package kit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
)

func exists(path string) bool { _, err := os.Stat(path); return err == nil }
func stepDir(stage, name string, i int) string {
	parent := "hooks"
	if stage == "post" {
		parent = "post"
	}
	return filepath.Join(parent, fmt.Sprintf("%02d-%s", i+1, name))
}

func (m *maker) stageNativeData(name, dst string) error {
	for _, asset := range producer.Default().StageAssets(name) {
		src := filepath.Join(m.Top, filepath.FromSlash(asset.Src))
		target := filepath.Join(dst, filepath.FromSlash(asset.Dst))
		if exists(src) && !exists(target) {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := m.copy(src, target); err != nil {
				return err
			}
		}
	}
	if rfs, ok := producer.Default().ReadFromShare(name); ok {
		target := filepath.Join(dst, "read-from-share.txt")
		if !exists(target) {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(target, []byte(rfs), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *maker) stageRecipes() error {
	// Pass 1: stage native runtime recipes into m.share first so shared rows (e.g. golden_gate_userspace,
	// hao_runtime) are verified directly in m.share before overlay-only recipes reference them via m.take.
	g1, _ := errgroup.WithContext(m.ctx)
	g1.SetLimit(min(runtime.GOMAXPROCS(0), 4))
	for i, s := range m.plan.Steps {
		if !producer.Default().NeedsStage(s.Name) {
			continue
		}
		g1.Go(func() error {
			base := filepath.Join(m.tree.Patches, s.Name)
			dst := m.at(stepDir(s.Stage, s.Name, i))
			if s.Stage == "oclp-hook" {
				src := filepath.Join(base, "src")
				if exists(src) {
					if err := m.copy(src, dst); err != nil {
						return err
					}
				}
				if exists(filepath.Join(dst, "hook.sh")) {
					return fmt.Errorf("%s has a Tahoe-first hook", s.Name)
				}
				_ = os.Remove(filepath.Join(dst, "kc-hook.sh"))
			} else {
				// Native post recipes only read src/, read-from-share.txt, build/, and inputs/ — never tests/ or changes/.
				if src := filepath.Join(base, "src"); exists(src) {
					if err := m.copy(src, filepath.Join(dst, "src")); err != nil {
						return err
					}
				}
				if rfs := filepath.Join(base, "read-from-share.txt"); exists(rfs) {
					if err := m.copy(rfs, filepath.Join(dst, "read-from-share.txt")); err != nil {
						return err
					}
				}
			}
			if err := m.stageNativeData(s.Name, dst); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(dst, "inputs"), 0o755); err != nil {
				return err
			}
			script := filepath.Join(base, "make.sh")
			if exists(script) || producer.Default().IsBuildRecipe(s.Name) {
				out := filepath.Join(dst, "build")
				if err := m.buildInputs(s.Name, script, out); err != nil {
					return err
				}
				m.buildsMu.Lock()
				m.builds[s.Name] = out
				m.buildsMu.Unlock()
			}
			for _, row := range s.Inputs {
				if err := m.stage(row, filepath.Join(dst, "inputs", row)); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := g1.Wait(); err != nil {
		return err
	}

	// Pass 2: overlay-only recipes (and payload-only native steps) verify inputs into m.temp via m.take
	// for kit:overlays and leave only a lightweight directory marker in m.share.
	g2, _ := errgroup.WithContext(m.ctx)
	g2.SetLimit(min(runtime.GOMAXPROCS(0), 4))
	for i, s := range m.plan.Steps {
		if producer.Default().NeedsStage(s.Name) {
			continue
		}
		g2.Go(func() error {
			base := filepath.Join(m.tree.Patches, s.Name)
			dst := m.at(stepDir(s.Stage, s.Name, i))
			if s.Stage == "oclp-hook" && exists(filepath.Join(base, "src", "hook.sh")) {
				return fmt.Errorf("%s has a Tahoe-first hook", s.Name)
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if script := filepath.Join(base, "make.sh"); exists(script) {
				out := filepath.Join(m.temp, "builds", s.Name)
				if err := m.buildInputs(s.Name, script, out); err != nil {
					return err
				}
				m.buildsMu.Lock()
				m.builds[s.Name] = out
				m.buildsMu.Unlock()
			}
			for _, row := range s.Inputs {
				if _, err := m.take(row); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return g2.Wait()
}

func (m *maker) writeManifest() error {
	if err := m.copy(m.at("pristine", "fl"), m.at("assembly-source", "fl")); err != nil {
		return err
	}
	if exists(m.at("pristine", "volgroup")) {
		if err := m.copy(m.at("pristine", "volgroup"), m.at("assembly-source", "volgroup")); err != nil {
			return err
		}
	}
	if err := m.stageAOTWorker(); err != nil {
		return err
	}
	var digests []string
	for _, s := range m.plan.Steps {
		d := m.Digests[s.Name] // a release's whole digest, or a checkout's from docs/MANIFEST.md: MANIFEST.txt keeps 12
		if len(d) < 12 {
			return fmt.Errorf("the release has no digest for recipe %s", s.Name)
		}
		digests = append(digests, s.Name, d[:12])
	}
	row, _ := m.row("kdk")
	manifest := fmt.Sprintf("oclp %s (%s), PatcherSupportPkg %s\nkdk %s (%s)\nset %s: %s\nfoundation golden-first\n", m.revision, m.a.OCLP, m.psp, m.kdk, row.SHA256[:16], m.a.Set, strings.Join(digests, " "))
	if err := os.WriteFile(m.at("MANIFEST.txt"), []byte(manifest), 0644); err != nil {
		return err
	}
	data, err := os.ReadFile(m.targetPath)
	if err != nil {
		return err
	}
	value, err := pyjson.Decode(data)
	if err != nil {
		return err
	}
	target, ok := value.(*pyjson.Object)
	if !ok {
		return errors.New("target is not an object")
	}
	if err := writeObject(m.at("profile.json"), target.Get("oclp_hardware_profile"), 1); err != nil {
		return err
	}
	platform := target.Get("platform_data")
	if !target.Has("platform_data") {
		platform = pyjson.New()
	}
	if err := writeObject(m.at("target-data.json"), platform, 2); err != nil {
		return err
	}
	return m.declared()
}
func (m *maker) declared() error {
	out := pyjson.New()
	for _, s := range m.plan.Steps {
		var p struct {
			Schema int
			Pack   *string
			Files  []struct {
				Path, Layer, Content string
				Reason               *string
			}
			Install []struct {
				To string
			}
			Edit []struct {
				Path string
			}
			Late []struct {
				Path string
			}
		}
		file, _ := m.tree.RecipeFile(s.Name)
		if err := read(file, &p); err != nil {
			return err
		}
		files := []string{}
		seed := pyjson.New()
		if p.Schema == 3 {
			for _, ins := range p.Install {
				if ins.To != "" {
					files = append(files, ins.To)
				}
			}
			for _, ed := range p.Edit {
				if ed.Path != "" {
					files = append(files, ed.Path)
				}
			}
			for _, l := range p.Late {
				if l.Path != "" {
					files = append(files, l.Path)
				}
			}
		} else {
			for _, f := range p.Files {
				if f.Path != "" && f.Layer == "" {
					files = append(files, f.Path)
				}
				if f.Content == "seed" {
					var reason any
					if f.Reason != nil {
						reason = *f.Reason
					}
					seed.Set(f.Path, reason)
				}
			}
		}
		slices.Sort(files)
		var pack any
		if p.Pack != nil {
			pack = *p.Pack
		}
		value := pyjson.New()
		value.Set("pack", pack)
		value.Set("files", slices.Compact(files))
		value.Set("seed", seed)
		out.Set(s.Name, value)
	}
	return writeObject(m.at("declared.json"), out, 2)
}

// stageAOTWorker stages the external aot-worker helper binary into assembly-source/aot-worker
// and records its verified SHA-256 digest for kit.json so assemble runs OpHelperAOT exclusively.
func (m *maker) stageAOTWorker() error {
	dst := m.at("assembly-source", "aot-worker")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	var src string
	for _, cand := range []string{
		m.Config.AOTWorker,
		filepath.Join(m.Top, "build", "bin", runtime.GOARCH, "aot-worker"),
		filepath.Join(m.Top, "build", "bin", "aot-worker"),
	} {
		if cand != "" && exists(cand) {
			src = cand
			break
		}
	}
	if src != "" {
		if err := m.copy(src, dst); err != nil {
			return fmt.Errorf("stage aot-worker from %s: %w", src, err)
		}
		if err := os.Chmod(dst, 0o755); err != nil {
			return err
		}
	} else {
		workerSrc := filepath.Join(m.Top, "producers/helpers/aot-worker/main.c")
		libDir := filepath.Join(m.Top, "cryptex/rebuild/worker/lib")
		if !exists(workerSrc) {
			return nil
		}
		if err := m.command("clang", "-std=c11", "-O2", "-I"+libDir, "-o", dst, workerSrc, filepath.Join(libDir, "hao_worker.c")); err != nil {
			return fmt.Errorf("compile aot-worker: %w", err)
		}
		if err := os.Chmod(dst, 0o755); err != nil {
			return err
		}
	}
	sum, err := work.HashFile(m.ctx, nil, dst, nil)
	if err != nil {
		return fmt.Errorf("hash staged aot-worker: %w", err)
	}
	m.aotWorkerSHA256 = sum
	return nil
}

// aotCPU derives the target AOT CPU profile from the target hardware profile's CPU feature flags
// (never hardcoded in assemble). Targets advertising AVX2+BMI1+BMI2+FMA select "haswell";
// Ivy Bridge and generic targets select "baseline".
func (m *maker) aotCPU() string {
	have := map[string]bool{}
	for _, f := range m.target.HardwareProfile.CPU.Flags {
		have[strings.ToLower(strings.TrimSpace(f))] = true
	}
	for _, f := range m.target.HardwareProfile.CPU.Leafs {
		have[strings.ToLower(strings.TrimSpace(f))] = true
	}
	if have["avx2"] && have["bmi1"] && have["bmi2"] && have["fma"] {
		return "haswell"
	}
	return "baseline"
}
