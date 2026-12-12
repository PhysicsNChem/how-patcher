package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
)

// EmbedCryptex reads launcher metadata from payloadDir and embeds launchers into cryptexName at mountDir.
func EmbedCryptex(payloadDir, cryptexName, mountDir string) (embedded, already int, err error) {
	l, err := ReadLaunchers(payloadDir)
	if err != nil {
		return 0, 0, err
	}
	return l.Embed(cryptexName, mountDir)
}

// Producers returns the pure stamped B2 Producers for runtime stub embedding.
func Producers() []producer.Producer {
	return []producer.Producer{
		producer.NewFunc(producer.Spec{
			Name:         producer.OpRuntimeEmbed,
			Family:       "runtime",
			Package:      "producers/runtime/step",
			Pure:         true,
			Reads:        []string{"system", "recipe"},
			Writes:       []string{"system"},
			HookRecipes:  []string{"hao-runtime", "hao-runtime-fold-catalog"},
			StageRecipes: []string{"hao-runtime", "hao-runtime-fold-catalog"},
			ReadFromShare: map[string]string{
				"hao-runtime": "hao_runtime\n",
			},
		}, func(ctx context.Context, req producer.Request) (producer.Result, error) {
			if req.StageDir == "" {
				return producer.Result{}, errors.New("runtime.embed: private StageDir is required")
			}
			sysView, recView := req.Views["system"], req.Views["recipe"]
			if sysView == nil || sysView.Root() == nil || recView == nil || recView.Root() == nil {
				return producer.Result{}, errors.New("runtime.embed: read-only system and recipe views are required")
			}
			rs, ok := req.Settings.(producer.RuntimeEmbedSettings)
			if !ok || rs.Recipe == "" {
				return producer.Result{}, fmt.Errorf("runtime.embed: expected RuntimeEmbedSettings with Recipe, got %T", req.Settings)
			}
			payload := filepath.Join(recView.Root().Name(), "inputs", strings.ReplaceAll(rs.Recipe, "-", "_"))
			done, plan, err := StageEmbed(ctx, req.Report, sysView.Root().Name(), payload, req.StageDir)
			var lines []string
			if done.Line != "" {
				lines = append(lines, done.Line)
			}
			if err != nil {
				return producer.Result{Lines: lines}, err
			}
			seen := map[string]bool{}
			entries := make([]delta.Entry, 0, len(plan.Installs)+len(done.Modified)+len(done.Removed))
			addPath := func(p, reason string, verb delta.Verb) {
				p = strings.TrimPrefix(filepath.ToSlash(p), "/")
				if p == "" || seen[p] {
					return
				}
				seen[p] = true
				entries = append(entries, delta.Entry{Path: p, Verb: verb, Reason: reason})
			}
			for _, f := range plan.Installs {
				addPath(f.Path, "hao runtime payload file", "")
			}
			for _, p := range done.Modified {
				addPath(p, "hao runtime x86_64 launcher stub", "")
			}
			for _, p := range done.Removed {
				addPath(p, "stale AOT cache removed by hao runtime", delta.VerbRemoved)
			}
			return producer.Result{
				Lines:  lines,
				Output: plan,
				Delta:  &delta.Delta{Part: delta.PartSystem, Entries: entries},
			}, nil
		}),
	}
}
