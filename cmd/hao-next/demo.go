package main

import (
	"context"
	_ "embed" // the demo's release
	"encoding/json"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/replay"
	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/screens/tui"
)

// demoRelease is a real release's facts without its addresses and file lists.
//
//go:embed demo/release.json
var demoRelease []byte

// demo is the engine as the app sees it: a pretend Mac (engine.DemoMac) and replayed jobs. It reads and writes nothing.
type demo struct {
	release *engine.Release
	data    engine.Data
	top     string
	mac     engine.Host
	run     replay.Options
	images  *[]engine.Image
	catalog *engine.Catalog
	models  []engine.Model
}

func newDemo(top string, o replay.Options) (demo, error) {
	d := demo{release: &engine.Release{}, data: engine.LoadData(top), top: top, mac: engine.DemoMac(), run: o}
	if err := json.Unmarshal(demoRelease, d.release); err != nil {
		return d, err
	}
	d.catalog, d.models = engine.LoadCatalog(top, d.release), engine.LoadModels(top)
	d.run.Sizes = map[work.StepID]int64{jobs.GetStep(d.release.Bundle.File): d.release.Bundle.Size}
	for _, f := range d.release.Downloads {
		d.run.Sizes[jobs.GetStep(f.Name)] = f.Size
	}
	d.images = &[]engine.Image{{ImageRec: engine.ImageRec{Name: "standard-MacBookPro9.2-26B131", Path: "/Volumes/Images/standard-MacBookPro9.2-26B131", Model: "MacBookPro9,2",
		Release: d.release.Version, Built: time.Date(2026, 12, 2, 18, 4, 0, 0, time.UTC),
		Verified: &engine.Verdict{At: time.Date(2026, 12, 2, 19, 0, 0, 0, time.UTC), OK: true}}, Present: true, Known: true, Bytes: 39_200_000_000}}
	return d, nil
}

const minimum = 60 * engine.GB

func (d demo) Offer() tui.Offer {
	return tui.Offer{Minimum: minimum, Writes: engine.OnDrive(d.release, d.top), Sources: engine.OriginBytes(d.release), Need: engine.Peak(d.release, "", d.top), Minutes: d.data.Minutes(d.release)}
}

func (d demo) Drivers(model string) []engine.Check {
	for _, m := range d.models {
		if m.ID == model {
			return d.catalog.Support(m)
		}
	}
	return nil
}

// Image is the image an installer for MODEL carries, with the measured words where there are any.
func (d demo) Image(model string) tui.Image {
	words, _ := d.data.Sizes(model, d.release.GoldenBuild)
	return tui.Image{Model: model, Mac: d.data.ModelName(model), Layers: jobs.InstallerPlan(d.release, d.data, true).Layers, Words: words,
		Later: jobs.MadeOnTarget(d.release), Versions: [4]string{d.data.MacOS[d.release.GoldenBuild], d.data.MacOS[d.release.DonorBuild]}}
}

func (d demo) Macs() []engine.Choice { return engine.MacChoices(d.release, d.data, engine.ThisMac{}) }

func (d demo) Drives(ctx context.Context) ([]engine.Drive, error) {
	return engine.Drives(ctx, d.mac, engine.External, minimum)
}

func (d demo) Brief(ctx context.Context, c tui.Choices) (tui.Brief, error) {
	b := tui.Brief{Mac: c.Mac.Label, MacOS: d.data.MacOSName(d.release.GoldenBuild), Statement: d.data.Statement, Free: 812 * engine.GB,
		Minutes: d.data.Minutes(d.release)}
	if c.Mac.Kind == "other" {
		b.Mac = c.Mac.Model + ", not tried yet"
	}
	for _, f := range d.release.Downloads {
		b.Files++
		b.Download += f.Size
	}
	b.Files++
	b.Download += d.release.Bundle.Size
	b.Need = engine.Peak(d.release, "", d.top)
	b.Checks = d.checks(ctx, b.Free)
	id, err := engine.IdentityOf(ctx, d.mac, c.Drive.ID)
	if err != nil {
		return b, tui.DriveRefused(c.Drive.ID, err.Error())
	}
	b.Target = jobs.Target{Disk: c.Drive.ID, Expect: id, Policy: engine.External, Minimum: minimum}
	return b, nil
}

// checks are the doctor's that the demo can answer: its release has no signature and no address.
func (d demo) checks(ctx context.Context, free int64) []engine.Check {
	var out []engine.Check
	for _, c := range engine.Doctor(d.mac, d.release, d.top, "", free, false, engine.TermInfo{}) {
		switch c.Name {
		case "signature", "network", "terminal":
		default:
			out = append(out, c.Run(ctx))
		}
	}
	return out
}

func (d demo) Recheck(ctx context.Context, t jobs.Target) error {
	if why := engine.Recheck(ctx, d.mac, t.Disk, t.Expect, t.Policy, t.Minimum, t.Sources...); why != "" {
		return tui.DriveRefused(t.Disk, why)
	}
	return nil
}

