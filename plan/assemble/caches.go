package assemble

import (
	"context"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// DispatchShaderCacheHelper runs shader-cache-worker through the B2 producer
// registry (OpHelperShaderCache) with its verified SHA-256 and contract.
func DispatchShaderCacheHelper(ctx context.Context, reg *producer.Registry, rep *work.Report, workerPath, workerSHA string, payload producer.ShaderCacheHelperRequest, outDir string) (*worker.Result, producer.Result, error) {
	w := worker.Worker{
		Path:   workerPath,
		SHA256: workerSHA,
		Phases: []worker.Phase{
			{ID: "read", Doing: "reading MetalOld shader caches", Unit: "records"},
			{ID: "pack", Doing: "packing MetalOld shader cache archive", Unit: "files"},
		},
		Stops: map[string]func(facts map[string]string) *work.Stop{
			"input-invalid": func(f map[string]string) *work.Stop {
				why := f["reason"]
				if p := f["path"]; p != "" {
					why = p + ": " + why
				}
				return &work.Stop{What: "a MetalOld shader cache input is not valid", Why: why, Left: "nothing was written"}
			},
			"fault": func(f map[string]string) *work.Stop {
				return &work.Stop{What: "packing the MetalOld shader cache failed", Why: f["reason"], Left: "nothing was written"}
			},
		},
		CheckShare: 0.05,
	}
	return producer.RunHelper(ctx, reg, producer.OpHelperShaderCache, rep, w, payload, outDir)
}

// DispatchIconCacheHelper runs icon-cache-worker through the B2 producer
// registry (OpHelperIconCache) with its verified SHA-256 and contract.
func DispatchIconCacheHelper(ctx context.Context, reg *producer.Registry, rep *work.Report, workerPath, workerSHA string, payload producer.IconCacheHelperRequest, outDir string) (*worker.Result, producer.Result, error) {
	w := worker.Worker{
		Path:   workerPath,
		SHA256: workerSHA,
		Phases: []worker.Phase{
			{ID: "read", Doing: "validating IconServices v11 store indexes", Unit: "records"},
			{ID: "pack", Doing: "writing IconServices cache outputs", Unit: "files"},
		},
		Stops: map[string]func(facts map[string]string) *work.Stop{
			"input-invalid": func(f map[string]string) *work.Stop {
				why := f["reason"]
				if p := f["path"]; p != "" {
					why = p + ": " + why
				}
				return &work.Stop{What: "an IconServices cache input is not valid", Why: why, Left: "nothing was written"}
			},
			"fault": func(f map[string]string) *work.Stop {
				return &work.Stop{What: "writing the IconServices cache failed", Why: f["reason"], Left: "nothing was written"}
			},
		},
		CheckShare: 0.05,
	}
	return producer.RunHelper(ctx, reg, producer.OpHelperIconCache, rep, w, payload, outDir)
}

// DispatchSeedsHelper runs seeds-worker through the B2 producer registry
// (OpHelperSeeds) with its verified SHA-256 and contract.
func DispatchSeedsHelper(ctx context.Context, reg *producer.Registry, rep *work.Report, workerPath, workerSHA string, payload producer.SeedsHelperRequest, outDir string) (*worker.Result, producer.Result, error) {
	w := worker.Worker{
		Path:   workerPath,
		SHA256: workerSHA,
		Phases: []worker.Phase{
			{ID: "extract", Doing: "extracting macOS seed harvest", Unit: "entries"},
			{ID: "pack", Doing: "packing neutralized macOS seed artifact", Unit: "files"},
		},
		Stops: map[string]func(facts map[string]string) *work.Stop{
			"input-invalid": func(f map[string]string) *work.Stop {
				why := f["reason"]
				if p := f["path"]; p != "" {
					why = p + ": " + why
				}
				return &work.Stop{What: "a macOS seed harvest input is not valid", Why: why, Left: "nothing was written"}
			},
			"contaminated": func(f map[string]string) *work.Stop {
				why := f["detail"]
				if why == "" {
					why = f["path"] + " contains " + f["needle"]
				}
				return &work.Stop{What: "the seed artifact still contains harvest account or dev data", Why: why, Left: "nothing was written"}
			},
			"fault": func(f map[string]string) *work.Stop {
				return &work.Stop{What: "packing the macOS seed artifact failed", Why: f["reason"], Left: "nothing was written"}
			},
		},
		CheckShare: 0.05,
	}
	return producer.RunHelper(ctx, reg, producer.OpHelperSeeds, rep, w, payload, outDir)
}
