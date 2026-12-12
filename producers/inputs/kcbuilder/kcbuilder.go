// Package kcbuilder makes the row tahoe_kc_builder: macOS Tahoe's libKernelCollectionBuilder.dylib for Intel, which Tahoe
// has only inside its shared cache. Tahoe's kmutil links the kernel collections with it on an Intel Mac, where the
// builder of the running macOS 27 refuses x86_64. work/dsc cuts it out; macOS's codesign signs it.
package kcbuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/inputs/apple27"
	"github.com/lythka/hao/producers/inputs/dsc"
)

// Row is the row the step makes, work.MakeStep(Row) among the steps.
const Row = "tahoe_kc_builder"

const (
	// library is the builder's path in Tahoe, which stays its install name.
	library = "/usr/lib/libKernelCollectionBuilder.dylib"
	arch    = "x86_64h"
	// verified holds, in the hao tree, the records of cut libraries that were checked with Apple's developer tools when
	// their rows were pinned, by the sha256 of the signed file.
	verified = "release/host-tools/tahoe-donors/cache-dylib-verified.json"
	what     = "macOS Tahoe's kernel collection builder"
)

// Config is what the row is made from.
type Config struct {
	Top   string            // the hao tree: the records of libraries checked with developer tools
	Store artifact.RowStore // its rows: where the row goes and what it must be

	Cache    string // the main file of Tahoe's Intel shared cache (input row tahoe_os_cache_x86_64h), its subcaches beside it
	CachePin apple27.Pin
	Work     string // a folder of this user's on the row's volume; a few megabytes are used until the row is checked
	Commit   string // hao's commit, for the row's record

	cut    func(ctx context.Context, dir string) ([]byte, *dsc.Report, error) // a test gives its own
	sign   func(ctx context.Context, file string) error
	check  func(ctx context.Context, file string, r *dsc.Report) (*dsc.Checked, error)
	staged func(artifact.RowHandle) // and looks at the row before it is checked
}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	switch {
	case *errp == nil:
	case ctx.Err() != nil:
		*errp = context.Cause(ctx)
	case !errors.As(*errp, &s):
		*errp = apple27.Failed(what+" could not be made", *errp)
	}
}

// Stage cuts, signs, verifies, and records libKernelCollectionBuilder.dylib strictly into outDir
// without mutating any row store. If row is non-nil it checks via row.At(file); otherwise it checks expectedSHA.
func Stage(ctx context.Context, rep *work.Report, c Config, row artifact.RowHandle, out string) (err error) {
	defer wrapErr(ctx, &err)
	if c.cut == nil {
		c.cut = cut
	}
	if c.sign == nil {
		c.sign = dsc.Sign
	}
	if c.check == nil {
		c.check = dsc.Check
	}
	file := filepath.Join(out, filepath.Base(library))

	if rep != nil {
		rep.Phases(3)
	}
	st, err := os.Stat(c.Cache)
	if err != nil || !st.Mode().IsRegular() {
		return unusable("it could not be opened", errors.Join(err, fmt.Errorf("%s is not a file", c.Cache)))
	}
	var add func(int64)
	if rep != nil {
		rep.Phase("opening", st.Size())
		rep.Item(filepath.Base(c.Cache))
		add = rep.Add
	}
	sum, err := work.HashFile(ctx, nil, c.Cache, add)
	if err != nil {
		return unusable("it could not be read", err)
	}
	if sum != c.CachePin.SHA256 {
		return unusable("it is not the file this release names", fmt.Errorf("%s: sha256 %s, want %s", c.Cache, sum, c.CachePin.SHA256))
	}

	if rep != nil {
		rep.Phase("cutting", 0)
		rep.Item(filepath.Base(library))
	}
	data, report, err := c.cut(ctx, filepath.Dir(c.Cache))
	var no *dsc.Unsupported
	switch {
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case errors.As(err, &no):
		return &work.Stop{What: what + " could not be cut out of Tahoe's shared cache", Why: "this cache is not built the way hao knows", Left: "nothing was put in place",
			Do: []string{"Send a report: it is a fault in hao."}, Err: err}
	case err != nil:
		return unusable("it could not be read", err)
	}
	if err := work.WriteNew(file, data, 0o755); err != nil {
		return err
	}
	if rep != nil {
		rep.Set(int64(len(data)), int64(len(data)))
	}
	if err := c.sign(ctx, file); err != nil {
		return fmt.Errorf("signing: %w", err)
	}

	st, err = os.Stat(file)
	if err != nil {
		return err
	}
	if rep != nil {
		rep.Phase("checking", st.Size())
	}
	var wantSHA string
	if row != nil {
		staged := row.At(file)
		if c.staged != nil {
			c.staged(staged)
		}
		if err := staged.Check(ctx, add); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return &work.Stop{What: what + " did not come out as this release expects", Why: "a checksum is different",
				Left: "it was removed", Do: []string{"Start again. If it happens again, send a report: it is a fault in hao."}, Err: err}
		}
		wantSHA = row.SHA256()
	} else {
		gotSHA, herr := work.HashFile(ctx, nil, file, add)
		if herr != nil {
			return herr
		}
		if c.Commit != "" || gotSHA != "" {
			wantSHA = gotSHA
		}
	}
	return record(ctx, c, out, file, wantSHA, sum, report)
}

