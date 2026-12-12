package assemble

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/work"
	"howett.net/plist"
)

const (
	devRecoveryPatchID    = "dev-access"
	devRecoveryMinKernel  = "25.0.0"
	devRecoveryMaxKernel  = "25.99.99"
	devRecoveryCacheSub   = "dev-recovery-v1"
	devRecoveryMaxCached  = 2
)

type devRecoveryFile struct {
	rel  string // path inside BaseSystem ("macOS Base System")
	mode os.FileMode
	data []byte
}

type devRecoveryKext struct {
	bundle string // e.g. "AppleIntelFramebufferCapri.kext"
	srcDir string // absolute path to source .kext directory
}

// hasDevAccess reports whether this assembly includes the dev-access post patch.
func (a *assembler) hasDevAccess() bool {
	if a.schema3Patch(devRecoveryPatchID) != nil {
		return true
	}
	for _, it := range a.items["posts"] {
		if it.recipe == devRecoveryPatchID {
			return true
		}
	}
	return false
}

// applyDevRecovery overlays dev SSH and push tools into the image's local Tahoe Recovery
// BaseSystem.dmg and configures OpenCore on the ESP to boot it (DmgLoading=Any,
// HideAuxiliary=false, plus Darwin 25-only display/Ethernet/HID kexts matching rec-display-ethernet
// and rec-bluetooth-input). Only runs on dev builds that include dev-access.
func (a *assembler) applyDevRecovery(ctx context.Context) error {
	if !a.hasDevAccess() {
		return nil
	}
	if a.mounts["esp"] != "" {
		if err := a.applyDevRecoveryESP(ctx); err != nil {
			return fmt.Errorf("dev recovery ESP: %w", err)
		}
	}
	if a.mounts["recovery"] != "" && a.group != "" {
		if err := a.applyDevRecoveryBaseSystem(ctx); err != nil {
			return fmt.Errorf("dev recovery BaseSystem: %w", err)
		}
	}
	return nil
}

// applyDevRecoveryESP adds Darwin 25-scoped HD 4000 / Ethernet / HID kexts to EFI/OC/Kexts/
// and updates EFI/OC/config.plist (DmgLoading=Any, HideAuxiliary=false, Kernel.Add entries),
// recording every added/modified file in the PartEFI delta ledger.
func (a *assembler) applyDevRecoveryESP(ctx context.Context) error {
	espMount := a.mounts["esp"]
	cfgRel := "EFI/OC/config.plist"
	cfgPath := filepath.Join(espMount, filepath.FromSlash(cfgRel))
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // assembly without OpenCore on ESP (e.g. blank)
		}
		return err
	}

	kexts := a.collectDevRecoveryKexts()
	var addedEntries []map[string]any
	for _, k := range kexts {
		dstKext := filepath.Join(espMount, "EFI", "OC", "Kexts", k.bundle)
		if _, err := os.Stat(dstKext); err == nil {
			continue // already on ESP
		}
		info, err := readKextInfo(k.srcDir)
		if err != nil {
			return fmt.Errorf("read %s Info.plist: %w", k.bundle, err)
		}
		if err := a.copyKextToESP(ctx, espMount, k.bundle, k.srcDir); err != nil {
			return fmt.Errorf("copy %s to ESP: %w", k.bundle, err)
		}
		execPath := ""
		if info.executable != "" {
			execPath = "Contents/MacOS/" + info.executable
		}
		addedEntries = append(addedEntries, map[string]any{
			"Arch":           "x86_64",
			"BundlePath":     k.bundle,
			"Comment":        "hao dev Recovery: " + info.bundleID,
			"Enabled":        true,
			"ExecutablePath": execPath,
			"MaxKernel":      devRecoveryMaxKernel,
			"MinKernel":      devRecoveryMinKernel,
			"PlistPath":      "Contents/Info.plist",
		})
	}

	updated, err := patchOpenCoreForDevRecovery(raw, addedEntries)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, updated, 0o644); err != nil {
		return err
	}
	if a.deltas != nil {
		if err := a.deltas.RecordInstall(delta.PartEFI, delta.Entry{
			Path:   cfgRel,
			Patch:  devRecoveryPatchID,
			Status: delta.StatusDev,
			SHA256: work.SHA256(updated),
			Size:   int64(len(updated)),
			Ops:    []string{"opencore.set:dev-recovery-dmg-loading", "opencore.kernel-add:dev-recovery-kexts"},
			Origin: &delta.Origin{Kind: "hao", Name: devRecoveryPatchID, Note: "dev Recovery DmgLoading=Any, HideAuxiliary=false, Darwin 25 kexts"},
			Reason: "allow OpenCore to boot dev SSH Recovery BaseSystem.dmg with Darwin 25 display/Ethernet/HID drivers",
			Mode:   "0644",
		}); err != nil {
			return fmt.Errorf("record ESP config.plist delta: %w", err)
		}
		if err := a.writeDeltas(); err != nil {
			return err
		}
	}
	a.cmd.say(fmt.Sprintf("dev-recovery: ESP configured (DmgLoading=Any, HideAuxiliary=false, +%d Darwin 25 kexts)", len(addedEntries)))
	return nil
}

