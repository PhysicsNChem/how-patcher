package schema3

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/vol"
	mk "github.com/lythka/hao/plan/make"
)

// SourceResolver resolves a schema: 3 "from" reference (e.g. "artifact:hd4000_planes",
// "file:...", "donor:...") to raw file bytes.
type SourceResolver interface {
	Resolve(from string) ([]byte, error)
}

// MapSource is a simple in-memory SourceResolver keyed by "from" string.
type MapSource map[string][]byte

// Resolve returns the bytes for from or an error if missing.
func (m MapSource) Resolve(from string) ([]byte, error) {
	b, ok := m[from]
	if !ok {
		return nil, fmt.Errorf("source %q not found", from)
	}
	return b, nil
}

// ApplyReport summarizes what ApplyToRoot changed on a target root.
type ApplyReport struct {
	PatchID   string
	Installed []string
	Edited    []string
	Removed   []string
	Mkdirs    []string
	LateOps   []LateOp
}

// ApplyEditTarget applies one schema: 3 EditTarget to input bytes (with optional entitlements bytes
// when Sign.EntitlementsFrom is used), returning the edited-before-sign bytes, final signed output
// bytes, and (when backed by patcher/make) the compiled make.Result.
func ApplyEditTarget(ctx context.Context, patchID string, target EditTarget, input, entitlements []byte) (edited, output []byte, res *mk.Result, err error) {
	if targetHasExtendedPlistOps(target) {
		out, err := applyExtendedPlistOps(input, target.Ops)
		if err != nil {
			return nil, nil, nil, err
		}
		return out, out, nil, nil
	}
	spec, err := ConvertEditToMakeSpec(&Patch{ID: patchID}, target)
	if err != nil {
		return nil, nil, nil, err
	}
	var attrs mk.Attributes
	if target.Install != nil {
		attrs = target.Install.ToMakeAttributes()
	} else {
		attrs = (InstallAttrs{}).ToMakeAttributes()
	}
	r, err := mk.FromSpec(ctx, patchID, spec, input, entitlements, attrs)
	if err != nil {
		return nil, nil, nil, err
	}
	return r.Edited, r.Output, r, nil
}

// ApplyToRoot executes a schema: 3 patch's Group 1 operations (mkdir, install, edit, remove)
// directly against root using confined core/vol atomic writes and records every file change into
// ledger (if non-nil) using stock (if non-nil) to distinguish added vs replaced and track stock_sha256.
//
// Group 2 Late ops are validated and returned in ApplyReport.LateOps for the stage pipeline
// (kernel, cryptex, aot, efi) to run in order.
func ApplyToRoot(ctx context.Context, p *Patch, root string, src SourceResolver, ledger *delta.Ledger, stock *delta.StockManifest) (*ApplyReport, error) {
	return ApplyToRootWithOptions(ctx, p, root, src, ledger, stock, nil)
}

