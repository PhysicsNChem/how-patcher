package image

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/work"
)

// PartForVolumePath maps a volume key + relative path onto one of the 7 independent parts
// (system, kernel, cryptex, data, preboot, recovery, efi).
func PartForVolumePath(volume, relPath string) delta.Part {
	clean := strings.TrimLeft(filepath.ToSlash(relPath), "/")
	switch volume {
	case "esp", "efi":
		return delta.PartEFI
	case "data":
		return delta.PartData
	case "preboot":
		return delta.PartPreboot
	case "recovery":
		return delta.PartRecovery
	case "system":
		switch {
		case clean == "System/Library/Kernels" || strings.HasPrefix(clean, "System/Library/Kernels/"),
			clean == "System/Library/KernelCollections" || strings.HasPrefix(clean, "System/Library/KernelCollections/"):
			return delta.PartKernel
		case clean == "System/Volumes/Preboot/Cryptexes" || strings.HasPrefix(clean, "System/Volumes/Preboot/Cryptexes/"):
			return delta.PartCryptex
		default:
			return delta.PartSystem
		}
	default:
		return delta.PartSystem
	}
}

// OpenReadOnlyView exposes a mounted volume directory through core's read-only artifact.View contract.
func OpenReadOnlyView(name, dir string) (*artifact.DirView, error) {
	return artifact.OpenDirView(name, dir)
}

// ApplyDelta applies a pure producer's staged outputs (stageDir) described by d onto mountRoot
// and records every applied mutation into led (when non-nil). Disk exclusively owns mounted
// volume mutation so pure producers never write outside their private StageDir.
func ApplyDelta(ctx context.Context, stageDir, mountRoot string, d *delta.Delta, led *delta.Ledger, patchName string) error {
	if d == nil || len(d.Entries) == 0 {
		return nil
	}
	if mountRoot == "" {
		return fmt.Errorf("apply delta %s: empty mount root", d.Part)
	}
	for _, e := range d.Entries {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		rel := strings.TrimPrefix(filepath.ToSlash(e.Path), "/")
		if !delta.PlainPath(rel) {
			return fmt.Errorf("apply delta %s: unsafe path %q", d.Part, e.Path)
		}
		dst := filepath.Join(mountRoot, filepath.FromSlash(rel))
		pName := e.Patch
		if pName == "" {
			pName = patchName
		}
		reason := e.Reason
		if reason == "" {
			reason = "pure producer " + pName
		}
		status := e.Status
		if status == "" {
			status = delta.StatusTested
		}
		if e.Verb == delta.VerbRemoved {
			_ = syscall.Chflags(dst, 0)
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("apply delta %s: remove %s: %w", d.Part, rel, err)
			}
			if led != nil {
				if err := led.RecordRemove(d.Part, rel, pName, reason, status); err != nil {
					return err
				}
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("apply delta %s: mkdir %s: %w", d.Part, rel, err)
		}
		if e.EffectiveKind() == delta.KindSymlink {
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("apply delta %s: replace symlink %s: %w", d.Part, rel, err)
			}
			if err := os.Symlink(e.Target, dst); err != nil {
				return fmt.Errorf("apply delta %s: symlink %s: %w", d.Part, rel, err)
			}
			if led != nil {
				if err := led.RecordInstall(d.Part, delta.Entry{
					Path: rel, Kind: delta.KindSymlink, Target: e.Target,
					Patch: pName, Status: status, Reason: reason, Ops: e.Ops, Origin: e.Origin,
				}); err != nil {
					return err
				}
			}
			continue
		}
		if stageDir == "" {
			return fmt.Errorf("apply delta %s: stageDir required for file %s", d.Part, rel)
		}
		src := filepath.Join(stageDir, filepath.FromSlash(rel))
		raw, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("apply delta %s: read staged %s: %w", d.Part, rel, err)
		}
		sum := work.SHA256(raw)
		if e.SHA256 != "" && e.SHA256 != sum {
			return fmt.Errorf("apply delta %s: staged %s sha256 %s != declared %s", d.Part, rel, sum, e.SHA256)
		}
		mode := parseDeltaMode(e.Mode, 0o644)
		if err := writeFileAtomic(dst, raw, mode); err != nil {
			return fmt.Errorf("apply delta %s: write %s: %w", d.Part, rel, err)
		}
		if led != nil {
			st, err := os.Lstat(dst)
			if err != nil {
				return err
			}
			if err := led.RecordInstall(d.Part, delta.Entry{
				Path: rel, Kind: delta.KindFile, SHA256: sum, Size: int64(len(raw)),
				Mode: delta.PermissionMode(st.Mode()), Patch: pName, Status: status,
				Reason: reason, Ops: e.Ops, Origin: e.Origin,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// CleanAppleDouble removes FAT32 AppleDouble sidecar files (._*) created by macOS on dir.
func CleanAppleDouble(ctx context.Context, dir string) error {
	if dir == "" {
		return nil
	}
	var junk []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if cerr := context.Cause(ctx); cerr != nil {
			return cerr
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), "._") {
			junk = append(junk, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range junk {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func parseDeltaMode(s string, fallback fs.FileMode) fs.FileMode {
	if s == "" {
		return fallback
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return fallback
	}
	m := fs.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if v&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if v&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

func writeFileAtomic(dst string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".hao-apply-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

// VerifyPartCheckpoint enforces the "Zero Unexplained Diffs From Stock" invariant for one part root
// against its pristine stock manifest and the accumulated ledger.
func VerifyPartCheckpoint(ctx context.Context, stock *delta.StockManifest, partRoot string, led *delta.Ledger) (*delta.CheckpointReport, error) {
	if stock == nil {
		return nil, fmt.Errorf("stock manifest is required for checkpoint verification")
	}
	if led == nil {
		return nil, fmt.Errorf("delta ledger is required for checkpoint verification")
	}
	d, err := led.Build(stock.Part)
	if err != nil {
		return nil, err
	}
	return delta.VerifyRoot(ctx, stock, partRoot, delta.DefaultIgnorePrefixes, d)
}
