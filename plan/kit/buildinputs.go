package kit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
)

// buildInputs stages recipe helper sources. The remaining make scripts in the
// reviewed assemblies only copy files with shell and standard macOS tools.
func (m *maker) buildInputs(name, script, out string) error {
	hookOp, _ := producer.Default().HookOp(name)
	postOp, _ := producer.Default().PostOp(name)
	_, hasShare := producer.Default().ReadFromShare(name)
	switch {
	case hookOp == producer.OpCryptexSeal && hasShare:
		// Native cache repairs (AudioNoConsole, MPSMatrix) run in-process in Go
		// via producers/cryptex/seal/cachefix; no Python fix tools are staged.
		return os.Mkdir(out, 0755)
	case hookOp == producer.OpCryptexSeal && !hasShare:
		foldDir := filepath.Join(out, "fold")
		if err := os.MkdirAll(foldDir, 0755); err != nil {
			return err
		}
		if err := m.copy(filepath.Join(m.Top, "cryptex/rebuild/providers.txt"), filepath.Join(foldDir, "providers.txt")); err != nil {
			return err
		}
		dst := filepath.Join(out, "cache")
		if err := os.MkdirAll(dst, 0755); err != nil {
			return err
		}
		spec := filepath.Join(m.Top, "release", "cache-rebuild", m.a.Golden)
		if err := m.copy(spec+".json", filepath.Join(dst, "config.json")); err != nil {
			return err
		}
		if err := m.copy(spec+"-inputs.json", filepath.Join(dst, "inputs.json")); err != nil {
			return err
		}
		var conf struct {
			Rows     map[string]string
			Features string
		}
		if err := read(spec+".json", &conf); err != nil {
			return err
		}
		// the providers the features select, which the native worker reads (the builder archive carries its own copy)
		if !plain(conf.Features) {
			return fmt.Errorf("invalid cache feature name %q", conf.Features)
		}
		if err := m.copy(filepath.Join(m.Top, "cryptex/rebuild/features", conf.Features+".json"), filepath.Join(dst, "selection.json")); err != nil {
			return err
		}
		for _, n := range conf.Rows {
			if !plain(n) {
				return fmt.Errorf("invalid cache input row %q", n)
			}
			if err := m.copy(filepath.Join(m.Top, "release/inputs/common", n), filepath.Join(dst, n+".pin")); err != nil {
				return err
			}
		}
		return nil
	case postOp == producer.OpOpenCoreBindRepairs:
		return stageBinder(m.Top, out)
	default:
		return m.command("/bin/sh", script, out)
	}
}

func stageBinder(top, out string) error {
	const stageUnit = "src/kernel/kc-binder"
	const exe = stageUnit + "/kc-binder"
	r, err := os.OpenRoot(top)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.Mkdir(out, 0755); err != nil {
		return err
	}
	readSource := func(name string) ([]byte, error) {
		b, err := r.ReadFile(name)
		if err == nil {
			return b, nil
		}
		if rest, ok := strings.CutPrefix(name, "src/kernel/"); ok {
			if alt, err2 := r.ReadFile("intel/kernel/" + rest); err2 == nil {
				return alt, nil
			}
		}
		return nil, err
	}
	members := map[string]string{}
	copyFile := func(name, pin string) error {
		if !fs.ValidPath(name) {
			return fmt.Errorf("invalid binder path %q", name)
		}
		b, err := readSource(name)
		if err != nil {
			return err
		}
		sum := work.SHA256(b)
		if pin != "" && sum != pin {
			return fmt.Errorf("binder input %s differs from its pinned SHA-256", name)
		}
		if _, ok := members[name]; ok {
			return nil
		}
		dst := filepath.Join(out, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		mode := fs.FileMode(0644)
		if name == exe {
			mode = 0755
		}
		if err := os.WriteFile(dst, b, mode); err != nil {
			return err
		}
		members[name] = sum
		return nil
	}
	for _, name := range []string{exe, stageUnit + "/src/kcbind.py", stageUnit + "/src/compare.py", "src/kernel/foundation/commpage_build.py"} {
		if err := copyFile(name, ""); err != nil {
			return err
		}
	}
	recipes, err := fs.Glob(r.FS(), "intel/kernel/kc-binder/recipes/*.json")
	if err != nil {
		return err
	}
	if len(recipes) == 0 {
		recipes, err = fs.Glob(r.FS(), stageUnit+"/recipes/*.json")
		if err != nil {
			return err
		}
	}
	type pin struct{ Path, SHA256 string }
	for _, srcName := range recipes {
		name := stageUnit + "/recipes/" + filepath.Base(srcName)
		if err := copyFile(name, ""); err != nil {
			return err
		}
		var pins struct {
			Recipe pin `json:"kc_recipe"`
			Blob   pin `json:"pv_blob"`
		}
		if err := read(filepath.Join(out, name), &pins); err != nil {
			return err
		}
		for _, v := range []pin{pins.Recipe, pins.Blob} {
			if v.SHA256 == "" {
				return errors.New("binder input has no digest")
			}
			if err := copyFile(v.Path, v.SHA256); err != nil {
				return err
			}
		}
	}
	record := map[string]any{"unit": stageUnit, "operation": "stage", "files": members}
	b, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "stage.json"), append(b, '\n'), 0644)
}
