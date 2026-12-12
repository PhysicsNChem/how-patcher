package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/diskio"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
)

const (
	cryptexVersionPlist = "System/Library/CoreServices/SystemVersion.plist"
	cryptexOSWorkName   = ".golden-gate-os.dmg"
	cryptexAppWorkName  = ".golden-gate-app.dmg"
	cryptexUnlocked     = "noschg,nouchg,norestricted"
)

// CryptexToolRunner executes macOS volume helper tools (/usr/bin/ditto, /bin/cp, /usr/bin/chflags).
// Nil defaults to direct exec.CommandContext.
type CryptexToolRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func runCryptexTool(ctx context.Context, run CryptexToolRunner, name string, args ...string) ([]byte, error) {
	if run != nil {
		return run(ctx, name, args...)
	}
	c := exec.CommandContext(ctx, name, args...)
	b, err := c.Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return nil, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(ee.Stderr)))
	}
	return b, err
}

func unlockAndRemove(ctx context.Context, run CryptexToolRunner, target string) error {
	st, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	flag := "-RP"
	if st.Mode()&os.ModeSymlink != 0 {
		flag = "-h"
	}
	if _, err := runCryptexTool(ctx, run, "/usr/bin/chflags", flag, cryptexUnlocked, target); err != nil {
		return err
	}
	return os.RemoveAll(target)
}

