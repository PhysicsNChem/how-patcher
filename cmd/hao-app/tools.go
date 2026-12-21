package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/bundle"
	"github.com/lythka/hao/disk/netboot"
	"github.com/lythka/hao/plan/job"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/report"
	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/plan/trust"
	"github.com/lythka/hao/screens/tui"
)

// latest answers with the newest release's address. It is the one thing the app asks a server about besides the downloads.
const latest = "https://github.com/lythka/hao-patcher/releases/latest"

const installLine = "curl -fsSL " + latest + "/download/hao | sh"

// tools are the app's other panes: images (Go assembler + bundle), report (Go), NetBoot and release verify.
type tools struct {
	*maker
	home  string
	index string // the list of images the app remembers
}

func newTools(m *maker, home string) *tools {
	return &tools{maker: m, home: home, index: filepath.Join(filepath.Dir(tui.PrefsPath()), "images.json")}
}

// one is a job of one step.
func one(title, name, doing, leaves string, done tui.Result, fn func(context.Context, *work.Report) error) tui.Task {
	plan := work.Plan{Title: title, Layers: []work.Layer{{ID: "one", Name: name, Source: work.Hao}}, Steps: []work.Step{{ID: "one", Layer: "one", Name: name, Doing: doing, Weight: 1}}}
	return tui.Task{Plan: plan, Leaves: func(*jobs.Board) string { return leaves }, Done: done, Work: func(r *jobs.Run) error { return r.Step("one", fn) }}
}

// typed is a job hao cannot do behind the app yet: it needs the terminal for the administrator password. It says what to type.
func (t *tools) typed(title, what string, args ...string) tui.Task {
	hao := filepath.Join(filepath.Dir(t.hao.Top), "hao") // the install command's, beside the kit
	if !isFile(hao) {
		hao = "hao"
	}
	return one(title, what, "", "Nothing was changed.", tui.Result{}, func(context.Context, *work.Report) error {
		return &work.Stop{What: what + " runs in Terminal in this release", Left: "nothing was changed",
			Do: []string{"Quit hao and type: " + engine.Tilde(hao) + " " + strings.Join(args, " ")}}
	})
}

// Images

func (t *tools) places(ctx context.Context) []engine.Where {
	return engine.ImageRoots(ctx, t.hao.Host, t.home)
}

func (t *tools) List(ctx context.Context) ([]engine.Image, error) {
	return engine.ScanImages(t.places(ctx), engine.LoadImageIndex(t.index)), context.Cause(ctx)
}

func (t *tools) Suggest(have []engine.Image, mac engine.Choice) string {
	return engine.UniqueImageName(engine.SuggestImageName(false, mac.Model, t.release.GoldenBuild), func(n string) bool {
		for _, im := range have {
			if strings.EqualFold(im.Name, n) {
				return true
			}
		}
		return false
	})
}

func (t *tools) Build(name string, mac engine.Choice) tui.Task {
	o, err := t.order(mac)
	if err != nil {
		return one("Building "+name, name, "", "Nothing was changed.", tui.Result{}, func(context.Context, *work.Report) error {
			return err
		})
	}
	outDir := filepath.Join(t.home, "hao-images", name)
	plan := o.ImagePlan(name, false)
	done := tui.Result{
		Title: "The image is built",
		Facts: []engine.Row{
			{Label: "Image", Value: name},
			{Label: "Folder", Value: engine.Tilde(outDir)},
		},
		Next: []string{"Serve it with NetBoot, or copy it to a drive."},
	}
	return tui.Task{
		Plan:   plan,
		Leaves: func(*jobs.Board) string { return "Nothing on any disk was changed." },
		Done:   done,
		Work: func(r *jobs.Run) error {
			if err := o.BuildImage(installer.ImageOptions{Name: name, OutDir: outDir})(r); err != nil {
				return err
			}
			x := engine.LoadImageIndex(t.index)
			now := time.Now()
			x.Put(engine.ImageRec{Path: outDir, Name: name, Model: o.Model(), Verified: &engine.Verdict{At: now, OK: true}})
			_ = x.Save(t.index)
			return nil
		},
	}
}