func (a *assembler) collectDevRecoveryKexts() []devRecoveryKext {
	var out []devRecoveryKext
	addIfDir := func(bundle, src string) {
		if src == "" {
			return
		}
		if st, err := os.Stat(filepath.Join(src, "Contents", "Info.plist")); err == nil && !st.IsDir() {
			out = append(out, devRecoveryKext{bundle: bundle, srcDir: src})
		}
	}
	// Display / HD 4000 Metal kexts (same as rec-display-ethernet) when oclp_hardware is staged.
	if a.config.Hardware != nil && a.config.Hardware.Artifact != "" {
		ivb := filepath.Join(a.config.Hardware.Artifact, "payload", "11.7.10-23.4", "System", "Library", "Extensions")
		addIfDir("AppleIntelFramebufferCapri.kext", filepath.Join(ivb, "AppleIntelFramebufferCapri.kext"))
		addIfDir("AppleIntelHD4000Graphics.kext", filepath.Join(ivb, "AppleIntelHD4000Graphics.kext"))
	}
	// Built-in Broadcom Ethernet + USB/Bluetooth HID kexts from KDK (same as rec-display-ethernet + rec-bluetooth-input).
	if a.config.KDK != "" {
		sle := filepath.Join(a.config.KDK, "System", "Library", "Extensions")
		addIfDir("AppleBCM5701Ethernet.kext", filepath.Join(sle, "IONetworkingFamily.kext", "Contents", "PlugIns", "AppleBCM5701Ethernet.kext"))
		addIfDir("IOHIDEventDriver.kext", filepath.Join(sle, "IOHIDFamily.kext", "Contents", "PlugIns", "IOHIDEventDriver.kext"))
		addIfDir("AppleHIDKeyboard.kext", filepath.Join(sle, "AppleHIDKeyboard.kext"))
		addIfDir("AppleHIDMouse.kext", filepath.Join(sle, "AppleHIDMouse.kext"))
		addIfDir("IOBluetoothHIDDriver.kext", filepath.Join(sle, "IOBluetoothHIDDriver.kext"))
		addIfDir("AppleMultitouchDriver.kext", filepath.Join(sle, "AppleMultitouchDriver.kext"))
		addIfDir("AppleBluetoothMultitouch.kext", filepath.Join(sle, "AppleBluetoothMultitouch.kext"))
	}
	return out
}

type kextInfo struct {
	bundleID   string
	executable string
}

func readKextInfo(kextDir string) (kextInfo, error) {
	raw, err := os.ReadFile(filepath.Join(kextDir, "Contents", "Info.plist"))
	if err != nil {
		return kextInfo{}, err
	}
	var doc map[string]any
	if _, err := plist.Unmarshal(raw, &doc); err != nil {
		return kextInfo{}, err
	}
	id, _ := doc["CFBundleIdentifier"].(string)
	execName, _ := doc["CFBundleExecutable"].(string)
	if id == "" {
		id = filepath.Base(kextDir)
	}
	return kextInfo{bundleID: id, executable: execName}, nil
}

