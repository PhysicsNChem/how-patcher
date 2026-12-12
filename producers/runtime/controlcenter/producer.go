package controlcenter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
)

// Producer returns the pure stamped B2 Producer for Control Center guards.
// It reads solely from read-only system and pristine views, writes staged outputs
// into its private StageDir, and returns Artifacts and a Delta for disk to apply.
func Producer() producer.Producer {
	return producer.NewFunc(producer.Spec{
		Name:        producer.OpControlCenterGuards,
		Family:      "runtime",
		Package:     "producers/runtime/controlcenter",
		Pure:        true,
		Reads:       []string{"system", "pristine", "recipe"},
		Writes:      []string{"system"},
		HookRecipes: []string{"golden-gate-control-center-guards"},
	}, func(ctx context.Context, req producer.Request) (producer.Result, error) {
		if req.StageDir == "" {
			return producer.Result{}, errors.New("controlcenter.guards: private StageDir is required")
		}
		sysView, pristView := req.Views["system"], req.Views["pristine"]
		if sysView == nil || pristView == nil {
			return producer.Result{}, errors.New("controlcenter.guards: read-only system and pristine views are required")
		}
		readPlain := func(v artifact.View, name string) ([]byte, os.FileInfo, error) {
			st, err := v.Stat(name)
			if err != nil || !st.Mode().IsRegular() {
				return nil, nil, fmt.Errorf("cc-guards: %s is missing or a link; nothing written", name)
			}
			b, err := v.ReadFile(name)
			return b, st, err
		}
		target, targetSt, err := readPlain(sysView, Path)
		if err != nil {
			return producer.Result{}, stopped(err.Error(), err)
		}
		info, _, err := readPlain(sysView, Contents+"/Info.plist")
		if err != nil {
			return producer.Result{}, stopped(err.Error(), err)
		}
		seal, _, err := readPlain(sysView, Contents+"/_CodeSignature/CodeResources")
		if err != nil {
			return producer.Result{}, stopped(err.Error(), err)
		}
		apple, err := pristView.ReadFile(Path)
		if err != nil {
			return producer.Result{}, stopped("Apple's original Control Center cannot be read", err)
		}
		workDir, err := os.MkdirTemp(req.StageDir, ".cc-work-*")
		if err != nil {
			return producer.Result{}, err
		}
		defer os.RemoveAll(workDir)
		sp := DefaultSpec()
		if recView := req.Views["recipe"]; recView != nil {
			if raw, rerr := recView.ReadFile("guards.json"); rerr == nil {
				parsed, perr := ParseSpec(raw)
				if perr != nil {
					return producer.Result{}, stopped(perr.Error(), perr)
				}
				sp = parsed
			}
		}
		out, facts, err := MakeWithSpec(ctx, target, apple, info, seal, workDir, sp)
		if err != nil {
			var refused Refused
			if !errors.As(err, &refused) {
				return producer.Result{}, err
			}
			if alreadyWithSpec(target, apple, sp) {
				return producer.Result{Lines: []string{fmt.Sprintf("cc-guards: %s already has the guards (%s); nothing written", Path, refused)}}, nil
			}
			return producer.Result{}, stopped(fmt.Sprintf("cc-guards: refused: %s; nothing written", refused), err)
		}
		stageFile := func(rel string, data []byte, mode os.FileMode) error {
			dst := filepath.Join(req.StageDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dst, data, mode)
		}
		binMode := targetSt.Mode()
		if binMode.Perm() == 0 {
			binMode = 0o755
		}
		recBytes := facts.JSON()
		if err := stageFile(Path, out, binMode.Perm()); err != nil {
			return producer.Result{}, err
		}
		if err := stageFile(Record, recBytes, 0o644); err != nil {
			return producer.Result{}, err
		}
		outDig := artifact.DigestBytes(out)
		recDig := artifact.DigestBytes(recBytes)
		d := &delta.Delta{
			Schema: delta.SchemaVersion,
			Part:   delta.PartSystem,
			Entries: []delta.Entry{
				{
					Path:        Path,
					Verb:        delta.VerbModified,
					Kind:        delta.KindFile,
					Patch:       "golden-gate-control-center-guards",
					Status:      delta.StatusTested,
					Reason:      "Control Center x86_64/arm64e guard stub",
					StockSHA256: work.SHA256(target),
					SHA256:      string(outDig),
					Size:        int64(len(out)),
					Mode:        delta.PermissionMode(binMode),
					Ops:         []string{"controlcenter.guards"},
				},
				{
					Path:   Record,
					Verb:   delta.VerbAdded,
					Kind:   delta.KindFile,
					Patch:  "golden-gate-control-center-guards",
					Status: delta.StatusTested,
					Reason: "Control Center guards installation record",
					SHA256: string(recDig),
					Size:   int64(len(recBytes)),
					Mode:   "0644",
				},
			},
		}
		d.Canonicalize()
		return producer.Result{
			Artifacts: []artifact.Artifact{
				{Name: Path, Kind: artifact.ArtifactBlob, Scope: artifact.ScopeFile, Digest: outDig, Size: int64(len(out)), Path: Path},
				{Name: Record, Kind: artifact.ArtifactBlob, Scope: artifact.ScopeFile, Digest: recDig, Size: int64(len(recBytes)), Path: Record},
			},
			Delta: d,
			Lines: facts.Lines(),
		}, nil
	})
}
