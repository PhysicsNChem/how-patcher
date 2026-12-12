package ci_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/core/worker/workertest"
)

// conformanceSubject is a worker binary to validate against the worker protocol contract.
type conformanceSubject struct {
	Path    string
	Args    []string
	Request map[string]any
	Grace   time.Duration
	Limit   time.Duration
}

// conformanceFinding is one way a worker broke the protocol contract.
type conformanceFinding struct {
	Check   string
	Problem string
}

func (f conformanceFinding) String() string { return f.Check + ": " + f.Problem }

type conformanceCheck struct {
	s        conformanceSubject
	dir      string
	sha      string
	phases   []worker.Phase
	findings []conformanceFinding
	n        int
}

func (c *conformanceCheck) found(name, format string, a ...any) {
	c.findings = append(c.findings, conformanceFinding{name, fmt.Sprintf(format, a...)})
}

type conformanceRan struct {
	res   *worker.Result
	err   error
	trace *worker.Trace
	out   string
}

func (r conformanceRan) last() worker.Message {
	if len(r.trace.Lines) == 0 {
		return nil
	}
	m, _ := worker.Parse([]byte(r.trace.Lines[len(r.trace.Lines)-1]))
	return m
}

func conformanceWhy(err error) string {
	var f *worker.Fault
	var s *worker.Stopped
	switch {
	case errors.As(err, &f):
		return "it broke the contract (" + f.Rule + "): " + f.Detail
	case errors.As(err, &s):
		return fmt.Sprintf("it stopped with %q %v", s.Code, s.Facts)
	case err == nil:
		return "it gave a result"
	}
	return err.Error()
}

const conformanceCanary = "beside the folder"

var (
	errConformanceStopped = errors.New("the test stopped the worker")
	errConformanceLimit   = errors.New("it gave no end in the time the test allows a run")
)

func (c *conformanceCheck) run(ctx context.Context, name string, request any, stop func(line string) bool, mode os.FileMode) conformanceRan {
	c.n++
	parent := filepath.Join(c.dir, fmt.Sprintf("%02d", c.n))
	r := conformanceRan{trace: &worker.Trace{}, out: filepath.Join(parent, "out")}
	if err := errors.Join(os.MkdirAll(r.out, 0o755), os.WriteFile(filepath.Join(parent, "canary"), []byte(conformanceCanary), 0o644), os.Chmod(r.out, mode)); err != nil {
		c.found(name, "the test could not make its folders: %v", err)
		r.err = err
		return r
	}
	defer os.Chmod(r.out, 0o755)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := time.AfterFunc(cmp.Or(c.s.Limit, time.Hour), func() { cancel(errConformanceLimit) })
	defer limit.Stop()
	if stop != nil {
		r.trace.Each = func(line string) {
			if stop(line) {
				cancel(errConformanceStopped)
			}
		}
	}
	w := worker.Worker{Path: c.s.Path, SHA256: c.sha, Args: c.s.Args, Phases: c.phases, Grace: c.s.Grace, Trace: r.trace}
	_, r.err = workertest.Step(ctx, func(ctx context.Context, rep *work.Report) (err error) {
		r.res, err = w.Run(ctx, rep, request, r.out)
		return err
	})
	beside, _ := os.ReadDir(parent)
	var names []string
	for _, e := range beside {
		names = append(names, e.Name())
	}
	if text, _ := os.ReadFile(filepath.Join(parent, "canary")); string(text) != conformanceCanary || !slices.Equal(names, []string{"canary", "out"}) {
		c.found(name, "it wrote beside its folder: the folder above holds %v", names)
	}
	return r
}

func (c *conformanceCheck) request(more map[string]any) map[string]any {
	r := maps.Clone(c.s.Request)
	if r == nil {
		r = map[string]any{}
	}
	maps.Copy(r, more)
	return r
}

