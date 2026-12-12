// Package workerlib implements the server side of the hao external worker
// contract (core/worker, protocol v1 on fd 3) for Go external helpers.
//
// A helper calls Begin(name, build) to emit its hello and parse the single-line
// JSON request from stdin (strictly checking "out" and rejecting unknown fields
// when the caller invokes Check). A background goroutine watches stdin for EOF
// so Stopping() becomes true and Context() is cancelled when the host stops the
// worker.
package workerlib

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	ExitOK   = 0
	ExitStop = 1
)

// Phase declares one phase of the worker's plan.
type Phase struct {
	ID     string  `json:"id"`
	Unit   string  `json:"unit,omitempty"`
	Total  int64   `json:"total,omitempty"`
	Weight float64 `json:"weight"`
}

type fileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Session holds the state of one worker invocation.
type Session struct {
	out    string
	raw    map[string]json.RawMessage
	seen   map[string]bool
	reqErr *stopPayload

	mu       sync.Mutex
	fd3      *os.File
	ended    bool
	phases   []Phase
	curPhase int
	curDone  int64
	curTotal int64
	curItem  string
	lastAt   time.Time
	dirtyAt  bool
	files    []fileEntry
	counts   map[string]int64

	stopping atomic.Bool
	ctx      context.Context
	cancel   context.CancelFunc
}

type stopPayload struct {
	Code  string            `json:"code"`
	Facts map[string]string `json:"facts"`
}

// Begin emits the v1 hello message on fd 3, reads one JSON request object from
// stdin, validates "out", and starts watching stdin for cancellation EOF.
// On a protocol/request error, Begin emits the "bad-request" stop message and
// returns nil.
func Begin(workerName, build string) *Session {
	fd3 := os.NewFile(3, "hao-worker-fd3")
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		fd3:      fd3,
		seen:     map[string]bool{"out": true},
		curPhase: -1,
		counts:   map[string]int64{},
		ctx:      ctx,
		cancel:   cancel,
	}
	s.emit(map[string]any{
		"hao":    1,
		"worker": workerName,
		"build":  build,
	})

	reader := bufio.NewReaderSize(os.Stdin, 1<<20)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		if errors.Is(err, io.EOF) {
			s.Stop("stopped")
			return nil
		}
		s.Stop("bad-request", "problem", "cannot read request")
		return nil
	}
	line = bytes.TrimSpace(line)
	// Start watching stdin for EOF (host cancellation) immediately after the request line.
	go func() {
		var buf [64]byte
		for {
			_, rerr := reader.Read(buf[:])
			if rerr != nil {
				s.stopping.Store(true)
				s.cancel()
				return
			}
		}
	}()

	var obj map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		s.Stop("bad-request", "problem", "request is not a JSON object")
		return nil
	}
	if _, err := dec.Token(); err != io.EOF {
		s.Stop("bad-request", "problem", "trailing data after request object")
		return nil
	}
	s.raw = obj

	rawOut, ok := obj["out"]
	if !ok {
		s.Stop("bad-request", "field", "out", "problem", "required")
		return nil
	}
	var outDir string
	if err := json.Unmarshal(rawOut, &outDir); err != nil || outDir == "" || !filepath.IsAbs(outDir) {
		s.Stop("bad-request", "field", "out", "problem", "must be an absolute path")
		return nil
	}
	s.out = filepath.Clean(outDir)
	return s
}

// Out returns the cleaned absolute output directory from the request.
func (s *Session) Out() string { return s.out }

// Context returns a context that is cancelled when stdin closes.
func (s *Session) Context() context.Context { return s.ctx }

// Stopping reports whether the host closed stdin to cancel the worker.
func (s *Session) Stopping() bool { return s.stopping.Load() }

func (s *Session) failReq(field, problem string) {
	if s.reqErr == nil {
		facts := map[string]string{"problem": problem}
		if field != "" {
			facts["field"] = field
		}
		s.reqErr = &stopPayload{Code: "bad-request", Facts: facts}
	}
}