func (d demo) Make(c tui.Choices, t jobs.Target) tui.Task {
	plan, o := jobs.InstallerPlan(d.release, d.data, true), d.run
	o.Before = map[work.StepID]func(context.Context) error{jobs.StepErase: func(ctx context.Context) error { return d.Recheck(ctx, t) }}
	im := d.Image(c.Mac.Model)
	im.Drive = c.Drive
	return tui.Task{Plan: plan, Image: &im, Work: replay.Work(plan, o), Leaves: tui.InstallerLeaves, Done: tui.Result{Title: "The USB installer is ready",
		Facts: []engine.Row{{Label: "Drive", Value: c.Drive.Label()}},
		Next:  []string{"Plug the drive into the other Mac.", "Turn it on and hold Option until disks appear.", "Choose EFI Boot. The installer opens by itself."}}}
}

// job is a replayed job of STEPS, each its own layer.
func (d demo) job(title, leaves string, password bool, done tui.Result, after func(*jobs.Run) error, layers []work.Layer, steps []work.Step, sizes map[work.StepID]int64) tui.Task {
	plan := work.Plan{Title: title, Layers: layers, Steps: steps}
	o := replay.Options{Speed: d.run.Speed, Sizes: sizes}
	if password {
		o.Password = d.run.Password
	}
	run := replay.Work(plan, o)
	return tui.Task{Plan: plan, Leaves: func(*jobs.Board) string { return leaves }, Done: done, Work: func(r *jobs.Run) error {
		if err := run(r); err != nil || after == nil {
			return err
		}
		return after(r)
	}}
}

func one(name, does string, source work.Source, minutes float64) ([]work.Layer, []work.Step) {
	return []work.Layer{{ID: "one", Name: name, Source: source}}, []work.Step{{ID: "one", Layer: "one", Name: name, Doing: does, Weight: minutes}}
}

func (d demo) List(context.Context) ([]engine.Image, error) {
	return append([]engine.Image(nil), *d.images...), nil
}

func (d demo) Suggest(have []engine.Image, mac engine.Choice) string {
	return engine.UniqueImageName(engine.SuggestImageName(false, mac.Model, d.release.GoldenBuild), func(n string) bool {
		for _, im := range have {
			if im.Name == n {
				return true
			}
		}
		return false
	})
}

// Build is the installer's parts without the drive, then the image's own four (hao build-image).
func (d demo) Build(name string, mac engine.Choice) tui.Task {
	var layers []work.Layer
	var steps []work.Step
	p := jobs.InstallerPlan(d.release, d.data, true)
	for _, l := range p.Layers {
		if l.ID != jobs.LayerDrive && l.ID != jobs.LayerRecovery {
			layers = append(layers, l)
		}
	}
	for _, s := range p.Steps {
		if s.Layer != jobs.LayerDrive && s.Layer != jobs.LayerRecovery {
			steps = append(steps, s)
		}
	}
	layers = append(layers, work.Layer{ID: "image", Name: "The finished image", Source: work.Hao})
	steps = append(steps, work.Step{ID: "assemble", Layer: "image", Name: "The macOS 27 system", Doing: "putting it together", Weight: 30},
		work.Step{ID: "bundle", Layer: "image", Name: "The image", Doing: "writing and checking it", Weight: 5})
	sizes := map[work.StepID]int64{"bundle": 39_200_000_000}
	for k, v := range d.run.Sizes {
		sizes[k] = v
	}
	return d.job("Building "+name, "No image is kept. Files that are already downloaded are kept for next time.", true,
		tui.Result{Title: "The image is ready", Facts: []engine.Row{{Label: "Image", Value: name}}, Next: []string{"Put it on an installer or serve it with NetBoot, from the list of images."}},
		func(*jobs.Run) error {
			*d.images = append(*d.images, engine.Image{ImageRec: engine.ImageRec{Name: name, Path: "/Volumes/Images/" + name, Model: mac.Model, Release: d.release.Version}, Present: true, Known: true, Bytes: 39_200_000_000})
			return nil
		}, layers, steps, sizes)
}

func (d demo) Verify(im engine.Image) tui.Task {
	l, s := one(im.Name, "reading it and checking every part", work.Hao, 1)
	return d.job("Verifying "+im.Name, "The image stays as it is.", false, tui.Result{Title: "Every part of the image is right"}, nil, l, s, map[work.StepID]int64{"one": im.Bytes})
}

func (d demo) Delete(im engine.Image) tui.Task {
	l, s := one(im.Name, "deleting it", work.Tools, 0.1)
	return d.job("Deleting "+im.Name, "A part of the image may be gone already. Delete it again to remove the rest.", false, tui.Result{Title: "The image is deleted"},
		func(*jobs.Run) error {
			var rest []engine.Image
			for _, x := range *d.images {
				if x.Path != im.Path {
					rest = append(rest, x)
				}
			}
			*d.images = rest
			return nil
		}, l, s, nil)
}

func (d demo) Cables(ctx context.Context) ([]engine.Link, error) {
	return engine.Ethernet(ctx, d.mac), nil
}