// ApplyToRootWithOptions applies p directly onto root with explicit target attribute/privilege options.
// Every directory traversal, read, atomic replace, and unlink is confined inside root via os.OpenRoot +
// core/vol (refusing symlinks along paths) and preserves macOS mode, owner, and BSD chflags semantics.
func ApplyToRootWithOptions(ctx context.Context, p *Patch, root string, src SourceResolver, ledger *delta.Ledger, stock *delta.StockManifest, opts *ApplyOptions) (*ApplyReport, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	// Evaluate declarative applicability predicates (including target bytes checks) BEFORE
	// making any filesystem mutations on root.
	if len(p.Tests) > 0 {
		installedByPatch := make(map[string]bool, len(p.Install))
		var unpackedByPatch []string
		for _, ins := range p.Install {
			installedByPatch[ins.To] = true
			if ins.Unpack {
				unpackedByPatch = append(unpackedByPatch, strings.TrimSuffix(ins.To, "/"))
			}
		}
		if err := EvaluateTests(ctx, p, TestContext{
			TargetRoot:       root,
			Source:           src,
			InstalledByPatch: installedByPatch,
			UnpackedByPatch:  unpackedByPatch,
		}); err != nil {
			return nil, fmt.Errorf("%s: applicability check failed: %w", p.ID, err)
		}
	}
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("%s: open root %s: %w", p.ID, root, err)
	}
	defer rootHandle.Close()
	top, err := vol.Top(rootHandle)
	if err != nil {
		return nil, fmt.Errorf("%s: enter root %s: %w", p.ID, root, err)
	}
	defer top.Close()

	attrs := newTargetAttrs(top, opts)
	report := &ApplyReport{PatchID: p.ID, LateOps: append([]LateOp(nil), p.Late...)}

	partOf := func(relPath string) delta.Part {
		if p.Part != "" {
			return p.Part
		}
		if stock != nil && delta.ValidPart(stock.Part) {
			return stock.Part
		}
		return PartForPath(relPath, p.Stage)
	}
	toDeltaOrigin := func(o Origin) *delta.Origin {
		if o.Kind == "" {
			return nil
		}
		return &delta.Origin{
			Kind:   o.Kind,
			Name:   o.Name,
			Row:    o.Row,
			Source: o.Source,
			Note:   o.Note,
		}
	}

	// 1. Group 1 mkdir ops (confined, symlink-refusing).
	for _, m := range p.Mkdir {
		mode := uint32(parseMode(m.Mode, 0o755))
		if err := mkdirInside(top, m.Path, mode, attrs, m.Owner); err != nil {
			return nil, fmt.Errorf("%s: mkdir %s: %w", p.ID, m.Path, err)
		}
		report.Mkdirs = append(report.Mkdirs, m.Path)
	}

	// 2. Group 1 install ops (whole files, atomic replace with BSD flags & owners, or ditto cpio unpacks).
	unpackedCPIO := map[string]string{}
	defer func() {
		for _, tmp := range unpackedCPIO {
			_ = os.RemoveAll(tmp)
		}
	}()
	archiveDirs := map[string]ResolvedDir{}
	for _, item := range p.Install {
		if src == nil {
			return nil, fmt.Errorf("%s: install %s requires a SourceResolver", p.ID, item.To)
		}
		if item.Unpack && strings.Contains(item.From, ".cpio!") {
			installed, err := applyCPIOInstall(ctx, root, item, src, unpackedCPIO, attrs)
			if err != nil {
				return nil, fmt.Errorf("%s: unpack %s: %w", p.ID, item.To, err)
			}
			report.Installed = append(report.Installed, item.To)
			if ledger != nil {
				reason := item.Reason
				if reason == "" {
					reason = item.Origin.Note
				}
				if reason == "" {
					reason = p.Summary
				}
				origin := toDeltaOrigin(item.Origin)
				for _, rel := range installed {
					full := filepath.Join(root, filepath.FromSlash(rel))
					st, serr := os.Lstat(full)
					if serr != nil || st.IsDir() {
						continue
					}
					entry := delta.Entry{
						Path:   rel,
						Patch:  p.ID,
						Status: p.Status,
						Origin: origin,
						Reason: reason,
					}
					if st.Mode()&os.ModeSymlink != 0 {
						target, rerr := os.Readlink(full)
						if rerr != nil {
							return nil, fmt.Errorf("%s: readlink unpacked %s: %w", p.ID, rel, rerr)
						}
						entry.Kind = delta.KindSymlink
						entry.Target = target
					} else {
						sum, herr := work.HashFile(ctx, nil, full, nil)
						if herr != nil {
							return nil, fmt.Errorf("%s: hash unpacked %s: %w", p.ID, rel, herr)
						}
						entry.Kind = delta.KindFile
						entry.SHA256 = sum
						entry.Size = st.Size()
						entry.Mode = delta.PermissionMode(st.Mode())
					}
					if err := ledger.RecordInstall(partOf(rel), entry); err != nil {
						return nil, fmt.Errorf("%s: record unpacked delta for %s: %w", p.ID, rel, err)
					}
				}
			}
			continue
		}
		if item.Tree && !item.Unpack {
			if dr, ok := src.(DirSourceResolver); ok {
				srcDir, err := dr.ResolveDir(item.From)
				if err != nil {
					return nil, fmt.Errorf("%s: tree install %s: %w", p.ID, item.To, err)
				}
				cleanTo := strings.TrimLeft(filepath.ToSlash(item.To), "/")
				if err := CheckRelPath(cleanTo); err != nil {
					return nil, fmt.Errorf("%s: tree install %s: %w", p.ID, item.To, err)
				}
				reason := item.Reason
				if reason == "" {
					reason = item.Origin.Note
				}
				if reason == "" {
					reason = p.Summary
				}
				origin := toDeltaOrigin(item.Origin)
				walkErr := filepath.WalkDir(srcDir, func(fp string, d fs.DirEntry, werr error) error {
					if werr != nil {
						return werr
					}
					if err := ctx.Err(); err != nil {
						return err
					}
					base := d.Name()
					if base == ".DS_Store" || strings.HasPrefix(base, "._") {
						return nil
					}
					rel, err := filepath.Rel(srcDir, fp)
					if err != nil {
						return err
					}
					if rel == "." || d.IsDir() {
						return nil
					}
					if !d.Type().IsRegular() {
						return nil
					}
					data, err := os.ReadFile(fp)
					if err != nil {
						return err
					}
					fallbackMode := os.FileMode(0o644)
					if info, ierr := d.Info(); ierr == nil && info.Mode().Perm() != 0 {
						fallbackMode = info.Mode().Perm()
					}
					mode := uint32(parseMode(item.Mode, fallbackMode))
					targetRel := path.Join(cleanTo, filepath.ToSlash(rel))
					if err := writeFileAtomic(ctx, top, targetRel, data, mode, item.Owner, item.Flags, attrs); err != nil {
						return err
					}
					if ledger != nil {
						entry := delta.Entry{
							Path:   targetRel,
							Patch:  p.ID,
							Status: p.Status,
							SHA256: work.SHA256(data),
							Size:   int64(len(data)),
							Origin: origin,
							Reason: reason,
							Mode:   fmt.Sprintf("%04o", mode),
							Owner:  item.Owner,
							Flags:  item.Flags,
						}
						if err := ledger.RecordInstall(partOf(targetRel), entry); err != nil {
							return err
						}
					}
					return nil
				})
				if walkErr != nil {
					return nil, fmt.Errorf("%s: tree install %s: %w", p.ID, item.To, walkErr)
				}
				report.Installed = append(report.Installed, item.To)
				continue
			}
		}
		var resolved ResolvedFile
		var err error
		switch r := src.(type) {
		case MetadataSourceResolver:
			resolved, err = r.ResolveMetaFor(item.From, item.To)
		case TargetSourceResolver:
			resolved.Data, err = r.ResolveFor(item.From, item.To)
		default:
			resolved.Data, err = src.Resolve(item.From)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: install %s: %w", p.ID, item.To, err)
		}
		data := resolved.Data
		fallbackMode := os.FileMode(0o644)
		if resolved.Mode != 0 {
			fallbackMode = os.FileMode(resolved.Mode)
		}
		mode := uint32(parseMode(item.Mode, fallbackMode))
		owner := item.Owner
		if owner == "" {
			owner = resolved.Owner
		}
		if err := writeFileAtomic(ctx, top, item.To, data, mode, owner, item.Flags, attrs); err != nil {
			return nil, fmt.Errorf("%s: install %s: %w", p.ID, item.To, err)
		}
		for _, d := range resolved.Dirs {
			archiveDirs[d.Path] = d
		}
		report.Installed = append(report.Installed, item.To)

		if ledger != nil {
			newSum := work.SHA256(data)
			reason := item.Reason
			if reason == "" {
				reason = item.Origin.Note
			}
			if reason == "" {
				reason = p.Summary
			}
			stockSHA, existed := stockHashOf(stock, item.To)
			entry := delta.Entry{
				Path: item.To, Verb: delta.VerbAdded, Patch: p.ID, Status: p.Status,
				SHA256: newSum, Size: int64(len(data)), Origin: toDeltaOrigin(item.Origin),
				Reason: reason, Mode: fmt.Sprintf("%04o", mode), Owner: owner, Flags: item.Flags,
			}
			if existed {
				entry.Verb = delta.VerbReplaced
				entry.StockSHA256 = stockSHA
			}
			if err := ledger.Record(partOf(item.To), entry); err != nil {
				return nil, fmt.Errorf("%s: record delta for %s: %w", p.ID, item.To, err)
			}
		}
	}
	if len(archiveDirs) > 0 {
		dirs := make([]ResolvedDir, 0, len(archiveDirs))
		for _, d := range archiveDirs {
			dirs = append(dirs, d)
		}
		// Apply deepest directories first so restrictive modes (e.g. 0700 or 0555)
		// on a parent never block setting attributes on its children.
		sort.Slice(dirs, func(i, j int) bool {
			di := strings.Count(dirs[i].Path, "/")
			dj := strings.Count(dirs[j].Path, "/")
			if di != dj {
				return di > dj
			}
			return dirs[i].Path < dirs[j].Path
		})
		for _, d := range dirs {
			if err := applyDirAttrs(top, d.Path, d.Mode, d.Owner, attrs); err != nil {
				return nil, fmt.Errorf("%s: archive dir %s: %w", p.ID, d.Path, err)
			}
		}
	}

	// 3. Group 1 edit ops (confined read, apply, atomic replace with BSD flags & owners).
	const maxEditInput = 512 << 20
	for _, ed := range p.Edit {
		var input []byte
		var err error
		if ed.InputFrom != "" {
			if src == nil {
				return nil, fmt.Errorf("%s: edit %s input_from %q requires a SourceResolver", p.ID, ed.Path, ed.InputFrom)
			}
			input, err = src.Resolve(ed.InputFrom)
			if err != nil {
				return nil, fmt.Errorf("%s: resolve edit input %s (%s): %w", p.ID, ed.Path, ed.InputFrom, err)
			}
		} else {
			input, err = readFileInside(top, ed.Path, maxEditInput)
			if err != nil {
				return nil, fmt.Errorf("%s: read edit target %s: %w", p.ID, ed.Path, err)
			}
		}
		var entitlements []byte
		if ed.Sign != nil && len(ed.Sign.EntitlementsFrom) > 0 {
			kind := ed.Sign.EntitlementsFrom["kind"]
			refPath := ed.Sign.EntitlementsFrom["path"]
			if kind != "" && refPath != "" {
				if src == nil {
					return nil, fmt.Errorf("%s: edit %s entitlements_from requires a SourceResolver", p.ID, ed.Path)
				}
				entitlements, err = src.Resolve(kind + ":" + refPath)
				if err != nil {
					return nil, fmt.Errorf("%s: resolve entitlements %s:%s for %s: %w", p.ID, kind, refPath, ed.Path, err)
				}
			}
		}
		_, output, _, err := ApplyEditTarget(ctx, p.ID, ed, input, entitlements)
		if err != nil {
			return nil, fmt.Errorf("%s: edit %s: %w", p.ID, ed.Path, err)
		}
		mode := uint32(0o644)
		if n, nerr := vol.Inside(top, ed.Path); nerr == nil {
			if st, serr := n.Lstat(); serr == nil {
				mode = uint32(st.Mode) & 0o7777
			}
			n.Close()
		}
		var ownerStr string
		var flags []string
		if ed.Install != nil {
			if ed.Install.Mode != "" {
				mode = uint32(parseMode(ed.Install.Mode, os.FileMode(mode)))
			}
			ownerStr, flags = ed.Install.Owner, ed.Install.Flags
		}
		if err := writeFileAtomic(ctx, top, ed.Path, output, mode, ownerStr, flags, attrs); err != nil {
			return nil, fmt.Errorf("%s: write edited %s: %w", p.ID, ed.Path, err)
		}
		report.Edited = append(report.Edited, ed.Path)

		if ledger != nil {
			stockSHA, existed := stockHashOf(stock, ed.Path)
			verb := delta.VerbModified
			if !existed {
				if stock != nil {
					// File was absent in stock (e.g. edited from a donor input): net diff from stock is added.
					verb = delta.VerbAdded
					stockSHA = ""
				} else {
					stockSHA = work.SHA256(input)
				}
			}
			opLabels := make([]string, 0, len(ed.Ops))
			reasons := make([]string, 0, len(ed.Ops))
			for _, op := range ed.Ops {
				opLabels = append(opLabels, op.Op+":"+op.ID)
				reasons = append(reasons, op.Reason)
			}
			entry := delta.Entry{
				Path:        ed.Path,
				Verb:        verb,
				Patch:       p.ID,
				Status:      p.Status,
				StockSHA256: stockSHA,
				SHA256:      work.SHA256(output),
				Size:        int64(len(output)),
				Ops:         opLabels,
				Origin:      toDeltaOrigin(ed.Origin),
				Reason:      strings.Join(reasons, "; "),
				Mode:        fmt.Sprintf("%04o", mode),
				Owner:       ownerStr,
				Flags:       flags,
			}
			if err := ledger.Record(partOf(ed.Path), entry); err != nil {
				return nil, fmt.Errorf("%s: record delta for %s: %w", p.ID, ed.Path, err)
			}
		}
	}

	// 4. Group 1 remove ops (confined unlink, clearing lock flags if needed).
	for _, rm := range p.Remove {
		var beforeSHA string
		if data, err := readFileInside(top, rm.Path, maxEditInput); err == nil {
			beforeSHA = work.SHA256(data)
		}
		if _, err := removeInside(top, rm.Path, attrs); err != nil {
			return nil, fmt.Errorf("%s: remove %s: %w", p.ID, rm.Path, err)
		}
		report.Removed = append(report.Removed, rm.Path)

		if ledger != nil {
			stockSHA, existed := stockHashOf(stock, rm.Path)
			if !existed {
				stockSHA = beforeSHA
			}
			if stockSHA != "" {
				if err := ledger.Record(partOf(rm.Path), delta.Entry{
					Path:        rm.Path,
					Verb:        delta.VerbRemoved,
					Patch:       p.ID,
					Status:      p.Status,
					StockSHA256: stockSHA,
					Reason:      rm.Reason,
				}); err != nil {
					return nil, fmt.Errorf("%s: record remove delta for %s: %w", p.ID, rm.Path, err)
				}
			}
		}
	}

	return report, nil
}