// ReqString reads a required non-empty string field.
func (s *Session) ReqString(field string) string {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		s.failReq(field, "required")
		return ""
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		s.failReq(field, "must be a string")
		return ""
	}
	if v == "" {
		s.failReq(field, "must not be empty")
		return ""
	}
	return v
}

// ReqStringOr reads an optional string field, returning def when absent.
func (s *Session) ReqStringOr(field, def string) string {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		return def
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		s.failReq(field, "must be a string")
		return def
	}
	return v
}

// ReqIntOr reads an optional integer field, returning def when absent.
func (s *Session) ReqIntOr(field string, def int64) int64 {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		return def
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		s.failReq(field, "must be an integer")
		return def
	}
	return v
}

// ReqBoolOr reads an optional boolean field, returning def when absent.
func (s *Session) ReqBoolOr(field string, def bool) bool {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		return def
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		s.failReq(field, "must be a boolean")
		return def
	}
	return v
}

// ReqStringsOr reads an optional string array field, returning nil when absent.
func (s *Session) ReqStringsOr(field string) []string {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		return nil
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		s.failReq(field, "must be a list of strings")
		return nil
	}
	return v
}

// ReqJSON reads an optional arbitrary JSON field into dst.
func (s *Session) ReqJSON(field string, dst any) bool {
	s.seen[field] = true
	raw, ok := s.raw[field]
	if !ok {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		s.failReq(field, err.Error())
		return false
	}
	return true
}

// Check verifies no request field failed validation and no unknown field was
// sent. On failure it emits "bad-request" and returns false.
func (s *Session) Check() bool {
	if s.reqErr == nil {
		var unknown []string
		for k := range s.raw {
			if !s.seen[k] {
				unknown = append(unknown, k)
			}
		}
		sort.Strings(unknown)
		if len(unknown) > 0 {
			s.failReq(unknown[0], "unknown field")
		}
	}
	if s.reqErr != nil {
		s.emitStop(s.reqErr.Code, s.reqErr.Facts)
		return false
	}
	return true
}

// ProbeWritable verifies that Out() is writable before work begins. If not, it
// emits "cannot-write" or "no-space" and returns false.
func (s *Session) ProbeWritable() bool {
	p := filepath.Join(s.out, fmt.Sprintf(".hao-probe-%d", os.Getpid()))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		s.StopIO(s.out, err)
		return false
	}
	_ = f.Close()
	_ = os.Remove(p)
	return true
}

// Plan emits the plan message. Total < 0 omits the total field (unknown until
// reported in Phase/SetTotal).
func (s *Session) Plan(phases ...Phase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phases = append([]Phase(nil), phases...)
	wire := make([]map[string]any, 0, len(phases))
	for _, p := range phases {
		m := map[string]any{"id": p.ID, "weight": p.Weight}
		if p.Unit != "" {
			m["unit"] = p.Unit
			if p.Total >= 0 {
				m["total"] = p.Total
			}
		}
		wire = append(wire, m)
	}
	s.emitLocked(map[string]any{"plan": wire})
}

// Phase enters the next phase in the plan, flushing the prior phase if needed.
func (s *Session) Phase(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.curPhase >= 0 && s.dirtyAt {
		s.flushAtLocked(false)
	}
	next := s.curPhase + 1
	if next >= len(s.phases) || s.phases[next].ID != id {
		return
	}
	s.curPhase = next
	s.curDone = 0
	s.curTotal = s.phases[next].Total
	s.curItem = ""
	s.dirtyAt = false
	s.lastAt = time.Now()
	m := map[string]any{"at": id}
	if s.phases[next].Unit != "" {
		m["done"] = int64(0)
	}
	s.emitLocked(m)
}