// cut takes the builder out of the cache family in DIR.
func cut(ctx context.Context, dir string) ([]byte, *dsc.Report, error) {
	c, err := dsc.Open(dir, arch)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	return c.Cut(ctx, library, dsc.Options{})
}

// record writes the two records beside the library: extraction.json, the cut's own record as the Python tool wrote it
// (every symbol bound, by dependency), and build.json, what the row was made from. The row's sha256 is the library's
// alone.
func record(ctx context.Context, c Config, out, file, sum, cacheSum string, report *dsc.Report) error {
	check, err := verification(ctx, c, file, sum, report)
	if err != nil {
		return err
	}
	if len(check.Errors) > 0 {
		return &work.Stop{What: what + " is not right", Why: "the check of the cut library found faults", Left: "it was removed",
			Do: []string{"Send a report: it is a fault in hao."}, Err: errors.New(strings.Join(check.Errors, "\n"))}
	}
	report.Cache.Directory = inTree(c.Top, filepath.Dir(c.Cache)) // by its place in the hao tree, not on this Mac
	text, err := report.JSON(1)
	if err != nil {
		return err
	}
	if err := work.WriteNew(filepath.Join(out, "extraction.json"), text, 0o644); err != nil {
		return err
	}
	stats := map[string]any{}
	for _, k := range report.Stats.Keys() {
		v, _ := report.Stats.Get(k)
		switch v.(type) {
		case int, string, []any, []string, nil:
			stats[k] = v
		}
	}
	b, err := json.MarshalIndent(struct {
		Unit         string            `json:"unit"`
		MadeBy       string            `json:"made_by"`
		Revision     int               `json:"revision"`
		Commit       string            `json:"commit"`
		Inputs       map[string]any    `json:"inputs"`
		Commands     []string          `json:"commands"`
		Stats        map[string]any    `json:"stats"`
		Verification map[string]int    `json:"verification"`
		Files        map[string]string `json:"files"`
	}{"src/installer/hao-tui/work/kcbuilder", "the hao app (work/kcbuilder)", 1, c.Commit,
		map[string]any{"tahoe_os_cache_x86_64h": map[string]string{"path": inTree(c.Top, c.Cache), "sha256": cacheSum}},
		[]string{"dsc.Cut(" + inTree(c.Top, filepath.Dir(c.Cache)) + ", " + arch + ", " + library + ")", "codesign -f -s - " + filepath.Base(library), "dsc.Pin", "dsc.Check"},
		stats, map[string]int{"rip_operands": check.RIPOperands, "got_slots_used": check.GOTSlotsUsed, "fixups": check.Fixups, "swift_relative_pointers": check.SwiftPointers},
		map[string]string{filepath.Base(file): sum, "extraction.json": work.SHA256(text)}}, "", "  ")
	if err != nil {
		return err
	}
	return work.WriteNew(filepath.Join(out, "build.json"), append(b, '\n'), 0o644)
}

// verification is the check's record for the signed library. Bytes that were checked when the row was pinned have their
// record in the hao tree: the check needs Apple's developer tools, which a person's Mac does not have, and the same
// bytes give the same record. Any other library is checked here.
func verification(ctx context.Context, c Config, file, sum string, report *dsc.Report) (*dsc.Checked, error) {
	var table struct {
		Images map[string]struct {
			Verification *dsc.Checked `json:"verification"`
		} `json:"images"`
	}
	if b, err := os.ReadFile(filepath.Join(c.Top, verified)); err == nil {
		if err := json.Unmarshal(b, &table); err != nil {
			return nil, fmt.Errorf("%s: %w", verified, err)
		}
	}
	if e, ok := table.Images[sum]; ok && e.Verification != nil {
		return e.Verification, nil
	}
	return c.check(ctx, file, report)
}

// inTree is P as the hao tree names it, when it is inside.
func inTree(top, p string) string {
	if rel, err := filepath.Rel(top, p); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return p
}

// unusable is a shared cache that is not what the release names.
func unusable(why string, err error) error {
	return &work.Stop{What: "macOS Tahoe's shared cache cannot be used", Why: why, Left: "nothing was made from it",
		Do: []string{"Start again: hao makes the cache again when it is not the right one."}, Err: err}
}
