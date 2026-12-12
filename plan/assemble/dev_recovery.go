package assemble

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/work"
)

const (
	devRecoveryCacheSub  = "dev-recovery-v1"
	devRecoveryMaxCached = 2
)

type devRecoveryFile struct {
	rel  string // path inside BaseSystem ("macOS Base System")
	mode os.FileMode
	data []byte
}

// applyDevRecoveryBaseSystem executes the Group 2 "recovery.dev-ssh" late op:
// overlays rec-dev-ssh and ssdinstall/fl push tools into Recovery/<group>/BaseSystem.dmg,
// caches the repacked UDZO image under BaseCacheDir when configured, removes the stale
// BaseSystem.chunklist, and records both changes in the PartRecovery delta ledger.
func (a *assembler) applyDevRecoveryBaseSystem(ctx context.Context, patchID string) error {
	if a.mounts["recovery"] == "" || a.group == "" {
		return nil
	}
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
			a.cmd.say(fmt.Sprintf("%s: BaseSystem cache hit (%s)", patchID, filepath.Base(cachePath)))
			if err := copyFileExact(cachePath, baseDmg); err != nil {
				return fmt.Errorf("copy cached dev BaseSystem.dmg: %w", err)
			}
			return a.finishDevRecoveryVolume(ctx, patchID, recGroupDir, baseDmg)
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
	if cachePath != "" && os.Geteuid() == 0 {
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
	a.cmd.say(fmt.Sprintf("%s: BaseSystem.dmg overlaid with %d dev SSH/push files", patchID, len(files)))
	return a.finishDevRecoveryVolume(ctx, patchID, recGroupDir, baseDmg)
}

func (a *assembler) finishDevRecoveryVolume(ctx context.Context, patchID, recGroupDir, baseDmg string) error {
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
			Patch:  patchID,
			Status: delta.StatusDev,
			SHA256: sum,
			Size:   st.Size(),
			Origin: &delta.Origin{Kind: "hao", Name: patchID, Note: "dev Recovery BaseSystem.dmg with SSH and push tools"},
			Reason: "enable root SSH and 2.5GbE ssdinstall/fl directly from local dev Recovery",
			Mode:   "0644",
		}); err != nil {
			return err
		}
		if removedChunklist {
			if err := a.deltas.RecordRemove(delta.PartRecovery, path.Join(a.group, "BaseSystem.chunklist"), patchID,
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
		return nil, fmt.Errorf("recovery.dev-ssh requires test_host_key and test_authorized_key artifacts")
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
