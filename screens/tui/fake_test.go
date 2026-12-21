package tui

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/screens/style"
	"github.com/lythka/hao/screens/theme"
)

const secret = "correct horse"

// measured are the hao tree's measured images (tools/hao/data/image-layers.json): the stack's words and sizes.
var measured = engine.LoadData("../..").Images

const statement = "Reduced security. It is not as secure as macOS on a supported Mac. Secure Boot is off.\nInstall it only on a Mac that holds nothing you need to protect."

// fake is the engine with nothing behind it. Its installer runs until the test lets it go on.
type fake struct {
	mac      *engine.Fake
	swapped  bool // another drive took the number of the chosen one
	checks   []engine.Check
	release  *engine.Release
	data     engine.Data
	password bool
	gate     chan struct{} // closed: steps pass; nil: steps pass
	fail     work.StepID
	tried    atomic.Bool
	asked    int
	cleaned  bool // the job's cleaning up has run
	images   []engine.Image
	noCable  bool
	saved    chan Prefs
	builtFor string
	newer    *Newer // nil: asking fails
	asked2   chan struct{}
}

func newFake() *fake {
	f := &fake{saved: make(chan Prefs, 10), newer: &Newer{}, mac: engine.FakeMac(), data: engine.Data{Statement: statement, Models: map[string]string{"MacBookPro9,2": "MacBook Pro (13-inch, Mid 2012)"},
		Images: measured}}
	f.release = &engine.Release{Version: "v0.0.1", ProvenModels: []string{"MacBookPro9,2"},
		Downloads: []engine.Download{{Row: "ipsw_27_0", Name: "Restore.ipsw", Size: 25_595_954_706}, {Row: "installer", Name: "InstallAssistant.pkg", Size: 18_388_869_343}}}
	for _, row := range []string{"golden_gate_userspace", "darwin27_kernel", "tahoe_kmutil", "oclp_hardware", "hao_runtime", "live_text_framework"} {
		f.release.MadeOnMac = append(f.release.MadeOnMac, engine.MadeOnMac{Row: row})
	}
	f.data.Steps = []engine.BuildStep{{Rows: []string{"golden_gate_userspace"}, Label: "macOS 27 system", Doing: "reading macOS 27 out of the restore image"},
		{Rows: []string{"tahoe_kmutil"}, Label: "Intel drivers, tools, Recovery", Doing: "unpacking Tahoe"},
		{Rows: []string{"oclp_hardware"}, Label: "Older Intel graphics, Wi-Fi, audio", Doing: "from OpenCore Legacy Patcher"}}
	f.data.Weights.Default = 1
	f.images = []engine.Image{{ImageRec: engine.ImageRec{Name: "one", Path: "/images/one", Model: "MacBookPro9,2"}, Present: true, Bytes: 39_200_000_000},
		{ImageRec: engine.ImageRec{Name: "gone", Path: "/images/gone"}}}
	answer := f.mac.Answer
	f.mac.Answer = func(argv []string) ([]byte, bool) {
		if f.swapped && strings.Join(argv, " ") == "diskutil list -plist disk4" {
			return engine.EncodePlist(map[string]any{"AllDisksAndPartitions": []any{map[string]any{"Partitions": []any{map[string]any{"DiskUUID": "ANOTHER"}}}}}), true
		}
		return answer(argv)
	}
	return f
}

func (f *fake) Offer() Offer {
	return Offer{Minimum: 60 * engine.GB, Writes: 29e9, Sources: engine.OriginBytes(f.release), Need: 72e9, Minutes: 25}
}

func (f *fake) Drivers(model string) []engine.Check {
	if model != "MacBookPro9,2" {
		return nil
	}
	return []engine.Check{{Name: "Graphics", State: engine.OK, Detail: "Intel Ivy Bridge"}, {Name: "Wi-Fi", State: engine.OK}, {Name: "Audio", State: engine.Fail, Detail: "not supported"}}
}

