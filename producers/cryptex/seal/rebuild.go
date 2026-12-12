package cryptex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/cryptex/seal/cachefix"
	"github.com/lythka/hao/producers/cryptex/rebuild/client"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// The part of the step a set with golden-gate-shared-cache-install adds: the x86_64 family rebuilt from the target's
// own files, checked against the release's pins, and the provider files it holds retired from the System (the
// recipe's rebuild.py and golden-gate-shared-cache's fold.py are the reference).

// rebuild is the release's record of the rebuild, read and checked before anything is made.
type rebuild struct {
	spec      *Spec
	text      []byte // config.json
	inventory *pyjson.Object
	digests   map[string]string // verified sha256 per spec role
	reviewed  *reviewed
	space     int64     // what the image needs free on the target, after the rebuild
	store     *families // a developer build's; nil for none
}

func (s *Step) item(format string, a ...any) { s.say("Shared cache: "+format, a...) }

// readRebuild reads the cache recipe's staged folder: the spec, the source inventory, the pins of the builder and
// its catalogs with the staged files checked against them, and the reviewed providers.
func (s *Step) readRebuild() (*rebuild, error) {
	if s.euid == nil {
		s.euid = os.Geteuid
	}
	if s.euid() != 0 {
		return nil, halt(5, "the cache install hook runs as root in the installer")
	}
	config := filepath.Join(s.Cache, "build/cache")
	c := &rebuild{}
	var err error
	if c.text, err = os.ReadFile(filepath.Join(config, "config.json")); err != nil {
		return nil, err
	}
	if c.spec, err = ReadSpec(c.text); err != nil {
		return nil, err
	}
	if c.inventory, err = readObject(filepath.Join(config, "inputs.json")); err != nil {
		return nil, err
	}
	if format, ok := c.inventory.Int("format"); !ok || format != 1 || c.inventory.Str("build") != c.spec.Build {
		return nil, halt(4, "cache source inventory belongs to another build")
	}
	var ok bool
	if c.space, ok = c.inventory.Int("install_space_bytes"); !ok || c.space <= 0 {
		return nil, halt(4, "invalid cache installation space budget")
	}
	digests := map[string]string{}
	for _, role := range c.spec.roles() {
		if digests[role], err = pinned(filepath.Join(config, c.spec.Rows[role]+".pin")); err != nil {
			return nil, err
		}
		path := filepath.Join(s.Cache, "inputs", c.spec.Rows[role])
		if got, err := work.HashFile(context.Background(), nil, path, nil); err != nil || !regular(path) || got != digests[role] {
			return nil, halt(4, "cache rebuild asset hash differs: %s", role)
		}
	}
	c.digests = digests
	if c.reviewed, err = readReviewed(filepath.Join(s.Cache, "build/fold/providers.txt")); err != nil {
		return nil, err
	}
	if st, err := os.Stat(filepath.Join(s.Families, "in")); s.Families != "" && err == nil && st.IsDir() {
		c.store = &families{folder: s.Families, key: familyKey(c.spec.doc, c.inventory, digests), say: s.say, now: s.now,
			sleep: func(ctx context.Context, d time.Duration) error {
				select {
				case <-ctx.Done():
					return context.Cause(ctx)
				case <-time.After(d):
					return nil
				}
			}}
	}
	return c, nil
}

