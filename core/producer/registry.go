package producer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/lythka/hao/core/artifact"
)

// Registry holds all registered producers and their build-time identity stamps.
type Registry struct {
	mu            sync.RWMutex
	byName        map[string]Producer
	byHook        map[string]string
	byPost        map[string]string
	byRow         map[string]string
	stageRecipes  map[string]bool
	buildRecipes  map[string]bool
	readFromShare map[string]string
	stageAssets   map[string][]StageAsset
	stamps        map[string]artifact.Digest // operation name OR package path -> sha256
}

// NewRegistry creates an empty producer Registry.
func NewRegistry() *Registry {
	return &Registry{
		byName:        map[string]Producer{},
		byHook:        map[string]string{},
		byPost:        map[string]string{},
		byRow:         map[string]string{},
		stageRecipes:  map[string]bool{},
		buildRecipes:  map[string]bool{},
		readFromShare: map[string]string{},
		stageAssets:   map[string][]StageAsset{},
		stamps:        map[string]artifact.Digest{},
	}
}

var defaultRegistry = NewRegistry()

// Default returns the process-wide producer Registry populated by cmd wiring.
func Default() *Registry { return defaultRegistry }

// Register adds p to the registry. Replacing an existing registration with the same name is an error.
func (r *Registry) Register(p Producer) error {
	if p == nil {
		return fmt.Errorf("cannot register nil producer")
	}
	sp := p.Spec()
	if sp.Name == "" {
		return fmt.Errorf("producer missing Name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[sp.Name]; exists {
		return fmt.Errorf("producer %q already registered", sp.Name)
	}
	// Validate all dispatch keys before publishing any of them.
	for _, index := range []struct {
		kind   string
		keys   []string
		owners map[string]string
	}{
		{"hook", sp.HookRecipes, r.byHook},
		{"post", sp.PostRecipes, r.byPost},
		{"row", sp.Rows, r.byRow},
	} {
		for _, key := range index.keys {
			if owner, exists := index.owners[key]; exists {
				return fmt.Errorf("producer %q: %s %q already owned by %q", sp.Name, index.kind, key, owner)
			}
		}
	}
	r.byName[sp.Name] = p
	for _, h := range sp.HookRecipes {
		r.byHook[h] = sp.Name
	}
	for _, post := range sp.PostRecipes {
		r.byPost[post] = sp.Name
	}
	for _, row := range sp.Rows {
		r.byRow[row] = sp.Name
	}
	for _, sr := range sp.StageRecipes {
		r.stageRecipes[sr] = true
	}
	for _, br := range sp.BuildRecipes {
		r.buildRecipes[br] = true
	}
	for rec, txt := range sp.ReadFromShare {
		r.readFromShare[rec] = txt
	}
	for rec, assets := range sp.StageAssets {
		r.stageAssets[rec] = append(r.stageAssets[rec], assets...)
	}
	return nil
}

// MustRegister registers p or panics on duplicate/invalid registration.
func (r *Registry) MustRegister(p Producer) {
	if err := r.Register(p); err != nil {
		panic(err)
	}
}

// RegisterStageRecipes records data-only recipes without an assemble-time hook.
func (r *Registry) RegisterStageRecipes(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		r.stageRecipes[name] = true
	}
}

// SetStamps loads build-time generated SHA-256 identity stamps (keyed by package path or operation name).
func (r *Registry) SetStamps(stamps map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range stamps {
		r.stamps[k] = artifact.Digest(v)
	}
}

// Identity returns the build-time stamped SHA-256 identity for an in-process producer
// (looking up by operation name first, then by its declared Package path).
func (r *Registry) Identity(name string) (artifact.Digest, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if d, ok := r.stamps[name]; ok && d.Valid() {
		return d, true
	}
	if p, ok := r.byName[name]; ok {
		if d, ok := r.stamps[p.Spec().Package]; ok && d.Valid() {
			return d, true
		}
	}
	return "", false
}

// Get looks up a producer by canonical operation name.
func (r *Registry) Get(name string) (Producer, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.byName[name]
	return p, ok
}

// Run looks up and invokes the producer registered under name.
func (r *Registry) Run(ctx context.Context, name string, req Request) (Result, error) {
	p, ok := r.Get(name)
	if !ok {
		return Result{}, fmt.Errorf("producer %q is not registered", name)
	}
	req.Operation = name
	return p.Run(ctx, req)
}

// HasHook reports whether an assemble hook producer is registered for recipe.
func (r *Registry) HasHook(recipe string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byHook[recipe]
	return ok
}

// HookOp returns the registered producer operation name for an assemble hook recipe.
func (r *Registry) HookOp(recipe string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	op, ok := r.byHook[recipe]
	return op, ok
}

// HasPost reports whether an assemble post producer is registered for recipe.
func (r *Registry) HasPost(recipe string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byPost[recipe]
	return ok
}

// PostOp returns the registered producer operation name for an assemble post recipe.
func (r *Registry) PostOp(recipe string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	op, ok := r.byPost[recipe]
	return op, ok
}

// RowOp returns the registered producer operation name for an input row.
func (r *Registry) RowOp(row string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	op, ok := r.byRow[row]
	return op, ok
}

// NeedsStage reports whether recipe requires full staging in the kit.
func (r *Registry) NeedsStage(recipe string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.stageRecipes[recipe]
}

// IsBuildRecipe reports whether recipe is a build-time recipe in the kit.
func (r *Registry) IsBuildRecipe(recipe string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.buildRecipes[recipe]
}

// ReadFromShare returns the read-from-share.txt content for recipe, if any.
func (r *Registry) ReadFromShare(recipe string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.readFromShare[recipe]
	return v, ok
}

// StageAssets returns the extra repo data files to stage for recipe.
func (r *Registry) StageAssets(recipe string) []StageAsset {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]StageAsset(nil), r.stageAssets[recipe]...)
}

// All returns specs of all registered producers sorted by Name.
func (r *Registry) All() []Spec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := slices.Sorted(maps.Keys(r.byName))
	out := make([]Spec, 0, len(names))
	for _, n := range names {
		out = append(out, r.byName[n].Spec())
	}
	return out
}