func (d demo) ServeFiles(cable engine.Link, _ string) tui.Task {
	return d.Serve(cable, nil)
}

func (d demo) Serve(cable engine.Link, image *engine.Image) tui.Task {
	what, size := "The installation files", int64(28_700_000_000)
	if image != nil {
		what, size = image.Name, image.Bytes
	}
	layers := []work.Layer{{ID: "serve", Name: "This Mac is ready", Source: work.Tools}, {ID: "start", Name: "The MacBook Pro starts", Source: work.OCLP},
		{ID: "send", Name: what, Source: work.GoldenGate}, {ID: "check", Name: "Installed and checked", Source: work.Hao}}
	steps := []work.Step{{ID: "serve", Layer: "serve", Name: "NetBoot", Doing: "starting it on " + cable.Port, Weight: 0.2},
		{ID: "start", Layer: "start", Name: "The MacBook Pro", Doing: "hold the N key while it starts", Weight: 2},
		{ID: "send", Layer: "send", Name: what, Doing: "sending", Weight: 6}, {ID: "check", Layer: "check", Name: "The MacBook Pro", Doing: "checking what it got", Weight: 1}}
	t := d.job("Serving NetBoot", "The MacBook Pro may be left without a working system. Start NetBoot again to finish it.", true,
		tui.Result{Title: "macOS 27 is on the MacBook Pro", Next: []string{"Unplug the cable. The MacBook Pro starts by itself."}}, nil, layers, steps, nil)
	o := replay.Options{Speed: d.run.Speed, Password: d.run.Password, Sizes: map[work.StepID]int64{"send": size}}
	o.Ask = map[work.StepID]func(*jobs.Run) error{"send": func(r *jobs.Run) error {
		yes, err := r.Confirm(r.Context(), "Does the MacBook Pro show 472 913?", "If the digits are not the same, another computer is asking. Answer no.")
		if err == nil && !yes {
			return &work.Stop{What: "the digits were not the same", Left: "nothing was sent", Do: []string{"connect only the two Macs with the cable, then start NetBoot again"}}
		}
		return err
	}}
	t.Work = replay.Work(t.Plan, o)
	return t
}

func (d demo) Release() []engine.Row { return engine.Contents(d.release, d.data) }

func (d demo) About() string { return engine.About(d.release, d.data) }

func (d demo) Licences() string {
	return "The licences of the software in hao are shown here. The demo has none."
}

// tools are the demo's side of Configure and Update. Verify there is the release's, not an image's.
type tools struct {
	demo
	newer string // what asking for a newer release answers: none, asking, fail, or a version
}

func (t tools) Signed() bool { return t.release.Signed() }

// Newer answers as --newer says. Asking waits until the app stops waiting, so a picture can show it.
func (t tools) Newer(ctx context.Context) (tui.Newer, error) {
	switch t.newer {
	case "", "none":
		return tui.Newer{}, nil
	case "asking":
		<-ctx.Done()
		return tui.Newer{}, ctx.Err()
	case "fail":
		return tui.Newer{}, &work.Stop{What: "hao could not ask for a newer release", Why: "the server did not answer"}
	}
	return tui.Newer{Version: t.newer}, nil
}

func (t tools) Update(n tui.Newer) tui.Task {
	layers := []work.Layer{{ID: "get", Name: "hao " + n.Version, Source: work.Hao}}
	steps := []work.Step{{ID: "get", Layer: "get", Name: "hao " + n.Version, Doing: "downloading it", Weight: 0.5},
		{ID: "check", Layer: "get", Name: "Its signature", Doing: "checking it", Weight: 0.1}}
	return t.job("Updating to "+n.Version, "This release stays as it is.", false,
		tui.Result{Title: "hao " + n.Version + " is ready", Next: []string{"Quit hao and open it again."}}, nil, layers, steps, nil)
}

// Kept is where a Mac keeps hao's files: the download cache, and the images.
func (t tools) Kept(context.Context) ([]tui.Place, error) {
	var images int64
	for _, im := range *t.images {
		images += im.Bytes
	}
	return []tui.Place{{What: "Downloads", Path: "~/Library/Caches/hao", Free: 812 * engine.GB},
		{What: "Images", Path: "/Volumes/Images", Bytes: images, Free: 812 * engine.GB}}, nil
}

func (t tools) Verify() tui.Task {
	l, s := one("Release "+t.release.Version, "checking its files", work.Hao, 0.5)
	return t.job("Verifying the release", "The release stays as it is.", false, tui.Result{Title: "Every file of the release is right"}, nil, l, s, map[work.StepID]int64{"one": t.release.Bundle.Size})
}

func (t tools) Report() tui.Task {
	l, s := one("Report", "collecting what went wrong, without names and serial numbers", work.Hao, 0.2)
	return t.job("Making a report", "No report is written.", false, tui.Result{Title: "The report is written", Next: []string{"Attach it to an issue on GitHub."}}, nil, l, s, nil)
}