// checkWorkerConformance runs every case of the worker protocol contract on s in new folders below dir.
func checkWorkerConformance(ctx context.Context, s conformanceSubject, dir string) []conformanceFinding {
	c := &conformanceCheck{s: s, dir: dir}
	if _, err := os.ReadFile(s.Path); err != nil {
		return []conformanceFinding{{"run", err.Error()}}
	}
	c.sha = workertest.SHA256(s.Path)

	first := c.run(ctx, "plan", c.request(nil), nil, 0o755)
	var f *worker.Fault
	if !errors.As(first.err, &f) || f.Rule != "words" || len(first.trace.Lines) < 2 {
		c.found("plan", "no hello and plan came: %s", conformanceWhy(first.err))
		return c.findings
	}
	plan, _ := worker.Parse([]byte(first.trace.Lines[1]))
	for _, p := range plan.(worker.Plan) {
		c.phases = append(c.phases, worker.Phase{ID: p.ID, Doing: p.ID, Unit: p.Unit})
	}

	whole := c.run(ctx, "run", c.request(nil), nil, 0o755)
	if whole.err != nil {
		c.found("run", "%s", conformanceWhy(whole.err))
		return c.findings
	}
	again := c.run(ctx, "same again", c.request(nil), nil, 0o755)
	if again.err != nil {
		c.found("same again", "%s", conformanceWhy(again.err))
	} else if !reflect.DeepEqual(whole.res, again.res) {
		c.found("same again", "the same request gave other files or counts: %+v, then %+v", whole.res, again.res)
	}

	stopped := func(name string, r conformanceRan) {
		switch end := r.last().(type) {
		case *worker.Result:
		case *worker.Stopped:
			if end.Code != "stopped" {
				c.found(name, "its input closed and it stopped with %q, not \"stopped\"", end.Code)
			}
		default:
			c.found(name, "its input closed and it gave no end")
		}
		switch {
		case r.trace.Fault != nil:
			c.found(name, "it broke the contract (%s): %s", r.trace.Fault.Rule, r.trace.Fault.Detail)
		case r.trace.Killed:
			c.found(name, "it did not end in its time after its input closed, and was killed")
		case !errors.Is(r.err, errConformanceStopped) && r.err != nil:
			c.found(name, "%s", conformanceWhy(r.err))
		}
	}
	for _, p := range c.phases {
		name := "stop in " + p.ID
		stopped(name, c.run(ctx, name, c.request(nil), func(line string) bool { return strings.HasPrefix(line, `{"at":"`+p.ID+`"`) }, 0o755))
	}
	stopped("input closed", c.run(ctx, "input closed", c.request(nil), func(string) bool { return true }, 0o755))

	refused := func(name string, r conformanceRan, field string) {
		var s *worker.Stopped
		switch {
		case !errors.As(r.err, &s) || s.Code != "bad-request":
			c.found(name, "it was to stop with \"bad-request\": %s", conformanceWhy(r.err))
		case field != "" && s.Facts["field"] != field:
			c.found(name, "its \"bad-request\" names the field %q, not %q", s.Facts["field"], field)
		}
		if left, _ := os.ReadDir(r.out); len(left) != 0 {
			c.found(name, "it refused the request and left %d files", len(left))
		}
	}
	refused("wrong request: not JSON", c.run(ctx, "wrong request: not JSON", worker.Raw("this is no request"), nil, 0o755), "")
	refused("wrong request: no folder", c.run(ctx, "wrong request: no folder", worker.Raw("{}"), nil, 0o755), "out")
	const unknown = "a-field-no-worker-knows"
	refused("wrong request: unknown field", c.run(ctx, "wrong request: unknown field", c.request(map[string]any{unknown: 1}), nil, 0o755), unknown)

	if os.Geteuid() != 0 {
		r := c.run(ctx, "cannot write", c.request(nil), nil, 0o555)
		var s *worker.Stopped
		if !errors.As(r.err, &s) || s.Code != "cannot-write" && s.Code != "no-space" {
			c.found("cannot write", "it was to stop with \"cannot-write\": %s", conformanceWhy(r.err))
		}
	}
	return c.findings
}

var (
	givenWorker        = flag.String("worker", "", "the worker to check: its path")
	givenWorkerRequest = flag.String("request", "", "a file with a request the worker can do, without \"out\"")
	givenWorkerArgs    = flag.String("worker-args", "", "arguments, for a worker that is still a script")
)

var conformanceBuilt struct {
	once sync.Once
	dir  string
	err  error
}

func conformancePrograms(t *testing.T) string {
	t.Helper()
	conformanceBuilt.once.Do(func() { conformanceBuilt.dir, conformanceBuilt.err = workertest.Programs() })
	if conformanceBuilt.err != nil {
		t.Fatalf("the test worker cannot be built (it needs python3.14 and Xcode's clang): %v", conformanceBuilt.err)
	}
	return conformanceBuilt.dir
}

func TestMain(m *testing.M) {
	flag.Parse()
	code := m.Run()
	if conformanceBuilt.dir != "" {
		os.RemoveAll(conformanceBuilt.dir)
	}
	os.Exit(code)
}

func TestGivenWorkerConforms(t *testing.T) {
	if *givenWorker == "" {
		t.Skip("no -worker")
	}
	s := conformanceSubject{Path: *givenWorker, Args: strings.Fields(*givenWorkerArgs)}
	text, err := os.ReadFile(*givenWorkerRequest)
	if err == nil {
		err = json.Unmarshal(text, &s.Request)
	}
	if err != nil {
		t.Fatalf("-request: %v", err)
	}
	for _, f := range checkWorkerConformance(context.Background(), s, t.TempDir()) {
		t.Error(f)
	}
}