// order is what an image for MAC is built from: the release's files, or in a checkout (--assembly) the checkout's own.
func (t *tools) order(mac engine.Choice) (*installer.Order, error) {
	if t.checkout == "" {
		return t.hao.Order(context.Background(), mac)
	}
	o, err := t.hao.CheckoutOrder(t.checkout)
	if err == nil && mac.Model != "" && mac.Model != o.Model() {
		return nil, &work.Stop{What: "this checkout builds " + t.checkout + ", an image for a " + o.Model(), Left: "nothing was built",
			Do: []string{"Choose the " + o.Model() + ", or open hao with --assembly naming an assembly for this Mac."}}
	}
	return o, err
}

func (t *tools) Verify(im engine.Image) tui.Task {
	return one("Verifying "+im.Name, im.Name, "reading it and checking every part", "The image stays as it is.", tui.Result{Title: "Every part of the image is right"},
		func(ctx context.Context, rep *work.Report) error {
			err := bundle.Check(ctx, rep, im.Path)
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			x := engine.LoadImageIndex(t.index)
			rec := im.ImageRec
			rec.Verified = &engine.Verdict{At: time.Now(), OK: err == nil}
			x.Put(rec)
			if err != nil {
				_ = x.Save(t.index)
				return &work.Stop{What: im.Name + " is damaged", Why: err.Error(), Left: "the image stays as it is", Do: []string{"build it again, and delete this one"}, Err: err}
			}
			return x.Save(t.index)
		})
}

// Delete removes an image that the list showed. Only a folder that holds one is removed.
func (t *tools) Delete(im engine.Image) tui.Task {
	return one("Deleting "+im.Name, im.Name, "deleting it", "A part of the image may be gone already. Delete it again to remove the rest.", tui.Result{Title: "The image is deleted"},
		func(context.Context, *work.Report) error {
			if _, err := engine.ReadImageInfo(im.Path); err != nil {
				return &work.Stop{What: im.Name + " was not deleted", Why: "its folder does not hold an image", Left: "nothing was changed", Err: err}
			}
			if err := os.RemoveAll(im.Path); err != nil {
				return &work.Stop{What: im.Name + " could not be deleted", Why: err.Error(), Left: "a part of it may be gone", Err: err, Do: []string{"delete it again"}}
			}
			x := engine.LoadImageIndex(t.index)
			x.Drop(im.Path)
			return x.Save(t.index)
		})
}

// NetBoot

func (t *tools) Cables(ctx context.Context) ([]engine.Link, error) {
	return engine.Ethernet(ctx, t.hao.Host), context.Cause(ctx)
}

// all of ServeFiles and serveFiles was vibe-slopped
// ServeFiles offers the installation files over the cable (disk/netboot, files-only): a target Mac that started its
// Recovery from a USB stick or SSD finds this Mac by the search and fetches hao and the release's files from /files/.
// There is no firmware boot and no handshake; the erase is confirmed on the target. It runs until the person stops it.
func (t *tools) ServeFiles(_ engine.Link, _ string) tui.Task {
	const name = "The installation files"
	plan := work.Plan{Title: "Serving the installation files", Layers: []work.Layer{{ID: "one", Name: name, Source: work.Hao}},
		Steps: []work.Step{{ID: "one", Layer: "one", Name: name, Doing: "waiting for the target Mac", Weight: 1}}}
	return tui.Task{Plan: plan, Leaves: func(*jobs.Board) string { return "Nothing was changed." },
		Done: tui.Result{Title: "The target Mac has the installation files",
			Next: []string{"The target Mac builds macOS Golden Gate from them and restarts by itself."}},
		Work: func(r *jobs.Run) error {
			return r.Step("one", func(ctx context.Context, _ *work.Report) error { return t.serveFiles(ctx, r) })
		}}
}