func stockHashOf(stock *delta.StockManifest, relPath string) (string, bool) {
	if stock == nil {
		return "", false
	}
	f, ok := stock.Lookup(relPath)
	if !ok {
		return "", false
	}
	return f.SHA256, true
}

func parseMode(s string, fallback os.FileMode) os.FileMode {
	if s == "" {
		return fallback
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return fallback
	}
	return os.FileMode(v)
}

func applyCPIOInstall(ctx context.Context, root string, item InstallItem, src SourceResolver, unpacked map[string]string, attrs *targetAttrs) ([]string, error) {
	ar, ok := src.(ArchiveSourceResolver)
	if !ok {
		return nil, fmt.Errorf("cpio unpack %q requires an ArchiveSourceResolver", item.From)
	}
	archPath, member, ok := ar.ArchivePath(item.From)
	if !ok {
		return nil, fmt.Errorf("cannot locate cpio archive for %q", item.From)
	}
	dir, have := unpacked[archPath]
	if !have {
		tmp, err := os.MkdirTemp("", "hao-cpio-*")
		if err != nil {
			return nil, err
		}
		if out, err := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", archPath, tmp).CombinedOutput(); err != nil {
			_ = os.RemoveAll(tmp)
			return nil, fmt.Errorf("ditto -x %s: %w: %s", archPath, err, strings.TrimSpace(string(out)))
		}
		unpacked[archPath] = tmp
		dir = tmp
	}
	cleanMember := strings.TrimLeft(filepath.ToSlash(member), "/")
	cleanTo := strings.TrimLeft(filepath.ToSlash(item.To), "/")
	if err := CheckRelPath(cleanMember); err != nil {
		return nil, err
	}
	if err := CheckRelPath(cleanTo); err != nil {
		return nil, err
	}
	srcPath := filepath.Join(dir, filepath.FromSlash(cleanMember))
	dstPath := filepath.Join(root, filepath.FromSlash(cleanTo))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return nil, err
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/ditto", srcPath, dstPath).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ditto %s -> %s: %w: %s", cleanMember, cleanTo, err, strings.TrimSpace(string(out)))
	}
	for _, ex := range item.Exclude {
		exClean := strings.TrimLeft(filepath.ToSlash(ex), "/")
		if exClean != "" && !strings.Contains(exClean, "..") {
			_ = os.RemoveAll(filepath.Join(dstPath, filepath.FromSlash(exClean)))
		}
	}
	for _, xa := range item.DropXattrs {
		if xa != "" {
			_ = exec.CommandContext(ctx, "/usr/bin/xattr", "-r", "-d", xa, dstPath).Run()
		}
	}
	if attrs != nil && attrs.privileged {
		uid, gid, err := attrs.resolveOwner(item.Owner)
		if err == nil {
			_ = exec.CommandContext(ctx, "/usr/sbin/chown", "-Rh", fmt.Sprintf("%d:%d", uid, gid), dstPath).Run()
		}
	}
	var installed []string
	walkErr := filepath.WalkDir(srcPath, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, rerr := filepath.Rel(srcPath, p)
		if rerr != nil {
			return rerr
		}
		var targetRel string
		if rel == "." {
			targetRel = cleanTo
		} else {
			targetRel = filepath.ToSlash(filepath.Join(cleanTo, rel))
		}
		if _, serr := os.Lstat(filepath.Join(root, filepath.FromSlash(targetRel))); serr == nil {
			installed = append(installed, targetRel)
		}
		return nil
	})
	return installed, walkErr
}
