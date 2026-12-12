package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
)

// Embedded says what StageEmbed did.
type Embedded struct {
	Line     string   // the step's one line for the build's log, as embed_step.py prints it
	Errors   []string // what was refused or missing; the first twenty are in the error returned
	Record   []byte   // usr/lib/hao/install.json as written
	Modified []string // System-relative paths modified or created
	Removed  []string // System-relative paths removed
}

// StageEmbed is the pure B2 runtime installer+embedder: reads only system and payload,
// stages all root/, replace/, embedded fat binaries, and usr/lib/hao/install.json strictly
// into stageDir, and returns a RuntimeEmbedPlan for disk/image to apply.
func StageEmbed(ctx context.Context, rep *work.Report, system, payload, stageDir string) (Embedded, *producer.RuntimeEmbedPlan, error) {
	var out Embedded
	if stageDir == "" {
		return out, nil, errors.New("runtime.embed: private stageDir is required")
	}
	system, payload = realpath(system), realpath(payload)
	refused := func(err error) (Embedded, *producer.RuntimeEmbedPlan, error) {
		var u *Unsafe
		if errors.As(err, &u) {
			return out, nil, &work.Stop{What: "The hao runtime was not put into the system", Why: "install refused: " + err.Error(),
				Left: "Nothing was written to the system.", Err: err,
				Do: []string{"Make the runtime payload again from the release, then build again."}}
		}
		return out, nil, err
	}
	admitted, err := payloadInventory(payload)
	if err != nil {
		return refused(err)
	}
	staged, err := newStaging()
	if err != nil {
		return out, nil, err
	}
	defer staged.close()
	manifest, replace, hasReplace, recordPath, err := loadPayload(ctx, system, payload, admitted, staged)
	if err != nil {
		return refused(err)
	}

	plan := &producer.RuntimeEmbedPlan{}
	stageFile := func(rel string, data []byte, mode uint32, restrict bool) error {
		dst := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, os.FileMode(mode&0o777)); err != nil {
			return err
		}
		plan.Installs = append(plan.Installs, producer.RuntimeInstallFile{
			Path:     rel,
			Mode:     mode & 0o777,
			Restrict: restrict,
			SHA256:   work.SHA256(data),
		})
		return nil
	}

	errs := []string{}
	roots := []string{}
	for _, r := range staged.order {
		if strings.HasPrefix(r, "root/") {
			roots = append(roots, r)
		}
	}
	slices.Sort(roots)
	installed := 0
	for _, r := range roots {
		if err := context.Cause(ctx); err != nil {
			return out, nil, err
		}
		rel := r[len("root/"):]
		wantSHA := admitted[r].sha256
		p, ierr := inside(system, rel, false)
		if ierr != nil {
			errs = append(errs, fmt.Sprintf("%s (%s)", rel, ierr))
			continue
		}
		if have, rerr := readNoFollow(p); rerr == nil && work.SHA256(have) == wantSHA {
			installed++
			continue
		}
		data, err := staged.read(r)
		if err != nil {
			return out, nil, err
		}
		mode := admitted[r].mode & 0o777
		if mode == 0 {
			mode = 0o644
		}
		if rel == "usr/libexec/hao" || strings.HasSuffix(rel, ".dylib") {
			mode = 0o755
		}
		if err := stageFile(rel, data, mode, rel == "usr/libexec/hao"); err != nil {
			return out, nil, fmt.Errorf("hao-runtime stage %s: %w", rel, err)
		}
		installed++
	}
	if hasReplace {
		list, err := entries(replace)
		if err != nil {
			return out, nil, err
		}
		for _, e := range list {
			p, err := text(e, "path")
			if err != nil {
				return out, nil, err
			}
			file, err := text(e, "file")
			if err != nil {
				return out, nil, err
			}
			fresh, err := staged.read(path.Join("replace", file))
			if err != nil {
				return out, nil, err
			}
			result, source := get(e, "result_sha256"), get(e, "source_sha256")
			if work.SHA256(fresh) != result {
				return out, nil, fmt.Errorf("hao-runtime replace %s: replacement file corrupt", p)
			}
			if _, ierr := inside(system, p, false); ierr != nil {
				continue
			}
			if f := openTarget(system, p); f != nil {
				var st unix.Stat_t
				_ = unix.Fstat(int(f.Fd()), &st)
				buf, rerr := os.ReadFile(filepath.Join(system, filepath.FromSlash(p)))
				f.Close()
				if rerr != nil {
					return out, nil, rerr
				}
				if work.SHA256(buf) == result || work.SHA256(buf) != source || st.Nlink != 1 {
					continue
				}
			}
			if err := stageFile(p, fresh, 0o755, true); err != nil {
				return out, nil, fmt.Errorf("hao-runtime stage replace %s: %w", p, err)
			}
		}
	}

	emb, err := embedPrograms(ctx, rep, system, stageDir, manifest, staged, &errs)
	if err != nil {
		return refused(err)
	}
	plan.Rewrites = emb.staged

	replaced := []string{}
	if hasReplace {
		if replaced, err = replacedFiles(system, replace, staged, &errs); err != nil {
			return refused(err)
		}
	}
	keep := map[string]bool{}
	for _, r := range staged.order {
		if path.Dir(r) == "root/"+aotDirs[0] {
			keep[path.Base(r)] = true
		}
	}
	var staleAOT []string
	dirs, removedAOT := ensureAOTDirs(system, stageDir, &errs, keep, &plan.EnsureDirs)
	caches := checkAOTCaches(system, stageDir, &errs, removedAOT, &staleAOT)
	plan.Removals = append(plan.Removals, removedAOT...)
	plan.Removals = append(plan.Removals, staleAOT...)

	reported := map[string]bool{}
	for _, x := range errs {
		first, _, _ := strings.Cut(x, " (")
		reported[first] = true
	}
	cli := admitted["root/usr/libexec/hao"].sha256
	if rep != nil {
		rep.PhaseOf("check", "", 0)
	}
	legacy, err := legacyStubs(ctx, rep, system, func(rel string, d []byte) bool { return rel == "usr/libexec/hao" && work.SHA256(d) == cli })
	if err != nil {
		return out, nil, err
	}
	stagedSet := map[string]bool{}
	for _, p := range emb.staged {
		stagedSet[p] = true
	}
	for _, p := range emb.done {
		if !stagedSet[p] {
			plan.RewriteAliases = append(plan.RewriteAliases, p)
		}
	}
	legacyPaths := []string{}
	for _, l := range legacy {
		if stagedSet[l.path] {
			continue
		}
		legacyPaths = append(legacyPaths, l.path)
		if !reported[l.path] {
			errs = append(errs, fmt.Sprintf("%s (%s)", l.path, l.why))
		}
	}
	required, ok := get(manifest, "required").([]any)
	if !manifest.Has("required") {
		required, ok = legacyRequired, true
	}
	if !ok {
		return refused(unsafef("embed/manifest.json: malformed (required is not a list)"))
	}
	for _, r := range required {
		name, _ := r.(string)
		if !slices.Contains(emb.done, name) {
			errs = append(errs, name+" (required, not embedded)")
		}
	}
	stubSum := manifest.Get("stub_sha256")
	if !manifest.Has("stub_sha256") {
		return refused(unsafef("embed/manifest.json: malformed (no stub_sha256)"))
	}
	bundleBound := 0
	for _, p := range emb.bound {
		if slices.Contains(emb.done, p) {
			bundleBound++
		}
	}
	list := func(s []string) []any {
		a := make([]any, len(s))
		for i, x := range s {
			a[i] = x
		}
		return a
	}
	record := pyjson.New().Set("installed_files", installed).Set("embedded", len(emb.done)).
		Set("already_embedded", len(emb.already)).Set("required", required).
		Set("kept_native", list(emb.native)).Set("restubbed", list(emb.restubbed)).
		Set("kept_stubs", list(emb.keptStubs)).Set("legacy_stubs", list(legacyPaths)).
		Set("bundle_bound", bundleBound).Set("missing", list(emb.missing)).
		Set("replaced", list(replaced)).Set("aot_dirs", list(dirs)).Set("aot_caches", caches).
		Set("errors", list(errs)).Set("stub_sha256", stubSum).Set("payload", payloadIdentity(payload))
	text := append(pyjson.Dumps(record, 1, false), '\n')
	relRec := "usr/lib/hao/install.json"
	if r, rerr := filepath.Rel(system, recordPath); rerr == nil {
		relRec = filepath.ToSlash(r)
	}
	if err := checkRecordDir(system, recordPath); err != nil {
		return refused(err)
	}
	if err := stageFile(relRec, text, 0o644, false); err != nil {
		return refused(err)
	}
	out.Record, out.Errors = text, errs
	out.Modified = append(out.Modified, emb.done...)
	out.Modified = append(out.Modified, emb.restubbed...)
	out.Modified = append(out.Modified, relRec)
	out.Removed = plan.Removals
	nCaches := caches.Get("caches")
	out.Line = fmt.Sprintf("hao: %d runtime files from the overlays; embedded %d executables; %d bind their bundle's Info.plist; "+
		"kept %d native; %d restubbed; %d kept hao stubs of another build; %d unbound hao stubs; %d missing; "+
		"replaced %s; AOT dirs %s; AOT caches %v; %d errors", installed, len(emb.done), bundleBound, len(emb.native),
		len(emb.restubbed), len(emb.keptStubs), len(legacyPaths), len(emb.missing), pyList(replaced), pyList(dirs), nCaches, len(errs))
	if len(errs) != 0 {
		plan.StopErr = &work.Stop{What: "The hao runtime is not whole in this system",
			Why:  fmt.Sprintf("%d errors: %s", len(errs), strings.Join(errs[:min(len(errs), 20)], "; ")),
			Left: "The programs that could be given their launcher have it, and usr/lib/hao/install.json lists every error.",
			Do:   []string{"Check that the system is the release's macOS build and that the overlays were installed first, then build again."}}
		return out, plan, nil
	}
	return out, plan, nil
}

func pyList(s []string) string {
	q := make([]string, len(s))
	for i, x := range s {
		q[i] = repr(x)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// realpath is Python's os.path.realpath: links followed as far as the names exist.
func realpath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	rest := ""
	for q := abs; ; q = filepath.Dir(q) {
		if real, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(real, rest)
		}
		if q == filepath.Dir(q) {
			return abs
		}
		rest = filepath.Join(filepath.Base(q), rest)
	}
}

// checkRecordDir validates that every existing directory along recordPath's parent inside system
// is safe (not a symlink, not group/other writable, no write ACL), matching write-time trust checks.
func checkRecordDir(system, recordPath string) error {
	rel, err := filepath.Rel(system, filepath.Dir(recordPath))
	if err != nil {
		return err
	}
	parts, err := relative(rel)
	if err != nil {
		return err
	}
	fd, err := unix.Open(system, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return oserr(err, system)
	}
	top := os.NewFile(uintptr(fd), system)
	dir, _, err := dirAt(top, parts)
	top.Close()
	if err != nil {
		var oe *osError
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOENT) || (errors.As(err, &oe) && oe.errno == unix.ENOENT) {
			return nil
		}
		return err
	}
	return dir.Close()
}
