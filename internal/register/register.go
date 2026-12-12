// Package register wires all in-process and external helper producers into
// core's producer.Registry along with their build-time generated identity stamps.
// Only cmd/ entrypoints (and ci/ integration tests) import this package.
//
// All producer adapter logic lives inside the owning stamped packages under
// producers/; this file contains wiring only.
package register

//go:generate go run ../genstamp -out stamps_gen.go

import (
	"context"
	"os"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/diskio"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/disk/dmg"
	diskimg "github.com/lythka/hao/disk/image"
	"github.com/lythka/hao/plan/detect"
	engine "github.com/lythka/hao/plan/sys"
	cryptex "github.com/lythka/hao/producers/cryptex/seal"
	"github.com/lythka/hao/producers/efi"
	"github.com/lythka/hao/producers/efi/opencore"
	"github.com/lythka/hao/producers/inputs/apple27"
	"github.com/lythka/hao/producers/inputs/compilerservice"
	"github.com/lythka/hao/producers/inputs/hardware"
	"github.com/lythka/hao/producers/inputs/kcbuilder"
	"github.com/lythka/hao/producers/inputs/kdk"
	"github.com/lythka/hao/producers/inputs/livetext"
	"github.com/lythka/hao/producers/inputs/metal27"
	"github.com/lythka/hao/producers/inputs/oclp"
	"github.com/lythka/hao/producers/inputs/tahoe"
	"github.com/lythka/hao/producers/kernel"
	"github.com/lythka/hao/producers/metal/metallib"
	"github.com/lythka/hao/producers/metal/quad"
	"github.com/lythka/hao/producers/runtime/aot"
	haoruntimepkg "github.com/lythka/hao/producers/runtime/archive"
	"github.com/lythka/hao/producers/runtime/controlcenter"
	"github.com/lythka/hao/producers/runtime/identity"
	hrt "github.com/lythka/hao/producers/runtime/step"
)

func init() {
	registerInto(producer.Default())
}

func registerAll(reg *producer.Registry, list ...producer.Producer) {
	for _, p := range list {
		reg.MustRegister(p)
	}
}

func registerInto(reg *producer.Registry) {
	reg.SetStamps(producerStamps)

	// Stage-only metadata for recipes without an assemble-time Go hook.
	reg.RegisterStageRecipes("dev-capture", "dev-diagnostics")

	// External worker helpers (KindHelper, Standard C):
	// Only non-Go (C++/LLVM) or cross-architecture (Rosetta x86_64) operations run as separate helpers;
	// pure Go producers (including OpCryptexSeal and OpRuntimeEmbed) stay in process.
	registerAll(reg,
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperCacheRebuild,
			Family: "cryptex",
			Reads:  []string{"system", "os", "app", "data"},
			Writes: []string{"cache-family"},
		}),
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperShaderRepair,
			Family: "metal",
			Reads:  []string{"metallib"},
			Writes: []string{"metallib"},
		}),
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperAOT,
			Family: "runtime",
			Reads:  []string{"system", "aot-tool"},
			Writes: []string{"aot-cache"},
		}),
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperShaderCache,
			Family: "caches",
			Reads:  []string{"harvest", "shader-pack"},
			Writes: []string{"shader-cache"},
		}),
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperIconCache,
			Family: "caches",
			Reads:  []string{"harvest", "icon-index"},
			Writes: []string{"icon-cache"},
		}),
		producer.NewHelper(producer.Spec{
			Name:   producer.OpHelperSeeds,
			Family: "caches",
			Reads:  []string{"harvest"},
			Writes: []string{"font-registry", "user-template", "launchservices"},
		}),
	)

	runShaderHelper := func(ctx context.Context, rep *work.Report, w worker.Worker, payload any, out string) (*worker.Result, error) {
		wres, _, err := producer.RunHelper(ctx, reg, producer.OpHelperShaderRepair, rep, w, payload, out)
		return wres, err
	}

	// Wire disk/dmg read-only image mounter into inputs/apple27 (disk exclusively owns hdiutil/diskutil).
	apple27.SetMounter(dmg.Mounted)

	// Single-producer packages
	registerAll(reg,
		kernel.Producer(),
		controlcenter.Producer(),
		haoruntimepkg.Producer(),
		metallib.Producer(runShaderHelper),
		quad.Producer(),
		oclp.Producer(),
		kcbuilder.Producer(),
		livetext.Producer(runShaderHelper),
		compilerservice.Producer(),
		metal27.Producer(),
	)

	// Multi-producer packages
	registerAll(reg, cryptex.Producers(cryptex.Wiring{
		NewDMG: func(run func(context.Context, string, ...string) ([]byte, error)) diskio.DMG {
			return dmg.Engine{Run: run}
		},
		EmbedLaunchers: func(_ context.Context, payloadDir, cryptexName, mountDir string) (int, int, error) {
			return hrt.EmbedCryptex(payloadDir, cryptexName, mountDir)
		},
		InstallDriverKit: func(ctx context.Context, rep *work.Report, artifactDir string, targetRoot *os.Root) error {
			artView, err := diskimg.OpenReadOnlyView("artifact", artifactDir)
			if err != nil {
				return err
			}
			defer artView.Close()
			res, err := reg.Run(ctx, producer.OpTahoeInstall, producer.Request{
				Report:   rep,
				Views:    map[string]artifact.View{"artifact": artView},
				Settings: producer.TahoeInstallSettings{Role: "driverkit-cache"},
			})
			if err != nil {
				return err
			}
			plan, _ := res.Output.(*producer.TahoeInstallPlan)
			return diskimg.ApplyTahoePlan(ctx, rep, artView.Root(), targetRoot, plan)
		},
		PlanCarrier: identity.PlanCarrierForProducer,
		RunRebuild: func(ctx context.Context, rep *work.Report, w worker.Worker, payload any, outDir string) (*worker.Result, error) {
			wres, _, err := producer.RunHelper(ctx, reg, producer.OpHelperCacheRebuild, rep, w, payload, outDir)
			return wres, err
		},
		CheckPrivate: func(ctx context.Context, path string) (string, error) {
			return detect.OthersCanChange(ctx, engine.System{}, path, 0)
		},
		ProducerStamps: func() map[string]string {
			out := map[string]string{}
			for _, op := range []string{
				producer.OpCryptexSeal,
				producer.OpRuntimeEmbed,
				producer.OpNativeIdentities,
				producer.OpTahoeInstall,
			} {
				if d, ok := reg.Identity(op); ok && d.Valid() {
					out[op] = string(d)
				}
			}
			return out
		},
	})...)
	registerAll(reg, hrt.Producers()...)
	registerAll(reg, identity.Producers()...)
	registerAll(reg, opencore.Producers(hrt.StampBytes)...)
	registerAll(reg, hardware.Producers()...)
	registerAll(reg, tahoe.Producers()...)
	registerAll(reg, aot.Producers()...)
	registerAll(reg, apple27.Producers()...)
	registerAll(reg, kdk.Producers()...)
	registerAll(reg, efi.Producers()...)
}