// serveFiles runs the files-only server on the installation files' folder until ctx ends. That folder is the one
// beside hao's own folder, and its release.json is what the target checks the files against.
func (t *tools) serveFiles(ctx context.Context, r *jobs.Run) error {
	if t.checkout != "" {
		return &work.Stop{What: "The installation files cannot be served from this checkout", Why: "files-only NetBoot needs a packaged release",
			Left: "nothing was changed", Do: []string{"start hao from a packaged release"}}
	}
	kit := filepath.Dir(t.hao.Top)
	if !isFile(filepath.Join(kit, "release.json")) {
		return &work.Stop{What: "The installation files are not in " + engine.Tilde(kit), Why: "its release.json is missing",
			Left: "nothing was changed", Do: []string{"put the installation files beside hao and start NetBoot again"}}
	}
	srv := &netboot.Server{Files: kit, FindPort: 4012, Log: func(line string) { r.Log(work.Info, line) }}
	if err := srv.Run(ctx); err != nil {
		return &work.Stop{What: "NetBoot could not offer the installation files", Why: err.Error(), Left: "nothing was changed", Err: err}
	}
	return context.Cause(ctx)
}

// Serve offers IMAGE over the cable from this app (work/netboot): the target Mac's installer finds it, both Macs show six
// digits, the person here says whether they are the same, and only then does the image go. It stops after one verified
// install. The installation files (no image) are still served by the release's hao command.
func (t *tools) Serve(_ engine.Link, image *engine.Image) tui.Task {
	if image == nil {
		return t.typed("Serving NetBoot", "NetBoot", "create-installer", "--netboot")
	}
	name := image.Name
	plan := work.Plan{Title: "Serving " + name, Layers: []work.Layer{{ID: "one", Name: name, Source: work.Hao}},
		Steps: []work.Step{{ID: "one", Layer: "one", Name: name, Doing: "waiting for the target Mac", Weight: 1}}}
	return tui.Task{Plan: plan, Leaves: func(*jobs.Board) string { return "The image stays as it is." },
		Done: tui.Result{Title: "The target Mac has macOS Golden Gate", Facts: []engine.Row{{Label: "Image", Value: name}},
			Next: []string{"The target Mac restarts into macOS Golden Gate by itself."}},
		Work: func(r *jobs.Run) error {
			return r.Step("one", func(ctx context.Context, rep *work.Report) error { return serve(ctx, r, rep, image) })
		}}
}

// serve runs the image server for IMAGE until one verified install, counting the image's bytes as they are sent.
func serve(ctx context.Context, r *jobs.Run, rep *work.Report, image *engine.Image) error {
	srv := &netboot.Server{Bundles: []string{image.Path}, FindPort: 4012, Once: true,
		Confirm: func(ctx context.Context, q netboot.Request) (bool, error) {
			return r.Confirm(ctx, "Does the target Mac show "+q.Code+"?",
				fmt.Sprintf("The Mac at %s asks for %s. Say yes only if its screen shows the same six digits.", q.Client, q.Image))
		},
		Log: func(line string) { r.Log(work.Info, line) }}
	total := image.Bytes
	rep.Phase("sending", total)
	ended := make(chan error, 1)
	go func() { ended <- srv.Run(ctx) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-ended:
			if err != nil {
				return &work.Stop{What: "NetBoot could not offer " + image.Name, Why: err.Error(), Left: "the image stays as it is", Err: err}
			}
			return context.Cause(ctx)
		case <-tick.C:
			if total > 0 {
				rep.Set(min(srv.Sent(), total), total)
			}
		}
	}
}

// release is the Configure and Update panes' side: there Verify is the release's, not an image's.
type release struct{ *tools }

func (t release) Release() []engine.Row { return engine.Contents(t.maker.release, t.data) }
func (t release) About() string         { return engine.About(t.maker.release, t.data) }
func (t release) Licences() string      { return licences }
func (t release) Signed() bool          { return t.hao.Signed.Unsigned == "" }

func (t release) Newer(ctx context.Context) (tui.Newer, error) {
	tag, err := newest(ctx, latest)
	if err != nil {
		return tui.Newer{}, &work.Stop{What: "hao could not ask for a newer release", Why: err.Error(), Err: err}
	}
	if !newer(tag, t.maker.release.Version) {
		return tui.Newer{}, nil
	}
	return tui.Newer{Version: tag}, nil
}