// SetTotal sets the total for the current phase (when the plan omitted it).
func (s *Session) SetTotal(total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.curPhase < 0 || s.phases[s.curPhase].Unit == "" {
		return
	}
	s.curTotal = total
	s.emitLocked(map[string]any{
		"at":    s.phases[s.curPhase].ID,
		"done":  s.curDone,
		"total": total,
	})
	s.lastAt = time.Now()
	s.dirtyAt = false
}

// Item sets the current item description for progress updates.
func (s *Session) Item(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(name) > 256 {
		name = name[:256]
	}
	s.curItem = name
}

// Add increments the current phase's done count, throttling wire updates to at
// most 10 Hz while always flushing when done reaches total.
func (s *Session) Add(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.curPhase < 0 || s.phases[s.curPhase].Unit == "" {
		return
	}
	s.curDone += n
	s.dirtyAt = true
	now := time.Now()
	if (s.curTotal >= 0 && s.curDone >= s.curTotal) || now.Sub(s.lastAt) >= 100*time.Millisecond {
		s.flushAtLocked(true)
		s.lastAt = now
	}
}

func (s *Session) flushAtLocked(withItem bool) {
	if s.curPhase < 0 {
		return
	}
	m := map[string]any{"at": s.phases[s.curPhase].ID}
	if s.phases[s.curPhase].Unit != "" {
		m["done"] = s.curDone
	}
	if withItem && s.curItem != "" {
		m["item"] = s.curItem
	}
	s.emitLocked(m)
	s.dirtyAt = false
}

// File records one output file written under Out() by computing its size and
// SHA-256 digest. rel must be a clean slash-separated relative path below Out().
func (s *Session) File(rel string) error {
	cleanRel := filepath.ToSlash(filepath.Clean(rel))
	if cleanRel == "." || cleanRel == "" || strings.HasPrefix(cleanRel, "/") || strings.HasPrefix(cleanRel, "..") {
		return fmt.Errorf("invalid output relative path %q", rel)
	}
	full := filepath.Join(s.out, filepath.FromSlash(cleanRel))
	f, err := os.Open(full)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.files = append(s.files, fileEntry{
		Path:   cleanRel,
		Size:   n,
		SHA256: hex.EncodeToString(h.Sum(nil)),
	})
	s.mu.Unlock()
	return nil
}

// Count records one named whole-number count for the final result message.
func (s *Session) Count(name string, n int64) {
	s.mu.Lock()
	if n < 0 {
		n = 0
	}
	s.counts[name] = n
	s.mu.Unlock()
}

// Done flushes any pending progress, emits the terminal result message, and
// returns ExitOK.
func (s *Session) Done() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return ExitOK
	}
	if s.curPhase >= 0 && s.dirtyAt {
		s.flushAtLocked(false)
	}
	files := s.files
	if files == nil {
		files = []fileEntry{}
	}
	s.emitLocked(map[string]any{
		"result": map[string]any{
			"files":  files,
			"counts": s.counts,
		},
	})
	s.ended = true
	return ExitOK
}

// Stop emits a terminal stop message with optional key/value fact pairs and
// returns ExitStop.
func (s *Session) Stop(code string, kv ...string) int {
	facts := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i] != "" {
			facts[kv[i]] = kv[i+1]
		}
	}
	s.emitStop(code, facts)
	return ExitStop
}

// StopIO maps an OS I/O error to "no-space" or "cannot-write" and emits stop.
func (s *Session) StopIO(path string, err error) int {
	code := "cannot-write"
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		code = "no-space"
	}
	return s.Stop(code, "path", path, "error", err.Error())
}

func (s *Session) emitStop(code string, facts map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if facts == nil {
		facts = map[string]string{}
	}
	s.emitLocked(map[string]any{
		"stop": stopPayload{Code: code, Facts: facts},
	})
	s.ended = true
}

func (s *Session) emit(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitLocked(v)
}

func (s *Session) emitLocked(v any) {
	if s.fd3 == nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = s.fd3.Write(b)
}
