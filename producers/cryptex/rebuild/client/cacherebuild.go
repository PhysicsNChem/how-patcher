// Package cacherebuild is the app's side of the standalone C++ cache-rebuild worker:
// what it is asked, and the words for its phases and its stops.
package cacherebuild

import (
	"maps"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// Row is the native worker's input row: the universal binary itself, its sha256 the row's.
const Row = "cache_rebuild_worker"

// NativeRequest is what the native cache-rebuild worker (operation "rebuild") is asked. The folder it writes into is
// given to Worker.Run ("out"): the 36 family files and beside records go straight there, with zero Python processes.
type NativeRequest struct {
	Operation                    string `json:"operation"`
	OS                           string `json:"os"`
	System                       string `json:"system"`
	App                          string `json:"app,omitempty"`
	Data                         string `json:"data,omitempty"`
	Selection                    string `json:"selection"`
	Build                        string `json:"build"`
	PristineIdentity             string `json:"pristine-identity,omitempty"`
	PristineSHA256               string `json:"pristine-sha256,omitempty"`
	Scratch                      string `json:"scratch,omitempty"`
	SwiftCatalog                 string `json:"swift-catalog,omitempty"`
	SwiftCatalogSHA256           string `json:"swift-catalog-sha256,omitempty"`
	Generator                    string `json:"generator"`
	GeneratorSHA256              string `json:"generator-sha256"`
	ObjCWriter                   string `json:"objc-writer"`
	ObjCWriterSHA256             string `json:"objc-writer-sha256,omitempty"`
	SwiftConformanceWriter       string `json:"swift-conformance-writer"`
	SwiftConformanceWriterSHA256 string `json:"swift-conformance-writer-sha256,omitempty"`
	SwiftTableWriter             string `json:"swift-table-writer,omitempty"`
	SwiftTableWriterSHA256       string `json:"swift-table-writer-sha256,omitempty"`
	Relocate                     string `json:"relocate,omitempty"`
	RelocateSHA256               string `json:"relocate-sha256,omitempty"`
	RuntimeO                     string `json:"runtime-o,omitempty"`
	RuntimeOSHA256               string `json:"runtime-o-sha256,omitempty"`
	WitnessTemplate              string `json:"witness-template,omitempty"`
	WitnessTemplateSHA256        string `json:"witness-template-sha256,omitempty"`
	DisasmLib                    string `json:"disasm-lib,omitempty"`
	DisasmLibSHA256              string `json:"disasm-lib-sha256,omitempty"`
	Threads                      int    `json:"threads,omitempty"`
}

// NativePhases are the 13 phases of the native worker's "rebuild" operation, with their counted units and plain words.
var NativePhases = []worker.Phase{
	{ID: "read-cache", Doing: "reading Golden Gate's libraries", Unit: "bytes"},
	{ID: "prepare", Doing: "working out where each library goes", Unit: "files"},
	{ID: "metadata", Doing: "collecting the libraries' Swift types", Unit: "items"},
	{ID: "patch-tables", Doing: "recording where libraries use each other", Unit: "tables"},
	{ID: "tables", Doing: "building the lookup tables", Unit: "tables"},
	{ID: "assemble", Doing: "putting the cache together", Unit: "bytes"},
	{ID: "swift-conformance", Doing: "rebuilding the Swift lookup tables", Unit: "images"},
	{ID: "program-inputs", Doing: "finding the programs on this system", Unit: "programs"},
	{ID: "cached-loaders", Doing: "preparing fast loading for the libraries", Unit: "bytes"},
	{ID: "programs", Doing: "preparing fast launch for each program", Unit: "programs"},
	{ID: "write-family", Doing: "writing the cache's files", Unit: "bytes"},
	{ID: "sidecars", Doing: "writing the cache's map", Unit: "images"},
	{ID: "verify", Doing: "taking each file's checksum", Unit: "bytes"},
}

// NativeStops are the words for the native worker's own stops.
var NativeStops = map[string]func(facts map[string]string) *work.Stop{
	"input-differs": func(f map[string]string) *work.Stop {
		why := f["reason"]
		if detail := f["detail"]; detail != "" {
			why = strings.TrimPrefix(why+": "+detail, ": ")
		} else if path := f["path"]; path != "" {
			why = strings.TrimPrefix(why+": "+path, ": ")
		}
		return &work.Stop{What: "the library cache cannot be rebuilt from these files", Why: why,
			Left: "the cache was not rebuilt and the system is as it was", Do: []string{again}}
	},
	"generator-failed": func(f map[string]string) *work.Stop {
		return &work.Stop{What: "the library cache could not be rebuilt", Why: strings.TrimSpace("program launch helper failed " + f["detail"]),
			Left: "the half-made cache was removed", Do: []string{again}}
	},
	"worker-failed": func(f map[string]string) *work.Stop {
		return &work.Stop{What: "the library cache could not be rebuilt", Why: f["worker"],
			Left: "the half-made cache was removed", Do: []string{again}}
	},
	"result-differs": func(f map[string]string) *work.Stop {
		return &work.Stop{What: "the rebuilt library cache is not the one this release expects", Why: "the file " + filepath.Base(f["file"]) + " differs",
			Left: "it is not used and the system is as it was", Do: []string{again}}
	},
}

const again = "Start again. If it happens again, send a report: it is a fault in hao."

// Native is the standalone C++ cache-rebuild worker at PATH with checksum SHA256. WANT pins the finished family files
// by name (relative to out) and may be nil when the caller checks them separately.
func Native(path, sha256 string, want map[string]string) worker.Worker {
	return worker.Worker{
		Path:       path,
		SHA256:     sha256,
		Phases:     NativePhases,
		Stops:      NativeStops,
		CheckShare: 0.02,
		Want:       maps.Clone(want),
	}
}
