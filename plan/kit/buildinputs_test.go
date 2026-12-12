package kit

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/plan/kit/files"
)

// Verify native Go recipe helper staging produces the required data files
// without invoking any Python interpreter.
func TestRecipeHelperStagingWithoutPython(t *testing.T) {
	if _, ok := producer.Default().Get(producer.OpCryptexSeal); !ok {
		producer.Default().MustRegister(producer.NewFunc(producer.Spec{
			Name:        producer.OpCryptexSeal,
			Family:      "cryptex",
			HookRecipes: []string{"golden-gate-userspace", "golden-gate-shared-cache-install"},
			ReadFromShare: map[string]string{
				"golden-gate-userspace": "golden_gate_userspace\nhao_runtime\n",
			},
		}, func(context.Context, producer.Request) (producer.Result, error) { return producer.Result{}, nil }))
	}
	if _, ok := producer.Default().Get(producer.OpKernelLink); !ok {
		producer.Default().MustRegister(producer.NewFunc(producer.Spec{
			Name:        producer.OpKernelLink,
			Family:      "kernel",
			HookRecipes: []string{"darwin27-kernel"},
		}, func(context.Context, producer.Request) (producer.Result, error) { return producer.Result{}, nil }))
	}
	if _, ok := producer.Default().Get(producer.OpOpenCoreBindRepairs); !ok {
		producer.Default().MustRegister(producer.NewFunc(producer.Spec{
			Name:        producer.OpOpenCoreBindRepairs,
			Family:      "efi",
			PostRecipes: []string{"hao-opencore"},
		}, func(context.Context, producer.Request) (producer.Result, error) { return producer.Result{}, nil }))
	}
	top, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, n := range []string{"python", "python3", "python3.12", "python3.14"} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\nexit 81\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PYTHON", filepath.Join(bin, "python"))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	cases := map[string][]string{
		"golden-gate-userspace": {},
		"golden-gate-shared-cache-install": {
			"fold/providers.txt",
			"cache/config.json",
			"cache/inputs.json",
			"cache/selection.json",
		},
		"hao-opencore": {
			"stage.json",
		},
	}

	for name, wantPaths := range cases {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "go")
			m := maker{Config: Config{Top: top}, ctx: t.Context(), a: assembly{Golden: "26B131"}}
			if err := m.buildInputs(name, "", out); err != nil {
				t.Fatal(err)
			}
			for _, rel := range wantPaths {
				if _, err := os.Stat(filepath.Join(out, rel)); err != nil {
					t.Errorf("expected staged path %s: %v", rel, err)
				}
			}
			if err := files.Record(t.Context(), nil, out); err != nil {
				t.Fatal(err)
			}
		})
	}
}
