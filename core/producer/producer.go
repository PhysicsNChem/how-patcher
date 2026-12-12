// Package producer defines hao's unified Producer interface, Helper wrapper,
// and Registry (Standard B2).
//
// Producers come in two forms:
//   - KindInProcess: a pure Go function registered under its operation name,
//     keyed by a build-time generated SHA-256 stamp of its Go package and
//     transitive imports.
//   - KindHelper: an external helper program run through internal/core/worker,
//     keyed by the SHA-256 of the helper's executable.
package producer

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
)

// Kind identifies whether a producer executes in-process or via an external worker helper.
type Kind string

const (
	KindInProcess Kind = "in-process"
	KindHelper    Kind = "helper"
)

// StageAsset declares a static data file copied into a staged recipe directory when building a kit.
type StageAsset struct {
	Src string // repo-relative source path
	Dst string // staged-recipe-relative destination path
}

// Spec declares a producer's identity, inputs, outputs and recipe bindings.
type Spec struct {
	Name    string // canonical operation name, e.g. "kernel.link"
	Family  string // producer family: "edit", "inputs", "kernel", "cryptex", "runtime", "efi", "metal", "caches"
	Kind    Kind   // KindInProcess or KindHelper
	Package string // repo-relative Go package path for build-time stamping (in-process)
	Pure    bool   // true when producer strictly accepts read-only Views + typed Settings + private StageDir and returns Artifacts/Delta only

	Reads  []string // declared view/input names
	Writes []string // declared output artifact/path/part names

	HookRecipes   []string                // assemble oclp-hook recipe names handled by this producer
	PostRecipes   []string                // assemble post recipe names handled by this producer
	StageRecipes  []string                // recipes requiring full kit staging
	BuildRecipes  []string                // recipes built from staged inputs
	ReadFromShare map[string]string       // recipe -> read-from-share.txt content
	StageAssets   map[string][]StageAsset // recipe -> extra repo data files to stage
	Rows          []string                // input manifest rows built by this producer
}

