// Package icons is the app's side of hao's icon-cache-worker helper
// (producers/helpers/icon-cache-worker): real macOS IconServices v11
// store.index + icon-caches.tar cache artifacts.
package icons

import (
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// RecordSpec describes one real v11 store.index record to append.
type RecordSpec = producer.IconIndexRecordSpec

// Request is the JSON request accepted by icon-cache-worker.
type Request = producer.IconCacheHelperRequest

// Phases are the phases reported by icon-cache-worker in the app's words.
var Phases = []worker.Phase{
	{ID: "read", Doing: "validating IconServices v11 store indexes", Unit: "records"},
	{ID: "pack", Doing: "writing IconServices cache outputs", Unit: "files"},
}

// Stops are the words for icon-cache-worker's own stop codes.
var Stops = map[string]func(facts map[string]string) *work.Stop{
	"input-invalid": func(f map[string]string) *work.Stop {
		why := f["reason"]
		if p := f["path"]; p != "" {
			why = p + ": " + why
		}
		return &work.Stop{
			What: "an IconServices cache input is not valid",
			Why:  why,
			Left: "nothing was written",
			Do:   []string{"Verify the harvest archive or v11 store.index and try again."},
		}
	},
	"fault": func(f map[string]string) *work.Stop {
		return &work.Stop{
			What: "writing the IconServices cache failed",
			Why:  f["reason"],
			Left: "nothing was written",
			Do:   []string{"Start again. If it happens again, send a report: it is a fault in hao."},
		}
	},
}

// Helper constructs a worker.Worker descriptor for icon-cache-worker.
func Helper(path, sha256 string) worker.Worker {
	return worker.Worker{
		Path:       path,
		SHA256:     sha256,
		Phases:     Phases,
		Stops:      Stops,
		CheckShare: 0.05,
	}
}