func (a *assembler) copyKextToESP(ctx context.Context, espMount, bundle, srcDir string) error {
	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		base := d.Name()
		if base == ".DS_Store" || strings.HasPrefix(base, "._") {
			return nil
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		espRel := path.Join("EFI/OC/Kexts", bundle, filepath.ToSlash(rel))
		dst := filepath.Join(espMount, filepath.FromSlash(espRel))
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil // FAT ESP carries regular files only
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return err
		}
		if a.deltas != nil {
			if err := a.deltas.RecordInstall(delta.PartEFI, delta.Entry{
				Path:   espRel,
				Patch:  devRecoveryPatchID,
				Status: delta.StatusDev,
				SHA256: work.SHA256(data),
				Size:   int64(len(data)),
				Origin: &delta.Origin{Kind: "hao", Name: devRecoveryPatchID, Note: "Darwin 25 dev Recovery kext: " + bundle},
				Reason: "provide display/Ethernet/HID drivers in dev Recovery (Darwin 25 only)",
				Mode:   "0644",
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func patchOpenCoreForDevRecovery(raw []byte, newKexts []map[string]any) ([]byte, error) {
	var cfg map[string]any
	if _, err := plist.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse OpenCore config.plist: %w", err)
	}
	misc, ok := cfg["Misc"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("OpenCore config.plist missing Misc")
	}
	sec, ok := misc["Security"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("OpenCore config.plist missing Misc/Security")
	}
	sec["DmgLoading"] = "Any"
	if boot, ok := misc["Boot"].(map[string]any); ok {
		boot["HideAuxiliary"] = false
	}

	if len(newKexts) > 0 {
		kernel, ok := cfg["Kernel"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("OpenCore config.plist missing Kernel")
		}
		existing, _ := kernel["Add"].([]any)
		have := map[string]bool{}
		for _, item := range existing {
			if m, ok := item.(map[string]any); ok {
				if bp, ok := m["BundlePath"].(string); ok {
					have[bp] = true
				}
			}
		}
		for _, k := range newKexts {
			bp, _ := k["BundlePath"].(string)
			if bp != "" && !have[bp] {
				existing = append(existing, k)
				have[bp] = true
			}
		}
		kernel["Add"] = existing
	}
	return plist.MarshalIndent(cfg, plist.XMLFormat, "\t")
}

func (a *assembler) applyDevRecoveryBaseSystem(ctx context.Context) error {
	recGroupDir := filepath.Join(a.mounts["recovery"], a.group)
	baseDmg := filepath.Join(recGroupDir, "BaseSystem.dmg")
	if _, err := os.Stat(baseDmg); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	files, err := a.collectDevRecoveryFiles()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}

	cacheKey, err := devRecoveryCacheKey(ctx, baseDmg, files)
	if err != nil {
		return err
	}
	var cachePath string
	if a.build != nil && a.build.BaseCacheDir != "" {
		cacheDir := filepath.Join(a.build.BaseCacheDir, devRecoveryCacheSub)
		cachePath = filepath.Join(cacheDir, "basesystem-"+cacheKey[:16]+".dmg")
		if _, err := os.Stat(cachePath); err == nil {
			a.cmd.say(fmt.Sprintf("dev-recovery: BaseSystem cache hit (%s)", filepath.Base(cachePath)))
			if err := copyFileExact(cachePath, baseDmg); err != nil {
				return fmt.Errorf("copy cached dev BaseSystem.dmg: %w", err)
			}
			return a.finishDevRecoveryVolume(ctx, recGroupDir, baseDmg)
		}
	}

	tmpDir, err := os.MkdirTemp(a.work, "dev-recovery-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	rwDmg := filepath.Join(tmpDir, "writable.dmg")
	if err := a.cmd.run(ctx, "hdiutil", "convert", baseDmg, "-format", "UDRW", "-o", rwDmg); err != nil {
		return fmt.Errorf("convert BaseSystem.dmg to UDRW: %w", err)
	}
	mnt := filepath.Join(tmpDir, "mnt")
	if err := os.MkdirAll(mnt, 0o700); err != nil {
		return err
	}
	wholeDev, err := a.attachDevRecoveryWritable(ctx, rwDmg, mnt)
	if err != nil {
		return err
	}
	overlayErr := writeDevRecoveryOverlay(mnt, files)
	detachErr := a.detachDevRecovery(ctx, wholeDev, mnt)
	if overlayErr != nil {
		return overlayErr
	}
	if detachErr != nil {
		return detachErr
	}

	outDmg := filepath.Join(tmpDir, "BaseSystem.dmg")
	if err := a.cmd.run(ctx, "hdiutil", "convert", rwDmg, "-format", "UDZO", "-imagekey", "zlib-level=6", "-o", outDmg); err != nil {
		return fmt.Errorf("repack dev BaseSystem.dmg: %w", err)
	}
	if cachePath != "" {
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err == nil {
			tmpCache := cachePath + ".tmp"
			if cerr := copyFileExact(outDmg, tmpCache); cerr == nil {
				if os.Rename(tmpCache, cachePath) == nil {
					pruneDevRecoveryCache(filepath.Dir(cachePath), filepath.Base(cachePath), devRecoveryMaxCached)
				} else {
					_ = os.Remove(tmpCache)
				}
			}
		}
	}
	if err := copyFileExact(outDmg, baseDmg); err != nil {
		return fmt.Errorf("install dev BaseSystem.dmg: %w", err)
	}
	a.cmd.say(fmt.Sprintf("dev-recovery: BaseSystem.dmg overlaid with %d dev SSH/push files", len(files)))
	return a.finishDevRecoveryVolume(ctx, recGroupDir, baseDmg)
}

func (a *assembler) finishDevRecoveryVolume(ctx context.Context, recGroupDir, baseDmg string) error {
	chunklist := filepath.Join(recGroupDir, "BaseSystem.chunklist")
	removedChunklist := false
	if _, err := os.Stat(chunklist); err == nil {
		if err := os.Remove(chunklist); err != nil {
			return fmt.Errorf("remove stale BaseSystem.chunklist: %w", err)
		}
		removedChunklist = true
	}
	if a.deltas != nil {
		sum, err := work.HashFile(ctx, nil, baseDmg, nil)
		if err != nil {
			return err
		}
		st, err := os.Stat(baseDmg)
		if err != nil {
			return err
		}
		dmgRel := path.Join(a.group, "BaseSystem.dmg")
		if err := a.deltas.RecordInstall(delta.PartRecovery, delta.Entry{
			Path:   dmgRel,
			Patch:  devRecoveryPatchID,
			Status: delta.StatusDev,
			SHA256: sum,
			Size:   st.Size(),
			Origin: &delta.Origin{Kind: "hao", Name: devRecoveryPatchID, Note: "dev Recovery BaseSystem.dmg with SSH and push tools"},
			Reason: "enable root SSH and 2.5GbE ssdinstall/fl directly from local dev Recovery",
			Mode:   "0644",
		}); err != nil {
			return err
		}
		if removedChunklist {
			if err := a.deltas.RecordRemove(delta.PartRecovery, path.Join(a.group, "BaseSystem.chunklist"), devRecoveryPatchID,
				"remove stale chunklist after modifying dev Recovery BaseSystem.dmg", delta.StatusDev); err != nil {
				return err
			}
		}
		if err := a.writeDeltas(); err != nil {
			return err
		}
	}
	return nil
}

func (a *assembler) collectDevRecoveryFiles() ([]devRecoveryFile, error) {
	if a.config.Schema3 == nil {
		return nil, nil
	}
	arts := a.config.Schema3.Artifacts
	hostKeyPath := arts["test_host_key"]
	authKeyPath := arts["test_authorized_key"]
	if hostKeyPath == "" || authKeyPath == "" {
		return nil, nil
	}
	hostKey, err := os.ReadFile(hostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("read test_host_key: %w", err)
	}
	authKey, err := os.ReadFile(authKeyPath)
	if err != nil {
		return nil, fmt.Errorf("read test_authorized_key: %w", err)
	}

	readRepoOr := func(rel, fallback string) []byte {
		if a.config.Schema3.RepoRoot != "" {
			if b, err := os.ReadFile(filepath.Join(a.config.Schema3.RepoRoot, filepath.FromSlash(rel))); err == nil {
				return b
			}
		}
		if fallback != "" {
			return []byte(fallback)
		}
		return nil
	}

	sshdCfg := readRepoOr("patches/recovery/files/rec-dev-ssh/sshd_config", defaultDevRecoverySSHDConfig)
	sshdPlist := readRepoOr("patches/recovery/files/rec-dev-ssh/local.hao.dev-ssh.plist", defaultDevRecoverySSHDPlist)

	files := []devRecoveryFile{
		{rel: "usr/local/hao-dev-ssh/ssh_host_ed25519_key", mode: 0o600, data: hostKey},
		{rel: "usr/local/hao-dev-ssh/authorized_keys", mode: 0o600, data: authKey},
		{rel: "usr/local/hao-dev-ssh/sshd_config", mode: 0o644, data: sshdCfg},
		{rel: "System/Library/LaunchDaemons/local.hao.dev-ssh.plist", mode: 0o644, data: sshdPlist},
	}

	addOptionalBin := func(dstRel, candidate string) {
		if candidate == "" {
			return
		}
		if b, err := os.ReadFile(candidate); err == nil && len(b) > 0 {
			files = append(files, devRecoveryFile{rel: dstRel, mode: 0o755, data: b})
		}
	}
	addOptionalBin("usr/local/ssdtools/bin/fl", a.config.FL)
	addOptionalBin("usr/local/ssdtools/bin/ssdinstall", a.resolveOptionalLockPath("ssdinstall"))
	addOptionalBin("usr/local/ssdtools/bin/ssdpush-agent", a.resolveOptionalLockPath("ssdpush_agent_x86_64"))
	if b := readRepoOr("patches/recovery/files/rec-reinstall/startup-internal", ""); len(b) > 0 {
		files = append(files, devRecoveryFile{rel: "usr/local/ssdtools/bin/startup-internal", mode: 0o755, data: b})
	}
	if b := readRepoOr("patches/recovery/files/rec-startup-guard/internal-esp", ""); len(b) > 0 {
		files = append(files, devRecoveryFile{rel: "usr/local/ssdtools/internal-esp", mode: 0o755, data: b})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, nil
}

// resolveOptionalLockPath looks up an artifact path in Schema3.Artifacts first, then falls back
// to the pinned common lock file under RepoRoot/release/inputs/common/<row>.
func (a *assembler) resolveOptionalLockPath(row string) string {
	if a.config.Schema3 != nil {
		if p := a.config.Schema3.Artifacts[row]; p != "" {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
		if root := a.config.Schema3.RepoRoot; root != "" {
			lockPath := filepath.Join(root, "release", "inputs", "common", row)
			if raw, err := os.ReadFile(lockPath); err == nil {
				for _, line := range strings.Split(string(raw), "\n") {
					line = strings.TrimSpace(line)
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						cand := filepath.Join(root, filepath.FromSlash(fields[1]))
						if st, err := os.Stat(cand); err == nil && !st.IsDir() {
							return cand
						}
					}
				}
			}
		}
	}
	return ""
}

func devRecoveryCacheKey(ctx context.Context, baseDmg string, files []devRecoveryFile) (string, error) {
	baseSum, err := work.HashFile(ctx, nil, baseDmg, nil)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "dev-recovery-v1\nbase:%s\n", baseSum)
	for _, f := range files {
		fmt.Fprintf(h, "file:%s:%04o:%s\n", f.rel, f.mode, work.SHA256(f.data))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (a *assembler) attachDevRecoveryWritable(ctx context.Context, rwDmg, mnt string) (string, error) {
	doc, err := a.cmd.plist(ctx, "hdiutil", "attach", "-readwrite", "-nomount", "-nobrowse", "-noverify", "-plist", rwDmg)
	if err != nil {
		return "", fmt.Errorf("attach writable BaseSystem.dmg: %w", err)
	}
	ents, _ := doc["system-entities"].([]any)
	var whole, fallbackWhole, volDev string
	for _, e := range ents {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		dev, _ := m["dev-entry"].(string)
		if dev == "" {
			continue
		}
		hint, _ := m["content-hint"].(string)
		if strings.HasPrefix(dev, "/dev/disk") && !strings.Contains(strings.TrimPrefix(dev, "/dev/disk"), "s") {
			if hint == "GUID_partition_scheme" {
				whole = dev
			} else if fallbackWhole == "" {
				fallbackWhole = dev
			}
		}
		if hint == "Apple_HFS" || hint == "Apple_APFS" {
			volDev = dev
		}
	}
	if whole == "" {
		whole = fallbackWhole
	}
	if whole == "" {
		return "", fmt.Errorf("hdiutil attach did not report a whole disk device")
	}
	// Find the "macOS Base System" volume (APFS containers synthesize another disk).
	targetDev := volDev
	for _, e := range ents {
		m, _ := e.(map[string]any)
		dev, _ := m["dev-entry"].(string)
		if dev == "" || dev == whole {
			continue
		}
		if info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", dev); err == nil {
			if name, _ := info["VolumeName"].(string); name == "macOS Base System" {
				targetDev = dev
				break
			}
		}
	}
	if targetDev == "" {
		_ = a.detachDevRecovery(ctx, whole, "")
		return "", fmt.Errorf("writable BaseSystem.dmg has no macOS Base System volume")
	}
	if err := a.cmd.run(ctx, "mount", "-t", "apfs", "-o", "nobrowse,nosuid,nodev,noexec", targetDev, mnt); err != nil {
		if derr := a.cmd.run(ctx, "diskutil", "mount", "-mountPoint", mnt, targetDev); derr != nil {
			_ = a.detachDevRecovery(ctx, whole, "")
			return "", fmt.Errorf("mount writable BaseSystem %s: %w", targetDev, err)
		}
	}
	return whole, nil
}

func (a *assembler) detachDevRecovery(ctx context.Context, wholeDev, mnt string) error {
	clean := context.WithoutCancel(ctx)
	if mnt != "" {
		if err := a.cmd.run(clean, "umount", mnt); err != nil {
			_ = a.cmd.run(clean, "umount", "-f", mnt)
		}
	}
	if err := a.cmd.run(clean, "hdiutil", "detach", wholeDev); err != nil {
		return a.cmd.run(clean, "hdiutil", "detach", "-force", wholeDev)
	}
	return nil
}

func writeDevRecoveryOverlay(mnt string, files []devRecoveryFile) error {
	for _, f := range files {
		dst := filepath.Join(mnt, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, f.data, f.mode); err != nil {
			return err
		}
		if err := os.Chmod(dst, f.mode); err != nil {
			return err
		}
		if os.Geteuid() == 0 {
			_ = os.Chown(dst, 0, 0)
			_ = os.Chown(filepath.Dir(dst), 0, 0)
		}
	}
	return nil
}

func copyFileExact(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".devrec-tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func pruneDevRecoveryCache(dir, keep string, maxKeep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= maxKeep {
		return
	}
	type item struct {
		name string
		mod  int64
	}
	var list []item
	for _, e := range entries {
		if e.IsDir() || e.Name() == keep || !strings.HasSuffix(e.Name(), ".dmg") {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, item{name: e.Name(), mod: info.ModTime().UnixNano()})
		}
	}
	slices.SortFunc(list, func(a, b item) int {
		if a.mod > b.mod {
			return -1
		}
		if a.mod < b.mod {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for i := max(maxKeep-1, 0); i < len(list); i++ {
		_ = os.Remove(filepath.Join(dir, list[i].name))
	}
}

const defaultDevRecoverySSHDConfig = `Port 22
HostKey /usr/local/hao-dev-ssh/ssh_host_ed25519_key
AuthorizedKeysFile /usr/local/hao-dev-ssh/authorized_keys
PermitRootLogin prohibit-password
PubkeyAuthentication yes
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
UseDNS no
StrictModes no
PidFile /tmp/hao-dev-sshd.pid
Subsystem sftp /usr/libexec/sftp-server
`

const defaultDevRecoverySSHDPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>local.hao.dev-ssh</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/sbin/sshd</string>
		<string>-D</string>
		<string>-f</string>
		<string>/usr/local/hao-dev-ssh/sshd_config</string>
		<string>-E</string>
		<string>/var/log/hao-dev-sshd.log</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
</dict>
</plist>
`
