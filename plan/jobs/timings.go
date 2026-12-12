package jobs

import (
	"encoding/json"
	"github.com/lythka/hao/core/work"
	"math"
	"os"
	"path/filepath"
	"sync"
)

const timingsSchema = 1

// Timings stores exponentially-smoothed observed wall-clock durations (in seconds) per StepID / substep,
// persisted in build-timings.json so Plan step weights, ETAs, and LRPF scheduler priorities converge to
// real machine performance.
type Timings struct {
	Schema int                `json:"schema"`
	Steps  map[string]float64 `json:"steps"`
}

// LoadTimings reads PATH if present; missing or malformed files yield an empty Timings (never fatal).
func LoadTimings(path string) *Timings {
	t := &Timings{Schema: timingsSchema, Steps: map[string]float64{}}
	if path == "" {
		return t
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	var loaded Timings
	if err := json.Unmarshal(raw, &loaded); err != nil || loaded.Schema != timingsSchema || loaded.Steps == nil {
		return t
	}
	for k, v := range loaded.Steps {
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			t.Steps[k] = v
		}
	}
	return t
}

// ApplyToPlan updates each step's Weight (in minutes, matching Step.Weight) from recorded timings.
func (t *Timings) ApplyToPlan(p *work.Plan) {
	if t == nil || p == nil || len(t.Steps) == 0 {
		return
	}
	for i := range p.Steps {
		if sec, ok := t.Steps[string(p.Steps[i].ID)]; ok && sec > 0 {
			p.Steps[i].Weight = math.Round((sec/60.0)*1000) / 1000
		}
	}
}

// Save atomically persists T to PATH.
func (t *Timings) Save(path string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out := Timings{Schema: timingsSchema, Steps: map[string]float64{}}
	for k, v := range t.Steps {
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			out.Steps[k] = math.Round(v*1000) / 1000
		}
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".build-timings-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// NewTimingKeeper returns a Keeper that records completed StepEnd / SpanEnd durations and merges them
// into build-timings.json (using a 0.5 exponential moving average) when the job closes.
func NewTimingKeeper(path string) Keeper {
	return &timingKeeper{path: path, observed: map[string]float64{}}
}

type timingKeeper struct {
	path     string
	mu       sync.Mutex
	observed map[string]float64
}

func (k *timingKeeper) Event(ev work.Event) {
	var id string
	var sec float64
	switch e := ev.(type) {
	case work.End:
		if e.State == work.Done && e.Metrics != nil && e.Metrics.WallSec > 0 {
			id, sec = string(e.Step), e.Metrics.WallSec
		}
	case work.Span:
		if e.State == work.Done && e.Substep != "" && e.Metrics != nil && e.Metrics.WallSec > 0 {
			id, sec = e.Substep, e.Metrics.WallSec
		}
	}
	if id == "" || sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return
	}
	k.mu.Lock()
	k.observed[id] = sec
	k.mu.Unlock()
}

func (k *timingKeeper) Close() error {
	k.mu.Lock()
	obs := k.observed
	k.observed = nil
	k.mu.Unlock()
	if k.path == "" || len(obs) == 0 {
		return nil
	}
	t := LoadTimings(k.path)
	for id, sec := range obs {
		if prev, ok := t.Steps[id]; ok && prev > 0 {
			t.Steps[id] = 0.5*prev + 0.5*sec
		} else {
			t.Steps[id] = sec
		}
	}
	return t.Save(k.path)
}
