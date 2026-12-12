package assemble

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/producer"
)

// Only the test doubles allow substituting a runner. Their dispatch keys stay fixed.
type testProducer struct{ producer.Producer }

func overrideProducer(t *testing.T, name string, run func(context.Context, producer.Request) (producer.Result, error)) {
	t.Helper()
	p, _ := producer.Default().Get(name)
	fake, ok := p.(*testProducer)
	if !ok {
		t.Fatalf("missing test double for %q", name)
	}
	original := fake.Producer
	t.Cleanup(func() { fake.Producer = original })
	fake.Producer = producer.NewFunc(original.Spec(), run)
}

func init() {
	registerTestDoubles(producer.Default())
}

// registerTestDoubles registers lightweight fake producers so plan/assemble unit tests
// run without importing the producers module or root register wiring.
func registerTestDoubles(reg *producer.Registry) {
	register := func(p producer.Producer) { reg.MustRegister(&testProducer{p}) }
	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpTahoeInstall,
		Family: "inputs",
		Pure:   true,
		Reads:  []string{"artifact"},
		Writes: []string{"target"},
	}, func(_ context.Context, req producer.Request) (producer.Result, error) {
		ts := req.Settings.(producer.TahoeInstallSettings)
		artRoot := req.Views["artifact"].Root()
		raw, err := artRoot.ReadFile("manifest.json")
		if err != nil {
			return producer.Result{}, err
		}
		var m struct {
			Entries []struct {
				Role       string            `json:"role"`
				Path       string            `json:"path"`
				Kind       string            `json:"kind"`
				SHA256     string            `json:"sha256"`
				UID        uint64            `json:"uid"`
				GID        uint64            `json:"gid"`
				Mode       string            `json:"mode"`
				Flags      string            `json:"flags"`
				LinkTarget string            `json:"link_target"`
				Xattrs     map[string]string `json:"xattrs"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return producer.Result{}, err
		}
		plan := &producer.TahoeInstallPlan{Role: ts.Role}
		for _, e := range m.Entries {
			if e.Role != ts.Role {
				continue
			}
			var mode uint32 = 0o644
			if e.Mode != "" {
				if v, err := strconv.ParseUint(e.Mode, 8, 32); err == nil {
					mode = uint32(v)
				}
			}
			var flags uint32
			if e.Flags != "" {
				if v, err := strconv.ParseUint(e.Flags, 16, 32); err == nil {
					flags = uint32(v)
				}
			}
			xattrs := map[string][]byte{}
			for k, hexVal := range e.Xattrs {
				if val, err := hex.DecodeString(hexVal); err == nil {
					xattrs[k] = val
				}
			}
			plan.ReplaceRoots = append(plan.ReplaceRoots, e.Path)
			plan.Entries = append(plan.Entries, producer.TahoeInstallEntry{
				Path: e.Path, Kind: e.Kind, LinkTarget: e.LinkTarget, SHA256: e.SHA256,
				UID: e.UID, GID: e.GID, Mode: mode, Flags: flags, Xattrs: xattrs,
			})
		}
		return producer.Result{Output: plan}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpHardwareIntelKDK,
		Family: "inputs",
		Pure:   true,
		Reads:  []string{"kdk"},
		Writes: []string{"system"},
	}, func(_ context.Context, req producer.Request) (producer.Result, error) {
		srcDir := req.Views["kdk"].Root().Name()
		err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(srcDir, p)
			if rel == "." {
				return os.MkdirAll(req.StageDir, 0o755)
			}
			dst := filepath.Join(req.StageDir, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(dst, b, 0o644)
		})
		return producer.Result{Output: producer.HardwareIntelKDKResult{}}, err
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpHardwareApply,
		Family: "inputs",
		Pure:   true,
		Reads:  []string{"artifact", "system", "data"},
		Writes: []string{"system", "data"},
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{Output: &producer.HardwareApplyPlan{}}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:        producer.OpKernelLink,
		Family:      "kernel",
		Pure:        true,
		Reads:       []string{"system", "recipe"},
		Writes:      []string{"system", "preboot"},
		HookRecipes: []string{"darwin27-kernel"},
	}, func(_ context.Context, req producer.Request) (producer.Result, error) {
		ks := req.Settings.(producer.KernelLinkSettings)
		recDir := req.Views["recipe"].Root().Name()
		if testKernelLinkHook != nil {
			testKernelLinkHook(ks, filepath.Base(recDir))
		}
		pre := filepath.Join(recDir, "prelinked")
		names := []string{"BootKernelExtensions.kc", "BootKernelExtensions.kc.elides", "SystemKernelExtensions.kc"}
		var present []string
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(pre, name))
			if err != nil {
				continue
			}
			dst := filepath.Join(req.StageDir, "System/Library/KernelCollections", name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return producer.Result{}, err
			}
			if err := os.WriteFile(dst, b, 0o644); err != nil {
				return producer.Result{}, err
			}
			present = append(present, name)
		}
		if len(present) == 0 {
			return producer.Result{}, nil
		}
		boot := present
		if len(boot) > 2 {
			boot = boot[:2]
		}
		return producer.Result{Output: &producer.KernelLinkPlan{
			Group:          ks.Group,
			Prelinked:      true,
			CollectionsDir: "System/Library/KernelCollections",
			Names:          present,
			BootNames:      boot,
		}}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:        producer.OpCryptexSeal,
		Family:      "cryptex",
		Pure:        true,
		HookRecipes: []string{"golden-gate-userspace", "golden-gate-shared-cache-install"},
		ReadFromShare: map[string]string{
			"golden-gate-userspace": "golden_gate_userspace\nhao_runtime\n",
		},
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:        producer.OpRuntimeEmbed,
		Family:      "runtime",
		Pure:        true,
		HookRecipes: []string{"hao-runtime", "hao-runtime-fold-catalog"},
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:        producer.OpControlCenterGuards,
		Family:      "runtime",
		Pure:        true,
		HookRecipes: []string{"golden-gate-control-center-guards"},
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpCryptexPreflight,
		Family: "cryptex",
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpOpenCoreAudit,
		Family: "efi",
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpOpenCoreDropAppleDbl,
		Family: "efi",
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	register(producer.NewFunc(producer.Spec{
		Name:   producer.OpOpenCoreEarlyKexts,
		Family: "efi",
	}, func(context.Context, producer.Request) (producer.Result, error) {
		return producer.Result{}, nil
	}))

	// Stamp every test double so implementation-aware cache keys resolve deterministically.
	stamps := map[string]string{}
	for _, sp := range reg.All() {
		stamps[sp.Name] = string(artifact.DigestBytes([]byte("test-double:" + sp.Name)))
	}
	reg.SetStamps(stamps)
}