func (f *fake) Image(model string) Image {
	words, _ := f.data.Sizes(model, "26B131")
	return Image{Model: model, Mac: f.data.ModelName(model), Layers: jobs.InstallerPlan(f.release, f.data, false).Layers, Words: words,
		Later: []work.LayerID{jobs.LayerFrameworks}, Versions: [4]string{"27.2.1", "26.7.3"}}
}

func (f *fake) Macs() []engine.Choice {
	return engine.MacChoices(f.release, f.data, engine.ThisMac{})
}

func (f *fake) Drives(ctx context.Context) ([]engine.Drive, error) {
	return engine.Drives(ctx, f.mac, engine.External, 60*engine.GB)
}

func (f *fake) Brief(ctx context.Context, c Choices) (Brief, error) {
	id, err := engine.IdentityOf(ctx, f.mac, c.Drive.ID)
	return Brief{Mac: c.Mac.Label, MacOS: "macOS 27.2.1", Files: 2, Download: 43_984_824_049, Need: 72e9, Free: 812e9, Minutes: 25, Statement: f.data.Statement, Checks: f.checks,
		Target: jobs.Target{Disk: c.Drive.ID, Expect: id, Policy: engine.External, Minimum: 60 * engine.GB}}, err
}

func (f *fake) Recheck(ctx context.Context, t jobs.Target) error {
	if why := engine.Recheck(ctx, f.mac, t.Disk, t.Expect, t.Policy, t.Minimum); why != "" {
		return DriveRefused(t.Disk, why)
	}
	return nil
}

func (f *fake) Make(c Choices, t jobs.Target) Task {
	task := f.task(jobs.InstallerPlan(f.release, f.data, false), InstallerLeaves, func(ctx context.Context, id work.StepID) error {
		if id == jobs.StepErase {
			return f.Recheck(ctx, t)
		}
		return nil
	})
	im := f.Image(cmp.Or(c.Mac.Model, "MacBookPro9,2"))
	im.Drive = c.Drive
	task.Image = &im
	return task
}

var ready = Result{Title: "The USB installer is ready", Next: []string{"Plug it into the MacBook Pro.", "Hold the Option key while it starts.", "Choose EFI Boot."}}