// rebuild gives the rebuilt family, checked in everything but its files' sha256, which the copy into the image
// takes: built now from SOURCE (the OS view), the System, the App view and Data, or, in a developer build, the one
// its store has staged. It writes only the workspace.
func (s *Step) rebuild(ctx context.Context, rep *work.Report, c *rebuild, source, app, workspace string) (*family, error) {
	s.item("Checking the target files against the verified rebuild input inventory")
	audited, err := auditSources(ctx, c.inventory, s.System, source)
	if err != nil {
		return nil, err
	}
	if err := s.preflight(c.spec, source); err != nil {
		return nil, err
	}
	f := &family{pins: c.spec.Files}
	open := func(dir string) error {
		names, err := c.spec.checkFamily(dir)
		if err != nil {
			return err
		}
		a, err := loadArtifact(dir)
		if err == nil {
			f.dir, f.names, f.rebuilt = dir, names, a
		}
		return err
	}
	if c.store != nil {
		s.item("Looking for this family in the builder's store")
		dir, err := c.store.staged(ctx)
		if err != nil {
			return nil, err
		}
		if dir != "" {
			if err := errors.Join(unpinned(ctx, dir, c.spec.Files), open(dir)); err != nil {
				f = &family{pins: c.spec.Files}
				c.store.result("corrupt", pyjson.New().Set("reason", err.Error()).Set("action", "building the family"))
			} else {
				c.store.result("hit", pyjson.New())
			}
		}
	}
	if f.dir == "" {
		if free, err := s.free(workspace); err != nil {
			return nil, err
		} else if free < c.spec.Space {
			return nil, &Halt{Text: "not enough space to rebuild the cache", Why: fmt.Sprintf("%d GB free; %d GB required", free/1e9, c.spec.Space/1e9), Code: 3}
		}
		if err := os.Mkdir(filepath.Join(workspace, "scratch"), 0o700); err != nil {
			return nil, err
		}
		if err := s.buildFamily(ctx, rep, c, source, app, workspace); err != nil {
			return nil, err
		}
		s.item("Checking the cache UUID and the file list against the release")
		if err := open(filepath.Join(workspace, "family")); err != nil {
			return nil, err
		}
		// the worker's scratch is freed before the image is made, which needs space in the same container
		if err := discard(workspace, "scratch"); err != nil {
			return nil, err
		}
	}
	if err := checkRoots(f.rebuilt.roots, c.reviewed); err != nil {
		return nil, err
	}
	providers, err := checkProviders(ctx, s.System, f.rebuilt, audited)
	if err != nil {
		return nil, err
	}
	if free, err := s.free(workspace); err != nil {
		return nil, err
	} else if free < c.space {
		return nil, halt(3, "cache verified, but cryptex installation needs 40 GB free on the target")
	}
	count, totals, issues, err := cachefix.VerifySwift(f.dir, "x86_64")
	if err != nil {
		return nil, err
	}
	if len(issues) > 0 {
		return nil, refuse("%d bad Swift metadata references, first: %s", len(issues), issues[0])
	}
	if f.images, err = cachefix.ImagePaths(f.dir); err != nil {
		return nil, err
	}
	// what the gate will find once the roots are gone, asked before anything is made
	if _, left := stillLoaded(s.System, f.images, c.reviewed.notLoaded, f.rebuilt.roots); len(left) > 0 {
		return nil, refuse("%d cache image(s) still on disk, dyld would load them: %s", len(left), pyStrings(left))
	}
	f.record = pyjson.New().Set("artifact", "family").Set("generator_revision", f.rebuilt.revision).Set("generator_commit", f.rebuilt.commit).
		Set("generator_dirty", f.rebuilt.dirty).Set("providers", providers).Set("installed", nil).
		Set("swift_references_x86_64", swiftRecord(count, totals)).Set("images", int64(len(f.images)))
	return f, nil
}

