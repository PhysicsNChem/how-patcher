// Package shaders is the app's side of hao's shader-cache-worker helper
// (producers/helpers/shader-cache-worker): real macOS MetalOld HD 4000
// functions.{list,data} and libraries.{list,data} shader cache packs.
package shaders

import (
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// Request is the JSON request accepted by shader-cache-worker.
type Request = producer.ShaderCacheHelperRequest

// Phases are the phases reported by shader-cache-worker in the app's words.
var Phases = []worker.Phase{
	{ID: "read", Doing: "reading MetalOld shader caches", Unit: "records"},
	{ID: "pack", Doing: "packing MetalOld shader cache archive", Unit: "files"},
}

// Stops are the words for shader-cache-worker's own stop codes.
var Stops = map[string]func(facts map[string]string) *work.Stop{
	"input-invalid": func(f map[string]string) *work.Stop {
		why := f["reason"]
		if p := f["path"]; p != "" {
			why = p + ": " + why
		}
		return &work.Stop{
			What: "a MetalOld shader cache input is not valid",
			Why:  why,
			Left: "nothing was written",
			Do:   []string{"Verify the harvest or base shader cache archive and try again."},
		}
	},
	"fault": func(f map[string]string) *work.Stop {
		return &work.Stop{
			What: "packing the MetalOld shader cache failed",
			Why:  f["reason"],
			Left: "nothing was written",
			Do:   []string{"Start again. If it happens again, send a report: it is a fault in hao."},
		}
	},
}

// Helper constructs a worker.Worker descriptor for shader-cache-worker.
func Helper(path, sha256 string) worker.Worker {
	return worker.Worker{
		Path:       path,
		SHA256:     sha256,
		Phases:     Phases,
		Stops:      Stops,
		CheckShare: 0.05,
	}
}