func (f *fake) task(p work.Plan, leaves func(*jobs.Board) string, before func(context.Context, work.StepID) error) Task {
	return Task{Plan: p, Leaves: leaves, Done: ready, Work: func(r *jobs.Run) error {
		r.Undo("the image", func(context.Context) error { f.cleaned = true; return nil })
		for wrong := ""; f.password; {
			f.asked++
			pw, err := r.Password(r.Context(), "hao erases the drive", wrong)
			if err != nil {
				return &work.Stop{What: "the administrator password was not given", Left: "nothing was erased", Err: err}
			}
			if string(pw) == secret {
				r.Accepted()
				break
			}
			wrong = "that password was not accepted"
		}
		var get []jobs.Item
		var rest []jobs.Item
		for _, s := range p.Steps {
			fn := func(ctx context.Context, rep *work.Report) error {
				if jobs.IsDownload(s.ID) {
					rep.Phase("downloading", s.Size)
					rep.Set(s.Size/4, s.Size)
				}
				if f.gate != nil {
					select {
					case <-f.gate:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if s.ID == f.fail && !(jobs.IsDownload(s.ID) && f.tried.Swap(true)) { // a download works the next time
					return &work.Stop{What: s.Name + " could not be made", Why: "a file in it is damaged", Left: "the USB drive is erased and holds no installer",
						Do: []string{"try again: what is done is kept", "make a report if it fails again"}, Err: errors.New("sha256 differs")}
				}
				if before != nil {
					return before(ctx, s.ID)
				}
				return nil
			}
			if jobs.IsDownload(s.ID) {
				get = append(get, jobs.Item{ID: s.ID, Fn: fn})
			} else {
				rest = append(rest, jobs.Item{ID: s.ID, Fn: fn})
			}
		}
		if err := r.Queue(jobs.DownloadsAtOnce, get...); err != nil {
			return err
		}
		for _, x := range rest {
			if err := r.Step(x.ID, x.Fn); err != nil {
				return err
			}
		}
		return nil
	}}
}

func (f *fake) small(title string) Task {
	p := work.Plan{Title: title, Layers: []work.Layer{{ID: "one", Name: "one", Source: work.Hao}}, Steps: []work.Step{{ID: "one", Layer: "one", Name: "one", Doing: "working", Weight: 1}}}
	return f.task(p, func(*jobs.Board) string { return "Nothing changes." }, nil)
}

func (f *fake) List(context.Context) ([]engine.Image, error) { return f.images, nil }
func (f *fake) Suggest([]engine.Image, engine.Choice) string { return "standard-2" }
func (f *fake) Build(name string, mac engine.Choice) Task {
	f.builtFor = mac.Model
	return f.small("Building " + name)
}
func (f *fake) Delete(im engine.Image) Task { return f.small("Deleting " + im.Name) }
func (f *fake) Cables(context.Context) ([]engine.Link, error) {
	return []engine.Link{{Port: "Ethernet", Device: "en7", Active: !f.noCable}}, nil
}
func (f *fake) Serve(engine.Link, *engine.Image) Task {
	t := f.small("Serving NetBoot")
	run := t.Work
	t.Work = func(r *jobs.Run) error {
		yes, err := r.Confirm(r.Context(), "Does the MacBook Pro show 472 913?", "If the digits are not the same, answer no.")
		if err != nil || !yes {
			return &work.Stop{What: "the digits were not the same", Left: "nothing was sent", Err: err}
		}
		return run(r)
	}
	return t
}
func (f *fake) Verify(im engine.Image) Task { return f.small("Verifying " + im.Name) }

type fakeTools struct{ *fake }

func (fakeTools) Release() []engine.Row {
	return []engine.Row{{Label: "Release", Value: "v0.0.1"}, {Label: "macOS", Value: "macOS 27.2.1 (26B131)"}}
}
func (fakeTools) About() string                         { return "## Proven on\n\n- MacBook Pro\n" }
func (fakeTools) Licences() string                      { return strings.Repeat("A licence.\n", 200) }
func (f *fake) ServeFiles(l engine.Link, _ string) Task { return f.Serve(l, nil) }
func (t fakeTools) Verify() Task                        { return t.small("Verifying the release") }
func (t fakeTools) Report() Task                        { return t.small("Making a report") }
func (fakeTools) Signed() bool                          { return true }
func (t fakeTools) Newer(ctx context.Context) (Newer, error) {
	if t.asked2 != nil {
		select {
		case <-t.asked2:
		case <-ctx.Done():
			return Newer{}, ctx.Err()
		}
	}
	if t.newer == nil {
		return Newer{}, &work.Stop{What: "hao could not ask for a newer release", Why: "the server did not answer"}
	}
	return *t.newer, nil
}
func (t fakeTools) Update(n Newer) Task { return t.small("Updating to " + n.Version) }
func (fakeTools) Kept(context.Context) ([]Place, error) {
	return []Place{{What: "Downloads", Path: "~/Library/Caches/hao", Bytes: 44e9, Free: 812e9}, {What: "Images", Path: "/images", Free: 812e9}}, nil
}

// app runs the model as Bubble Tea would: commands in goroutines, messages one at a time. Ticks are counted, not waited for.
type app struct {
	t     *testing.T
	m     *UI
	f     *fake
	msgs  chan tea.Msg
	open  int // commands that have not answered yet
	ticks int
	quit  bool
	seen  strings.Builder // everything that was on the screen or in the window's title
}

var noon = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func options(f *fake) Options {
	return Options{Installer: f, Images: f, NetBoot: f, Tools: fakeTools{f}, Version: "v0.0.1", Channel: "stable", This: engine.ThisMac{MacOS: "27.2", FreeBytes: 812e9}, Theme: theme.Default(), Glyphs: style.TierUnicode, NoColor: true,
		Save: func(p Prefs) error { f.saved <- p; return nil }, Now: func() time.Time { return noon }}
}

func start(t *testing.T, f *fake, change ...func(*Options)) *app {
	t.Helper()
	o := options(f)
	for _, c := range change {
		c(&o)
	}
	a := &app{t: t, f: f, m: New(t.Context(), o), msgs: make(chan tea.Msg, 1000)}
	t.Cleanup(func() {
		if j := a.m.Job(); j != nil {
			j.Stop()
			_ = j.Wait()
		}
	})
	a.run(a.m.Init())
	a.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	a.until("the drives are read", func() bool { return !a.m.make.scanning })
	return a
}

func (a *app) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	a.open++
	go func() { a.msgs <- cmd() }()
}

func (a *app) send(msg tea.Msg) {
	a.t.Helper()
	_, cmd := a.m.Update(msg)
	v := a.m.View()
	a.seen.WriteString(v.Content + v.WindowTitle)
	if w, h := a.m.w, a.m.h; w > 0 {
		rows := strings.Split(v.Content, "\n")
		for i, r := range rows {
			if ansi.StringWidth(r) != w || len(rows) != h {
				a.t.Fatalf("row %d of %d is %d cells wide in a window of %dx%d: %q", i, len(rows), ansi.StringWidth(r), w, h, ansi.Strip(r))
			}
		}
	}
	a.run(cmd)
}

// take handles the next message.
func (a *app) take() bool {
	a.t.Helper()
	select {
	case msg := <-a.msgs:
		a.open--
		switch msg := msg.(type) {
		case nil:
		case tea.QuitMsg:
			a.quit = true
		case spinner.TickMsg, frameMsg:
			a.ticks++
			a.send(msg)
		default:
			if v := reflect.ValueOf(msg); v.Kind() == reflect.Slice && v.Type().Elem() == reflect.TypeFor[tea.Cmd]() { // a batch
				for i := range v.Len() {
					a.run(v.Index(i).Interface().(tea.Cmd))
				}
				return true
			}
			a.send(msg)
		}
		return true
	case <-time.After(10 * time.Second):
		return false
	}
}

func (a *app) until(what string, ok func() bool) {
	a.t.Helper()
	for !ok() {
		if !a.take() {
			a.t.Fatalf("never: %s\n%s", what, a.screen())
		}
	}
}

func (a *app) screen() string { return ansi.Strip(a.m.View().Content) }

func (a *app) shows(text string) bool { return strings.Contains(a.screen(), text) }

func (a *app) wants(texts ...string) {
	a.t.Helper()
	for _, x := range texts {
		if !a.shows(x) {
			a.t.Fatalf("the screen does not say %q:\n%s", x, a.screen())
		}
	}
}

var named = map[string]tea.Key{"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown}, "left": {Code: tea.KeyLeft}, "right": {Code: tea.KeyRight}, "space": {Code: tea.KeySpace, Text: " "},
	"tab": {Code: tea.KeyTab}, "shift+tab": {Code: tea.KeyTab, Mod: tea.ModShift}, "ctrl+k": {Code: 'k', Mod: tea.ModCtrl}, "ctrl+c": {Code: 'c', Mod: tea.ModCtrl},
	"end": {Code: tea.KeyEnd}, "home": {Code: tea.KeyHome}, "backspace": {Code: tea.KeyBackspace}}

// press sends keys by name; any other word is typed.
func (a *app) press(words ...string) {
	a.t.Helper()
	for _, w := range words {
		if k, ok := named[w]; ok {
			a.send(tea.KeyPressMsg(k))
			continue
		}
		for _, r := range w {
			a.send(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
}

// toPlan answers the first two questions.
func (a *app) toPlan() {
	a.t.Helper()
	a.press("enter")
	a.until("the drives are read again", func() bool { return !a.m.make.scanning })
	a.press("enter")
	a.until("the checks have answered", func() bool { return !a.m.make.checking })
}

// busy reports a step that runs.
func busy(r *run) bool {
	return slices.ContainsFunc(r.board.Layers(), func(v jobs.LayerView) bool { return len(v.Running) > 0 })
}

// toMake also confirms the drive and waits for the first step.
func (a *app) toMake() {
	a.t.Helper()
	a.toPlan()
	a.press("enter", "disk4", "enter")
	a.until("the job is on the screen", func() bool { return a.m.run != nil })
	if !a.f.password {
		a.until("a step runs", func() bool { return a.m.run.done || busy(a.m.run) })
	}
}
