// Package seeds is the app's side of hao's seeds-worker helper
// (producers/helpers/seeds-worker): real macOS Font Registry SQLite seeds,
// normalized ditto User Template cpio archives, and LaunchServices stores.
package seeds

import (
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// Request is the JSON request accepted by seeds-worker.
type Request = producer.SeedsHelperRequest

// Phases are the phases reported by seeds-worker in the app's words.
var Phases = []worker.Phase{
	{ID: "extract", Doing: "extracting macOS seed harvest", Unit: "entries"},
	{ID: "pack", Doing: "packing neutralized macOS seed artifact", Unit: "files"},
}

// Stops are the words for seeds-worker's own stop codes.
var Stops = map[string]func(facts map[string]string) *work.Stop{
	"input-invalid": func(f map[string]string) *work.Stop {
		why := f["reason"]
		if p := f["path"]; p != "" {
			why = p + ": " + why
		}
		return &work.Stop{
			What: "a macOS seed harvest input is not valid",
			Why:  why,
			Left: "nothing was written",
			Do:   []string{"Verify the harvest archive and try again."},
		}
	},
	"contaminated": func(f map[string]string) *work.Stop {
		why := f["detail"]
		if why == "" {
			why = f["path"] + " contains " + f["needle"]
		}
		return &work.Stop{
			What: "the seed artifact still contains harvest account or dev data",
			Why:  why,
			Left: "nothing was written",
			Do:   []string{"Re-harvest from a clean first-login image without dev recipes."},
		}
	},
	"fault": func(f map[string]string) *work.Stop {
		return &work.Stop{
			What: "packing the macOS seed artifact failed",
			Why:  f["reason"],
			Left: "nothing was written",
			Do:   []string{"Start again. If it happens again, send a report: it is a fault in hao."},
		}
	},
}

// Helper constructs a worker.Worker descriptor for seeds-worker.
func Helper(path, sha256 string) worker.Worker {
	return worker.Worker{
		Path:       path,
		SHA256:     sha256,
		Phases:     Phases,
		Stops:      Stops,
		CheckShare: 0.05,
	}
}