// Request is the uniform input passed to any Producer.Run invocation.
// Pure producers (Spec.Pure == true) receive ONLY Views, StageDir, Settings,
// and Report; Exec must be nil and Settings must carry no mutable
// mounted roots or target/model strings.
type Request struct {
	Operation string
	Views     map[string]artifact.View
	StageDir  string
	Settings  any
	Report    *work.Report
	Say       func(string)
	Exec      func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Result is the uniform output returned by any Producer.Run invocation.
type Result struct {
	Artifacts []artifact.Artifact
	Delta     *delta.Delta
	Lines     []string
	Output    any // typed transitional summary value when needed by callers
}

// Producer executes a single declared build operation.
type Producer interface {
	Spec() Spec
	Run(ctx context.Context, req Request) (Result, error)
}

// FuncProducer wraps an in-process Go function as a Producer.
type FuncProducer struct {
	spec Spec
	fn   func(ctx context.Context, req Request) (Result, error)
}

// NewFunc constructs an in-process Producer.
func NewFunc(spec Spec, fn func(ctx context.Context, req Request) (Result, error)) *FuncProducer {
	if spec.Kind == "" {
		spec.Kind = KindInProcess
	}
	return &FuncProducer{spec: spec, fn: fn}
}

func (p *FuncProducer) Spec() Spec { return p.spec }

func (p *FuncProducer) Run(ctx context.Context, req Request) (Result, error) {
	if p.fn == nil {
		return Result{}, fmt.Errorf("producer %q has nil runner", p.spec.Name)
	}
	if p.spec.Pure {
		if req.Exec != nil {
			return Result{}, fmt.Errorf("pure producer %q forbids unrestricted Exec callback", p.spec.Name)
		}
		if err := validatePureIsolation(p.spec.Name, req.Views, req.StageDir); err != nil {
			return Result{}, err
		}
	}
	if req.Operation == "" {
		req.Operation = p.spec.Name
	}
	return p.fn(ctx, req)
}

func validatePureIsolation(name string, views map[string]artifact.View, stageDir string) error {
	var stageAbs string
	if stageDir != "" {
		var err error
		stageAbs, err = filepath.Abs(stageDir)
		if err != nil {
			return fmt.Errorf("pure producer %q: resolve StageDir %q: %w", name, stageDir, err)
		}
		stageAbs = filepath.Clean(stageAbs)
	}
	for k, v := range views {
		if v == nil {
			return fmt.Errorf("pure producer %q: nil input view %q", name, k)
		}
		if stageAbs == "" || v.Root() == nil {
			continue
		}
		viewAbs, err := filepath.Abs(v.Root().Name())
		if err != nil {
			continue
		}
		viewAbs = filepath.Clean(viewAbs)
		if stageAbs == viewAbs ||
			strings.HasPrefix(stageAbs, viewAbs+string(filepath.Separator)) ||
			strings.HasPrefix(viewAbs, stageAbs+string(filepath.Separator)) {
			return fmt.Errorf("pure producer %q: StageDir %q overlaps read-only view %q (%q)", name, stageAbs, k, viewAbs)
		}
	}
	return nil
}

// HelperRequest is the Settings payload expected by a HelperProducer.
type HelperRequest struct {
	Worker  worker.Worker
	Payload any
	OutDir  string
}

// HelperProducer wraps an external helper binary executed via internal/core/worker.
type HelperProducer struct {
	spec Spec
}

// NewHelper constructs an external helper Producer.
func NewHelper(spec Spec) *HelperProducer {
	spec.Kind = KindHelper
	return &HelperProducer{spec: spec}
}

func (p *HelperProducer) Spec() Spec { return p.spec }

func (p *HelperProducer) Run(ctx context.Context, req Request) (Result, error) {
	hr, ok := req.Settings.(HelperRequest)
	if !ok {
		return Result{}, fmt.Errorf("helper producer %q expects HelperRequest settings, got %T", p.spec.Name, req.Settings)
	}
	outDir := hr.OutDir
	if outDir == "" {
		outDir = req.StageDir
	}
	wres, err := hr.Worker.Run(ctx, req.Report, hr.Payload, outDir)
	if err != nil {
		return Result{}, err
	}
	arts := make([]artifact.Artifact, 0, len(wres.Files))
	for _, f := range wres.Files {
		arts = append(arts, artifact.Artifact{
			Name:   f.Path,
			Kind:   artifact.ArtifactBlob,
			Scope:  artifact.ScopeFile,
			Digest: artifact.Digest(f.SHA256),
			Size:   f.Size,
			Path:   f.Path,
			Identity: artifact.Identity{
				Scope:        artifact.ScopeFile,
				Producer:     p.spec.Name,
				ProducerHash: artifact.Digest(hr.Worker.SHA256),
			},
		})
	}
	return Result{
		Artifacts: arts,
		Output:    wres,
	}, nil
}

// RunHelper executes an external worker helper through reg under op (when registered)
// or directly via a HelperProducer fallback (in standalone unit tests without wiring).
func RunHelper(ctx context.Context, reg *Registry, op string, rep *work.Report, w worker.Worker, payload any, outDir string) (*worker.Result, Result, error) {
	req := Request{
		Operation: op,
		Report:    rep,
		StageDir:  outDir,
		Settings: HelperRequest{
			Worker:  w,
			Payload: payload,
			OutDir:  outDir,
		},
	}
	var (
		res Result
		err error
	)
	if reg != nil {
		if _, ok := reg.Get(op); ok {
			res, err = reg.Run(ctx, op, req)
		} else {
			res, err = NewHelper(Spec{Name: op}).Run(ctx, req)
		}
	} else {
		res, err = NewHelper(Spec{Name: op}).Run(ctx, req)
	}
	if err != nil {
		return nil, Result{}, err
	}
	wres, _ := res.Output.(*worker.Result)
	return wres, res, nil
}