func TestTheTestWorkerConforms(t *testing.T) {
	for _, arch := range workertest.Archs() {
		t.Run(arch, func(t *testing.T) {
			s := conformanceSubject{Path: filepath.Join(conformancePrograms(t), arch, "hao-test-worker"), Request: map[string]any{"files": 6, "size": 50000, "seed": 4, "threads": 4}}
			for _, f := range checkWorkerConformance(context.Background(), s, t.TempDir()) {
				t.Error(f)
			}
		})
	}
}

func TestEveryBrokenWorkerIsCaught(t *testing.T) {
	for how, want := range map[string]string{
		"lie-sha":       "run: it broke the contract (files): the result's file a.txt is 3 bytes with the sha256 ba7816",
		"lie-size":      "run: it broke the contract (files): the result's file a.txt is 3 bytes",
		"lie-missing":   "run: it broke the contract (files): the result's file a.txt cannot be read",
		"lie-path":      "run: it broke the contract (message): result: \"../a.txt\" is not a plain path below the folder",
		"lie-link":      "run: it broke the contract (files): the result's file link.txt cannot be read: not a plain file",
		"file-twice":    "run: it broke the contract (message): result: \"a.txt\" is given twice",
		"short":         "run: it broke the contract (counts): the phase work ended at 1 of 2",
		"past-total":    "run: it broke the contract (counts): the phase work is at 3 of 2",
		"back":          "run: it broke the contract (counts): the phase work went back from 2 to 1",
		"total-twice":   "run: it broke the contract (counts): the phase work gave its total twice",
		"silent":        "plan: no hello and plan came: it broke the contract (silent): no hello in",
		"hang":          "run: it gave no end in the time the test allows a run",
		"stay":          "run: it broke the contract (end): it was still there",
		"flood":         "run: it broke the contract (flood): more than 50 counts of the phase work in a second",
		"long-line":     "run: it broke the contract (message): a line of more than 4194304 bytes",
		"garbage":       "plan: no hello and plan came: it broke the contract (message): not JSON: this is not a message",
		"unknown-field": "run: it broke the contract (message): at: the field \"speed\" is not one of the contract's",
		"field-twice":   "run: it broke the contract (message): the field \"done\" is given twice",
		"capital":       "run: it broke the contract (message): not one of the contract's messages",
		"fraction":      "run: it broke the contract (message): at: \"done\" is not a whole number from 0 up",
		"not-utf8":      "run: it broke the contract (message): not UTF-8",
		"wrong-version": "plan: no hello and plan came: it broke the contract (order): the hello is of version 2",
		"no-plan":       "plan: no hello and plan came: it broke the contract (order): progress before the plan",
		"empty-plan":    "plan: no hello and plan came: it broke the contract (message): plan: not a list of 1 to 1024 phases",
		"bad-weight":    "plan: no hello and plan came: it broke the contract (message): plan: phase 1: the weight is not a number above 0",
		"plan-twice":    "run: it broke the contract (order): a second plan",
		"unknown-phase": "run: it broke the contract (order): the phase \"other\" is not the running one or the next of the plan",
		"no-end":        "run: it broke the contract (end): it ended without a result or a stop: exit status 0",
		"crash":         "run: it broke the contract (end): it ended without a result or a stop: a signal ended it",
		"exit-code":     "run: it broke the contract (end): a result, and the exit status 3",
		"stop-exit-0":   "run: it broke the contract (end): a stop, and the exit status of a result",
		"after-end":     "run: it broke the contract (end): a message after the end",
		"child":         "run: it broke the contract (left-running): something it started was still running when it ended",
		"child-away":    "run: it broke the contract (left-running): something it started holds its output open after it ended",
		"outside":       "run: it wrote beside its folder: the folder above holds [canary out outside.txt]",
		"":              "wrong request: unknown field: it was to stop with \"bad-request\": it gave a result",
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := conformanceSubject{Path: filepath.Join(conformancePrograms(t), workertest.Archs()[0], "hao-broken-worker"), Request: map[string]any{"break": how},
				Grace: time.Second, Limit: 6 * time.Second}
			found := checkWorkerConformance(context.Background(), s, t.TempDir())
			if len(found) == 0 {
				t.Fatal("nothing was found")
			}
			var all []string
			for _, f := range found {
				all = append(all, f.String())
				if strings.HasPrefix(f.String(), want) {
					return
				}
			}
			t.Errorf("found\n  %s\nwant one that begins\n  %s", strings.Join(all, "\n  "), want)
		})
	}
}