// ApplyCryptexPreparePlan applies pure OpCryptexSeal's prepare outputs onto mounted
// Preboot and System volumes: enabling ownership on Preboot, copying SystemVersion.plist
// to the declared Preboot paths, and installing the staged golden-gate-userspace.json via ApplyDelta.
func ApplyCryptexPreparePlan(
	ctx context.Context,
	stageDir, sysMount, preMount, preDev string,
	dmg diskio.DMG,
	run CryptexToolRunner,
	plan *producer.CryptexPreparePlan,
	d *delta.Delta,
	led *delta.Ledger,
	recipe string,
) error {
	if plan == nil {
		return errors.New("apply cryptex prepare plan: nil plan")
	}
	if !fs.ValidPath(plan.Group) || plan.Group == "." || strings.Contains(plan.Group, "/") {
		return fmt.Errorf("apply cryptex prepare plan: invalid Preboot group %q", plan.Group)
	}
	current := filepath.Join(preMount, plan.Group, "cryptex1/current")
	if st, err := os.Stat(current); err != nil || !st.IsDir() {
		return fmt.Errorf("%s: Preboot has no cryptex folder for this volume group", current)
	}
	if dmg != nil && preDev != "" {
		if err := dmg.EnableOwnership(ctx, preDev); err != nil {
			return err
		}
	}
	srcVersion := filepath.Join(sysMount, filepath.FromSlash(cryptexVersionPlist))
	for _, rel := range plan.PrebootVersionTargets {
		clean := strings.TrimPrefix(filepath.ToSlash(rel), "/")
		if !delta.PlainPath(clean) {
			return fmt.Errorf("apply cryptex prepare plan: unsafe Preboot target %q", rel)
		}
		target := filepath.Join(preMount, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := unlockAndRemove(ctx, run, target); err != nil {
			return err
		}
		if _, err := runCryptexTool(ctx, run, "/usr/bin/ditto", srcVersion, target); err != nil {
			return err
		}
	}
	return ApplyDelta(ctx, stageDir, sysMount, d, led, recipe)
}

// ApplyCryptexSealPlan applies pure OpCryptexSeal's staged outputs onto mounted Preboot,
// System, and Data volumes. Disk exclusively owns Preboot image swap, Rosetta alias creation,
// System record installation / provider file retirement, and Data manifest installation.
func ApplyCryptexSealPlan(
	ctx context.Context,
	rep *work.Report,
	stageDir, sysMount, preMount, preDev, dataMount, dataDev string,
	dmg diskio.DMG,
	run CryptexToolRunner,
	plan *producer.CryptexSealPlan,
	d *delta.Delta,
	led *delta.Ledger,
	recipe string,
) error {
	if plan == nil {
		return errors.New("apply cryptex seal plan: nil plan")
	}
	if !fs.ValidPath(plan.Group) || plan.Group == "." || strings.Contains(plan.Group, "/") {
		return fmt.Errorf("apply cryptex seal plan: invalid Preboot group %q", plan.Group)
	}
	if !delta.PlainPath(plan.OSImageStage) || !delta.PlainPath(plan.AppImageStage) {
		return fmt.Errorf("apply cryptex seal plan: unsafe staged image path (%q, %q)", plan.OSImageStage, plan.AppImageStage)
	}
	for _, dev := range []string{preDev, dataDev} {
		if dmg != nil && dev != "" {
			if err := dmg.EnableOwnership(ctx, dev); err != nil {
				return err
			}
		}
	}
	preRoot, err := os.OpenRoot(preMount)
	if err != nil {
		return err
	}
	defer preRoot.Close()

	currentRel := path.Join(plan.Group, "cryptex1/current")
	currentAbs := filepath.Join(preMount, filepath.FromSlash(currentRel))
	if st, err := os.Stat(currentAbs); err != nil || !st.IsDir() {
		return fmt.Errorf("%s: Preboot has no cryptex folder for this volume group", currentAbs)
	}

	osWork := filepath.Join(currentAbs, cryptexOSWorkName)
	appWork := filepath.Join(currentAbs, cryptexAppWorkName)
	placed := false
	defer func() {
		if !placed {
			_ = unlockAndRemove(context.WithoutCancel(ctx), run, osWork)
			_ = unlockAndRemove(context.WithoutCancel(ctx), run, appWork)
		}
	}()
	if err := unlockAndRemove(ctx, run, osWork); err != nil {
		return err
	}
	if err := unlockAndRemove(ctx, run, appWork); err != nil {
		return err
	}
	if err := copyPlainStagedFile(ctx, rep, filepath.Join(stageDir, filepath.FromSlash(plan.OSImageStage)), osWork, 0o600); err != nil {
		return err
	}
	if err := copyPlainStagedFile(ctx, rep, filepath.Join(stageDir, filepath.FromSlash(plan.AppImageStage)), appWork, 0o600); err != nil {
		return err
	}
	if err := placePrebootCryptexImages(ctx, preRoot, plan.Group, run, &placed); err != nil {
		return err
	}
	if err := ApplyDelta(ctx, stageDir, sysMount, d, led, recipe); err != nil {
		return err
	}
	if len(plan.DataWrites) > 0 {
		if dataMount == "" {
			return errors.New("apply cryptex seal plan: Data mount is required for staged Data writes")
		}
		for _, rel := range plan.DataWrites {
			clean := strings.TrimPrefix(filepath.ToSlash(rel), "/")
			if !delta.PlainPath(clean) {
				return fmt.Errorf("apply cryptex seal plan: unsafe Data path %q", rel)
			}
			src := filepath.Join(stageDir, "data", filepath.FromSlash(clean))
			raw, err := os.ReadFile(src)
			if err != nil {
				return fmt.Errorf("apply cryptex seal plan: read staged Data %s: %w", clean, err)
			}
			dst := filepath.Join(dataMount, filepath.FromSlash(clean))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := writeFileAtomic(dst, raw, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyPlainStagedFile(ctx context.Context, rep *work.Report, src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	var count func(int64)
	if rep != nil {
		count = rep.Add
	}
	_, err = work.Copy(ctx, out, in, count)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

func ensureRosettaCacheAlias(pre *os.Root) error {
	const dir = "Cryptexes/Rosetta/System/Library"
	const link = dir + "/dyld"
	const target = "../../../OS/System/Library/dyld"
	st, err := pre.Lstat(link)
	if err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			got, rerr := pre.Readlink(link)
			if rerr == nil && got == target {
				return nil
			}
		}
		return errors.New("unexpected Rosetta cache directory or link")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := pre.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return pre.Symlink(target, link)
}

func placePrebootCryptexImages(ctx context.Context, pre *os.Root, group string, run CryptexToolRunner, placed *bool) error {
	current := path.Join(group, "cryptex1/current")
	dir, err := pre.OpenRoot(current)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, p := range []string{cryptexOSWorkName, cryptexAppWorkName} {
		st, err := dir.Lstat(p)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("expected finished image at %s", p)
		}
	}
	if err := ensureRosettaCacheAlias(pre); err != nil {
		return err
	}
	const clone = ".hao-install-clone.dmg"
	if err := dir.Remove(clone); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	mount := filepath.Join(pre.Name(), current)
	if _, err := runCryptexTool(ctx, run, "/bin/cp", "-c", filepath.Join(mount, cryptexOSWorkName), filepath.Join(mount, clone)); err != nil {
		return err
	}
	defer dir.Remove(clone)
	for _, p := range []string{"os.dmg", "os.clone.dmg", "app.dmg"} {
		st, err := dir.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("unexpected existing cryptex file %s", p)
		}
		if _, err := runCryptexTool(ctx, run, "/usr/bin/chflags", cryptexUnlocked, filepath.Join(mount, p)); err != nil {
			return err
		}
	}
	for _, pair := range [][2]string{{cryptexOSWorkName, "os.dmg"}, {clone, "os.clone.dmg"}, {cryptexAppWorkName, "app.dmg"}} {
		if err := dir.Rename(pair[0], pair[1]); err != nil {
			return err
		}
		*placed = true
	}
	return nil
}

var _ io.Reader = (*os.File)(nil)
