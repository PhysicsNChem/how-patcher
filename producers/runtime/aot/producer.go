package aot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
)

// Producers returns the pure stamped B2 Producers for AOT cache inspection and installation.
func Producers() []producer.Producer {
	return []producer.Producer{
		producer.NewFunc(producer.Spec{
			Name:    producer.OpAOTLook,
			Family:  "runtime",
			Package: "producers/runtime/aot",
			Pure:    true,
			Reads:   []string{"system"},
		}, func(ctx context.Context, req producer.Request) (producer.Result, error) {
			sysView := req.Views["system"]
			if sysView == nil || sysView.Root() == nil {
				return producer.Result{}, errors.New("aot.look: read-only system view is required")
			}
			var opts LookOptions
			if ls, ok := req.Settings.(producer.AOTLookSettings); ok {
				opts = LookOptions{List: ls.ListPath, Dir: ls.Dir, CPU: ls.CPU}
			}
			s, err := LookWithOptions(ctx, req.Report, sysView.Root(), opts)
			if err != nil {
				return producer.Result{}, err
			}
			conv := func(in []Program) []producer.AOTProgram {
				out := make([]producer.AOTProgram, len(in))
				for i, p := range in {
					out[i] = producer.AOTProgram{Path: p.Path, UUID: p.UUID, Why: p.Why, Raw: p}
				}
				return out
			}
			return producer.Result{
				Output: producer.AOTLookResult{
					Line:    s.Line(),
					Stale:   conv(s.Stale),
					Missing: conv(s.Missing),
				},
			}, nil
		}),
		producer.NewFunc(producer.Spec{
			Name:    producer.OpAOTInstall,
			Family:  "runtime",
			Package: "producers/runtime/aot",
			Pure:    true,
			Reads:   []string{"scratch"},
			Writes:  []string{"system"},
		}, func(_ context.Context, req producer.Request) (producer.Result, error) {
			if req.StageDir == "" {
				return producer.Result{}, errors.New("aot.install: private StageDir is required")
			}
			scratchView := req.Views["scratch"]
			if scratchView == nil {
				return producer.Result{}, errors.New("aot.install: read-only scratch view is required")
			}
			ir, ok := req.Settings.(producer.AOTInstallSettings)
			if !ok {
				return producer.Result{}, fmt.Errorf("aot.install: expected AOTInstallSettings, got %T", req.Settings)
			}
			cacheDir := ir.Dir
			if cacheDir == "" {
				cacheDir = Dir
			}
			var arts []artifact.Artifact
			var entries []delta.Entry
			for _, p := range ir.Programs {
				uuid := p.UUID
				if raw, ok := p.Raw.(Program); ok && uuid == "" {
					uuid = raw.UUID
				}
				name := uuid + ".aot"
				data, err := scratchView.ReadFile(name)
				if err != nil {
					return producer.Result{}, fmt.Errorf("%s: the generator wrote no %s: %w", p.Path, name, err)
				}
				mode := os.FileMode(0o644)
				if st, serr := scratchView.Stat(name); serr == nil {
					mode = st.Mode().Perm() & 0o755
				}
				rel := path.Join(cacheDir, name)
				dst := filepath.Join(req.StageDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return producer.Result{}, err
				}
				if err := os.WriteFile(dst, data, mode); err != nil {
					return producer.Result{}, err
				}
				dig := artifact.DigestBytes(data)
				arts = append(arts, artifact.Artifact{
					Name:   rel,
					Kind:   artifact.ArtifactBlob,
					Scope:  artifact.ScopeFile,
					Digest: dig,
					Size:   int64(len(data)),
					Path:   rel,
				})
				entries = append(entries, delta.Entry{
					Path:   rel,
					Verb:   delta.VerbReplaced,
					Kind:   delta.KindFile,
					Patch:  "aot-caches",
					Status: delta.StatusTested,
					Reason: "refreshed x86_64 AOT translation cache",
					SHA256: string(dig),
					Size:   int64(len(data)),
					Mode:   fmt.Sprintf("%04o", mode),
				})
				for _, old := range []string{uuid + ".aot9", uuid + ".aot9.sha256"} {
					entries = append(entries, delta.Entry{
						Path:   path.Join(cacheDir, old),
						Verb:   delta.VerbRemoved,
						Kind:   delta.KindFile,
						Patch:  "aot-caches",
						Status: delta.StatusTested,
						Reason: "remove superseded AOT mapped-code sidecar",
					})
				}
			}
			d := &delta.Delta{Schema: delta.SchemaVersion, Part: delta.PartSystem, Entries: entries}
			d.Canonicalize()
			return producer.Result{Artifacts: arts, Delta: d}, nil
		}),
	}
}
