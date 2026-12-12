// Package metal27 makes the two files of the row metal27_installed that a release publishes without them, from macOS
// 27's own x86_64 shared cache in its Rosetta image on this Mac: Metal27, macOS 27's Metal cut out of the cache
// (work/dsc) with a command that re-exports hao's Metal shim, signed ad hoc by codesign; and the cut's report. The
// hao tree's src/metal/adapter/inputs.json pins the cache, the cut and both files (src/metal/adapter/on-mac metal).
package metal27

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/producers/inputs/apple27"
	"github.com/lythka/hao/producers/inputs/dsc"
)

// Row is the row the step completes.
const Row = "metal27_installed"

const (
	metal  = "root/System/Library/Frameworks/Metal.framework/Versions/A/Metal"
	report = "work/Metal27.report.json"
	pins   = "metal/adapter/inputs.json"
	// shim is where hao's Metal shim is installed; the cut's header padding has room for a command naming this path.
	shim = "/usr/lib/libHaoMetalShim.dylib"
	what = "macOS 27's Metal for the HD 4000"
	redo = "Start again. If it happens again, send a report: it is a fault in hao."
)

// StageFromRosetta cuts, signs, pins, and stages Metal27 and its extraction report from a
// read-only repo root and mounted Rosetta root strictly into stageDir.
func StageFromRosetta(ctx context.Context, rep *work.Report, repoDir string, rosettaRoot *os.Root, stageDir string) error {
	return stageFromRosettaWith(ctx, rep, repoDir, rosettaRoot, cut, stageDir)
}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	if *errp != nil && ctx.Err() != nil {
		*errp = context.Cause(ctx)
	} else if *errp != nil && !errors.As(*errp, &s) {
		*errp = apple27.Failed(what+" could not be made", *errp)
	}
}

func stageFromRosettaWith(
	ctx context.Context,
	rep *work.Report,
	repoDir string,
	rosettaRoot *os.Root,
	cutFn func(ctx context.Context, dir, image string) (string, []byte, *dsc.Report, error),
	stageDir string,
) (err error) {
	defer wrapErr(ctx, &err)
	var in struct {
		Cache struct {
			UUID string `json:"uuid"`
		} `json:"x86_64_cache"`
		Metal27 struct {
			Image     string            `json:"image"`
			Cut       string            `json:"cut_sha256"`
			Installed map[string]string `json:"installed"`
		} `json:"metal27"`
	}
	b, err := os.ReadFile(filepath.Join(repoDir, pins))
	if err == nil {
		err = json.Unmarshal(b, &in)
	}
	if err != nil {
		return err
	}
	if rep != nil {
		rep.Item(filepath.Base(metal))
	}
	uuid, data, r, err := cutFn(ctx, filepath.Join(rosettaRoot.Name(), "System/Library/dyld"), in.Metal27.Image)
	if uuid != "" && uuid != in.Cache.UUID {
		return &work.Stop{What: what + " cannot be made from this Rosetta image", Why: "its shared cache is not the one this release was made for",
			Left: "nothing was put in place", Do: []string{"Start again: hao makes the macOS 27 images again when they are not the right ones."},
			Err: fmt.Errorf("cache %s, the pins name %s", uuid, in.Cache.UUID)}
	}
	if err != nil {
		return err
	}
	differs := func(name, got, want string) error {
		return &work.Stop{What: what + " did not come out as this release expects", Why: "the checksum of " + filepath.Base(name) + " is different",
			Left: "nothing was put in place", Do: []string{redo}, Err: fmt.Errorf("%s: made %s, the pins name %q", name, got, want)}
	}
	if got := work.SHA256(data); got != in.Metal27.Cut {
		return differs("the cut", got, in.Metal27.Cut)
	}
	r.Cache.Directory = "cache"
	text, err := r.JSON(2)
	if err != nil {
		return err
	}
	if got := work.SHA256(text); got != in.Metal27.Installed[report] {
		return differs(report, got, in.Metal27.Installed[report])
	}
	if data, err = codesig.AddDylib(data, codesig.LCReexportDylib, shim, 0x10000, 0x10000, 16); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(stageDir), "metal27-sign-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	file := filepath.Join(tmpDir, filepath.Base(metal))
	if err := write(file, data); err != nil {
		return err
	}
	if err := codesig.Codesign(ctx, "-f", "-s", "-", file); err != nil {
		return err
	}
	if data, err = os.ReadFile(file); err == nil {
		data, err = codesig.Reserve(data)
	}
	if err != nil {
		return err
	}
	if got := work.SHA256(data); got != in.Metal27.Installed[metal] {
		return differs(metal, got, in.Metal27.Installed[metal])
	}
	for _, dst := range []struct {
		rel  string
		body []byte
	}{{report, text}, {metal, data}} {
		p := filepath.Join(stageDir, filepath.FromSlash(dst.rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := write(p, dst.body); err != nil {
			return err
		}
	}
	return nil
}

// cut is macOS 27's Metal cut out of the cache family in DIR as the pinned cut was made, and the cache's UUID, also
// when the cut fails.
func cut(ctx context.Context, dir, image string) (string, []byte, *dsc.Report, error) {
	c, err := dsc.Open(dir, "x86_64")
	if err != nil {
		return "", nil, nil, err
	}
	defer c.Close()
	data, r, err := c.Cut(ctx, image, dsc.Options{Form: dsc.AsRevision9})
	return hex.EncodeToString(c.UUID[:]), data, r, err
}

// write makes FILE with B, 0644 whatever the person's umask, as the row's sha256 records it.
func write(file string, b []byte) error {
	return errors.Join(os.WriteFile(file, b, 0o644), os.Chmod(file, 0o644))
}
