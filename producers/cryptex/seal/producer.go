package cryptex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	coreartifact "github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/diskio"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/producers/cryptex/seal/cachefix"
)

// Wiring holds host-injected dependencies for cryptex/seal producers so the
// producer package never reaches into disk/ or other producer families.
type Wiring struct {
	NewDMG           func(run func(context.Context, string, ...string) ([]byte, error)) diskio.DMG
	EmbedLaunchers   func(ctx context.Context, payloadDir, cryptexName, mountDir string) (int, int, error)
	InstallDriverKit func(ctx context.Context, rep *work.Report, artifactDir string, targetRoot *os.Root) error
	PlanCarrier      func(cache, row *os.Root) (*producer.IdentityCarrierResult, error)
	RunRebuild       func(ctx context.Context, rep *work.Report, w worker.Worker, payload any, outDir string) (*worker.Result, error)
	CheckPrivate     func(ctx context.Context, path string) (string, error)
	ProducerStamps   func() map[string]string
}

// Producers returns the pure stamped B2 Producers owned by producers/cryptex/seal.
func Producers(w Wiring) []producer.Producer {
	return []producer.Producer{
		producer.NewFunc(producer.Spec{
			Name:         producer.OpCryptexSeal,
			Family:       "cryptex",
			Package:      "producers/cryptex/seal",
			Pure:         true,
			Reads:        []string{"system", "preboot", "data", "recipe", "rosetta", "cache", "families", "driverkit"},
			Writes:       []string{"system", "preboot", "data"},
			HookRecipes:  []string{"golden-gate-userspace", "golden-gate-shared-cache-install"},
			StageRecipes: []string{"golden-gate-userspace", "golden-gate-shared-cache-install"},
			BuildRecipes: []string{"golden-gate-userspace", "golden-gate-shared-cache-install"},
			ReadFromShare: map[string]string{
				"golden-gate-userspace": "golden_gate_userspace\nhao_runtime\n",
			},
			StageAssets: map[string][]producer.StageAsset{
				"golden-gate-userspace": {
					{Src: "cryptex/seal/cachefix/data/compat-locators.json", Dst: "compat-locators.json"},
					{Src: "cryptex/seal/cachefix/data/model-gates.json", Dst: "model-gates.json"},
					{Src: "cryptex/seal/cachefix/data/prespecialization.json", Dst: "prespecialization.json"},
				},
			},
		}, func(ctx context.Context, req producer.Request) (producer.Result, error) {
			cs, ok := req.Settings.(producer.CryptexSealSettings)
			if !ok {
				return producer.Result{}, fmt.Errorf("cryptex.seal: expected CryptexSealSettings, got %T", req.Settings)
			}
			viewDir := func(k string) string {
				if v := req.Views[k]; v != nil && v.Root() != nil {
					return v.Root().Name()
				}
				return ""
			}
			sysDir := viewDir("system")
			recDir := viewDir("recipe")
			if sysDir == "" || recDir == "" {
				return producer.Result{}, errors.New("cryptex.seal: read-only system and recipe views are required")
			}

			// Pure staged prepare mode: when a read-only rosetta view and private StageDir are provided,
			// validate prespecialization and stage golden-gate-userspace.json without mutating any volume.
			if rosettaDir := viewDir("rosetta"); rosettaDir != "" && cs.Phase == "prepare" {
				if req.StageDir == "" {
					return producer.Result{}, errors.New("cryptex.seal(prepare): private StageDir is required")
				}
				plan, err := PrepareToStage(ctx, sysDir, rosettaDir, recDir, cs.Group, req.StageDir)
				if err != nil {
					return producer.Result{}, err
				}
				raw, err := os.ReadFile(filepath.Join(req.StageDir, filepath.FromSlash(recordPath)))
				if err != nil {
					return producer.Result{}, err
				}
				sum := work.SHA256(raw)
				return producer.Result{
					Output: plan,
					Artifacts: []coreartifact.Artifact{{
						Name:   recordPath,
						Kind:   coreartifact.ArtifactBlob,
						Scope:  coreartifact.ScopeFile,
						Digest: coreartifact.Digest(sum),
						Size:   int64(len(raw)),
						Path:   recordPath,
					}},
					Delta: &delta.Delta{
						Part: delta.PartSystem,
						Entries: []delta.Entry{{
							Path:   recordPath,
							Kind:   delta.KindFile,
							SHA256: sum,
							Size:   int64(len(raw)),
							Mode:   "0644",
							Reason: "golden-gate-userspace cryptex record",
						}},
					},
				}, nil
			}

			preDir := viewDir("preboot")
			dataDir := viewDir("data")
			if preDir == "" || dataDir == "" {
				return producer.Result{}, errors.New("cryptex.seal: preboot and data views are required for sealing")
			}
			preRoot, err := os.OpenRoot(preDir)
			if err != nil {
				return producer.Result{}, err
			}
			defer preRoot.Close()

			var dmgHandle diskio.DMG
			if w.NewDMG != nil {
				dmgHandle = w.NewDMG(nil)
			}
			var stamps map[string]string
			if w.ProducerStamps != nil {
				stamps = w.ProducerStamps()
			}
			step := &Step{
				Tools:            Tools{DMG: dmgHandle, Say: req.Say},
				System:           sysDir,
				Preboot:          preDir,
				PrebootRoot:      preRoot,
				PrebootDevice:    cs.PrebootDevice,
				Data:             dataDir,
				DataDevice:       cs.DataDevice,
				Group:            cs.Group,
				Recipe:           recDir,
				Cache:            viewDir("cache"),
				Families:         viewDir("families"),
				DriverKit:        viewDir("driverkit"),
				Target:           cachefix.Target{Model: cs.TargetModel, Data: cs.TargetData},
				SealedCacheDir:   cs.SealedCacheDir,
				KitInputsDigest:  cs.KitInputsDigest,
				ProducerStamps:   stamps,
				CheckPrivate:     w.CheckPrivate,
				EmbedLaunchers:   w.EmbedLaunchers,
				InstallDriverKit: w.InstallDriverKit,
				PlanCarrier:      w.PlanCarrier,
				RunRebuild:       w.RunRebuild,
			}
			sysDelta := &delta.Delta{
				Part: delta.PartSystem,
				Entries: []delta.Entry{
					{Path: recordPath, Reason: "golden-gate-userspace cryptex record"},
				},
			}
			if cs.Phase == "prepare" || cs.Recipe == "golden-gate-userspace" {
				if err := step.Prepare(ctx); err != nil {
					return producer.Result{}, err
				}
				if step.Cache != "" {
					return producer.Result{Delta: sysDelta}, nil
				}
				if err := step.Apply(ctx, req.Report); err != nil {
					return producer.Result{}, err
				}
				return producer.Result{Delta: sysDelta}, nil
			}
			if err := step.Apply(ctx, req.Report); err != nil {
				return producer.Result{}, err
			}
			if step.Cache != "" {
				sysDelta.Entries = append(sysDelta.Entries, delta.Entry{Path: foldRecord, Reason: "shared cache fold record"})
			}
			return producer.Result{Delta: sysDelta}, nil
		}),
		producer.NewFunc(producer.Spec{
			Name:    producer.OpCryptexPreflight,
			Family:  "cryptex",
			Package: "producers/cryptex/seal",
			Pure:    true,
			Reads:   []string{"cache"},
		}, func(ctx context.Context, req producer.Request) (producer.Result, error) {
			cacheView := req.Views["cache"]
			if cacheView == nil || cacheView.Root() == nil {
				return producer.Result{}, errors.New("cryptex.preflight: read-only cache view is required")
			}
			filesDir := ""
			if ov := req.Views["overlays"]; ov != nil && ov.Root() != nil {
				filesDir = ov.Root().Name()
			}
			return producer.Result{}, PreflightKit(ctx, cacheView.Root().Name(), filesDir, nil)
		}),
	}
}