// newest is the tag the address URL leads to.
func newest(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a, err := c.Do(q)
	if err != nil {
		return "", errors.New("the server did not answer")
	}
	_ = a.Body.Close()
	to, err := a.Location()
	if err != nil || path.Base(path.Dir(to.Path)) != "tag" {
		return "", fmt.Errorf("there is no release (%s)", a.Status)
	}
	return path.Base(to.Path), nil
}

// newer reports a version after HAVE: v0.0.2 after v0.0.1, and v0.0.1 after v0.0.1-beta.107. The latest release is never a test one.
func newer(tag, have string) bool {
	num := func(v string) (n [3]int, test bool, ok bool) {
		v, pre, _ := strings.Cut(strings.TrimPrefix(v, "v"), "-")
		k, err := fmt.Sscanf(v, "%d.%d.%d", &n[0], &n[1], &n[2])
		return n, pre != "", err == nil && k == 3
	}
	a, atest, ok := num(tag)
	b, btest, ok2 := num(have)
	if !ok || !ok2 || atest {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return btest
}

func (t release) Update(n tui.Newer) tui.Task {
	return one("Updating to "+n.Version, "hao "+n.Version, "", "This release stays as it is.", tui.Result{}, func(context.Context, *work.Report) error {
		return &work.Stop{What: "the install command gets " + n.Version, Left: "this release stays as it is", Do: []string{"Quit hao and type: " + installLine}}
	})
}

func (t release) Verify() tui.Task {
	return one("Verifying the release", "Release "+t.maker.release.Version, "checking its files", "The release stays as it is.", tui.Result{Title: "Every file of the release is right"},
		func(_ context.Context, _ *work.Report) error {
			tr, err := trust.Load(t.hao.Top)
			if err != nil {
				return &work.Stop{What: "the release could not be verified", Why: err.Error(), Left: "nothing was changed", Err: err}
			}
			relPath := ""
			if t.hao.Signed != nil {
				relPath = t.hao.Signed.Path
			}
			if relPath == "" {
				return &work.Stop{What: "the release could not be verified", Why: "no release.json path configured", Left: "nothing was changed"}
			}
			if _, err := tr.Release(relPath); err != nil {
				return &work.Stop{What: "the release could not be verified", Why: err.Error(), Left: "nothing was changed", Err: err}
			}
			return nil
		})
}

func (t release) Report() tui.Task {
	file := filepath.Join(t.home, "hao-report-"+time.Now().Format("20060102-150405")+".txt")
	return one("Making a report", "Report", "collecting what went wrong, without names and serial numbers", "No report is written.",
		tui.Result{Title: "The report is written", Facts: []engine.Row{{Label: "File", Value: engine.Tilde(file)}}, Next: []string{"Attach it to an issue on GitHub."}},
		func(ctx context.Context, _ *work.Report) error {
			text := report.Collect(ctx, report.Options{Top: t.hao.Top, Host: t.hao.Host})
			if _, err := report.Write(file, text, false); err != nil {
				return &work.Stop{What: "the report could not be made", Why: err.Error(), Left: "no report is written", Err: err}
			}
			return nil
		})
}

func (t release) Kept(ctx context.Context) ([]tui.Place, error) {
	cache := t.hao.Fetch.Cache
	out := []tui.Place{{What: "Downloads", Path: engine.Tilde(cache), Bytes: bytesIn(ctx, filepath.Join(cache, "sha256")), Free: engine.FreeBytes(cache)}}
	for _, w := range t.places(ctx) {
		var n int64
		for _, im := range engine.ScanImages([]engine.Where{w}, engine.ImageIndex{}) {
			n += im.Bytes
		}
		if n > 0 || w.Label == "this Mac" {
			out = append(out, tui.Place{What: "Images", Path: engine.Tilde(w.Path), Bytes: n, Free: engine.FreeBytes(w.Path)})
		}
	}
	return out, context.Cause(ctx)
}

// bytesIn is what the files in DIR hold.
func bytesIn(ctx context.Context, dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return fs.SkipAll
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}