// auditSources checks every file of the source inventory in the views: its size and sha256, or, where the inventory
// gives one, its code identity (a file the overlays signed on another Mac). It returns the sha256 of the System's files
// it hashed, by path, so that nothing has to read them again.
func auditSources(ctx context.Context, inventory *pyjson.Object, system, osRoot string) (map[string]string, error) {
	roots := map[string]string{}
	for view, path := range map[string]string{"system": system, "os": osRoot} {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		roots[view] = real
	}
	type auditItem struct {
		view, logical, path string
		size                int64
		sha256, codeID      string
		sameSize            bool
	}
	seen := map[[2]string]bool{}
	var items []auditItem
	for _, v := range inventory.List("files") {
		row, _ := v.(*pyjson.Object)
		if row == nil {
			return nil, halt(4, "invalid cache source inventory")
		}
		view, logical := row.Str("view"), row.Str("path")
		if roots[view] == "" || !strings.HasPrefix(logical, "/") || slices.Contains(strings.Split(logical, "/"), "..") {
			return nil, halt(4, "invalid cache source inventory")
		}
		if seen[[2]string{view, logical}] {
			return nil, halt(4, "duplicate cache source inventory entry")
		}
		seen[[2]string{view, logical}] = true
		path, err := filepath.EvalSymlinks(filepath.Join(roots[view], strings.TrimLeft(logical, "/")))
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if path != roots[view] && !strings.HasPrefix(path, roots[view]+"/") || !st.Mode().IsRegular() {
			return nil, halt(4, "cache source escapes target view: %s", logical)
		}
		size, _ := row.Int("size")
		items = append(items, auditItem{
			view:     view,
			logical:  logical,
			path:     path,
			size:     size,
			sha256:   row.Str("sha256"),
			codeID:   row.Str("code_identity"),
			sameSize: st.Size() == size,
		})
	}
	if len(items) == 0 {
		return nil, halt(4, "empty cache source inventory")
	}
	sysSums := make([]string, len(items))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(runtime.GOMAXPROCS(0), 8))
	for i, it := range items {
		g.Go(func() error {
			same := it.sameSize
			if same {
				sum, err := work.HashFile(gctx, nil, it.path, nil)
				if err != nil {
					return err
				}
				if same = sum == it.sha256; it.view == "system" {
					sysSums[i] = sum
				}
			}
			if !same {
				// the same code and signature identity is the same cache source; anything else stops
				ok := false
				if it.codeID != "" {
					data, err := os.ReadFile(it.path)
					if err != nil {
						return err
					}
					got, err := CodeIdentity(data)
					ok = err == nil && got == it.codeID
				}
				if !ok {
					return halt(4, "cache source differs from the verified build: %s", it.logical)
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	audited := map[string]string{}
	for i, it := range items {
		if sysSums[i] != "" {
			audited[it.logical] = sysSums[i]
		}
	}
	return audited, nil
}

// preflight is cachebuild.py preflight for an offline target: a Mac that can run the builder, the System's build and
// the source cache's UUID as the release names them.
func (s *Step) preflight(spec *Spec, osRoot string) error {
	if m := s.arch(); m != "x86_64" && m != "arm64" {
		return halt(5, "cache build runs as root on the installed Intel Mac")
	}
	build := ""
	if data, err := os.ReadFile(filepath.Join(s.System, versionPlist)); err == nil {
		if root, _, err := plist.ReadPlist(data); err == nil {
			if d, ok := root.(*plist.PlistDict); ok {
				v, _ := d.Get("ProductBuildVersion")
				build, _ = v.(string)
			}
		}
	}
	if build == "" {
		return halt(5, "cannot read the installed System build")
	}
	if build != spec.Build {
		return halt(5, "this cache rebuild needs macOS build %s, found %s", spec.Build, build)
	}
	id, err := cacheIdentity(filepath.Join(osRoot, dyldDir, cachefix.Stem))
	if err != nil {
		return err
	}
	if id != spec.Source {
		return halt(4, "the installed source cache UUID differs from this release")
	}
	return nil
}

// discard removes NAMES of the workspace; a link there is refused.
func discard(workspace string, names ...string) error {
	for _, name := range names {
		path := filepath.Join(workspace, name)
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return halt(5, "unexpected link in cache workspace: %s", name)
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// rebuildThreads chooses the thread count for the native cache-rebuild worker: capped at 4 on Macs with <= 10 GiB RAM
// so the program-loader serializer keeps whole-tree memory around ~1.5 GiB (leaving headroom on an 8 GB MacBookPro9,2).
func (s *Step) rebuildThreads() int {
	if s.Threads > 0 {
		return min(s.Threads, 16)
	}
	n := min(max(runtime.NumCPU(), 1), 16)
	if mem, err := unix.SysctlUint64("hw.memsize"); err == nil && mem > 0 && mem <= 10<<30 {
		n = min(n, 4)
	}
	return n
}

// resolvePath canonicalizes PATH when it exists on disk so worker inputs and build.json match provider-provenance.json
// even when a workspace parent (such as checkout/store) is a symlink.
func resolvePath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// buildFamily runs the release's C++ cache-rebuild worker (operation "rebuild") on the target's own files, straight
// into WORKSPACE/family, with the pinned helpers the spec names; no interpreter is started. The Python producer the
// builder archive carries stays the reference (the recipe's rebuild.py) and runs only on the Python install path.
func (s *Step) buildFamily(ctx context.Context, rep *work.Report, c *rebuild, osRoot, app, workspace string) error {
	selection := filepath.Join(s.Cache, "build/cache/selection.json")
	if !regular(selection) {
		return halt(4, "missing cache rebuild provider selection: %s", selection)
	}
	familyDir := filepath.Join(workspace, "family")
	if err := os.Mkdir(familyDir, 0o700); err != nil {
		return err
	}
	path, sum := func(role string) string { return filepath.Join(s.Cache, "inputs", c.spec.Rows[role]) }, c.digests
	req := cacherebuild.NativeRequest{Operation: "rebuild", OS: resolvePath(osRoot), System: resolvePath(s.System), App: resolvePath(app), Data: resolvePath(s.DataView),
		Selection: selection, Build: c.spec.Build, Scratch: resolvePath(filepath.Join(workspace, "scratch")), Threads: s.rebuildThreads(),
		SwiftCatalog: path("catalog"), SwiftCatalogSHA256: sum["catalog"],
		Generator: path("generator"), GeneratorSHA256: sum["generator"],
		ObjCWriter: path("objc_writer"), ObjCWriterSHA256: sum["objc_writer"],
		SwiftConformanceWriter: path("swift_conformance_writer"), SwiftConformanceWriterSHA256: sum["swift_conformance_writer"],
		SwiftTableWriter: path("swift_table_writer"), SwiftTableWriterSHA256: sum["swift_table_writer"],
		Relocate: path("relocate"), RelocateSHA256: sum["relocate"],
		RuntimeO: path("runtime_object"), RuntimeOSHA256: sum["runtime_object"],
		WitnessTemplate: path("witness_template"), WitnessTemplateSHA256: sum["witness_template"],
		DisasmLib: path("llvm_disasm"), DisasmLibSHA256: sum["llvm_disasm"]}
	if s.rebuilds != nil {
		return s.rebuilds(ctx, req, familyDir)
	}
	w := cacherebuild.Native(path("worker"), sum["worker"], c.spec.Files)
	run := func(r *work.Report) error {
		if s.RunRebuild != nil {
			_, err := s.RunRebuild(ctx, r, w, req, familyDir)
			return err
		}
		_, err := w.Run(ctx, r, req, familyDir)
		return err
	}
	if rep != nil {
		return run(rep)
	}
	// Callers without an active work.Report (e.g., unit tests) capture log lines directly.
	cap := work.NewCapture(ctx, func(e work.Event) {
		if l, ok := e.(work.Line); ok {
			s.say("%s", l.Text)
		}
	})
	return run(work.NewReport("rebuild", cap))
}
