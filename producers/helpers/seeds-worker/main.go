// seeds-worker: Standard C external worker helper that produces real macOS
// per-user seed artifacts:
//   - "font-registry":  WAL-folded Setup uid-248 setup.tar + account-neutral
//                       SQLite user/fontregistry.user (dir_table reset to
//                       /var/empty/Library/Fonts, zero harvest home bytes).
//   - "user-template":  cleaned and normalized ditto odc user-template.cpio
//                       preserving containermanager xattrs, schema version 0,
//                       personality flags, pruned chrono.sql & Reminders stores,
//                       zero symlinks or harvest account contamination.
//   - "launchservices": verified byte-for-byte user + SystemDataOnly
//                       LaunchServices .csstore files free of account/dev names.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/producers/helpers/workerlib"
)

const (
	workerName    = "seeds-worker"
	workerBuild   = "1"
	setupUID      = 248
	userDomain    = 1
	placeholder   = "/var/empty/Library/Fonts"
	nlPrefix      = "Library/User Template/Non_localized"
	metaFile      = ".com.apple.containermanagerd.metadata.plist"
	placeholders  = "Data/SystemData/com.apple.chrono/placeholders/"
	chronoSQL     = "Group Containers/group.com.apple.chronod/chronod/chrono.sql"
	chronoDropDir = "Group Containers/group.com.apple.chronod/chronod/replicator"
	peopleMarker  = "::com.apple.PeopleViewService."
	chronodPlist  = "Preferences/com.apple.chronod.plist"
	storesPrefix  = "Group Containers/group.com.apple.reminders/Container_v1/Stores/"
	lsDirName     = "com.apple.LaunchServices.dv"
)

var lsStoreRe = regexp.MustCompile(`^(SystemDataOnly-)?com\.apple\.LaunchServices-(\d+)-v2\.csstore$`)

func main() {
	os.Exit(run())
}

func run() int {
	s := workerlib.Begin(workerName, workerBuild)
	if s == nil {
		return workerlib.ExitStop
	}

	op := s.ReqString("operation")
	harvestPath := s.ReqString("harvest")
	uid := int(s.ReqIntOr("uid", 0))
	forbid := s.ReqStringsOr("forbid")
	if !s.Check() {
		return workerlib.ExitStop
	}

	switch op {
	case "font-registry", "user-template", "launchservices":
	default:
		return s.Stop("bad-request", "field", "operation", "problem", "must be font-registry, user-template, or launchservices")
	}

	s.Plan(
		workerlib.Phase{ID: "extract", Unit: "entries", Total: -1, Weight: 0.5},
		workerlib.Phase{ID: "pack", Unit: "files", Total: -1, Weight: 0.5},
	)
	if !s.ProbeWritable() {
		return workerlib.ExitStop
	}

	switch op {
	case "font-registry":
		return runFontRegistry(s, harvestPath, uid)
	case "user-template":
		return runUserTemplate(s, harvestPath)
	default:
		return runLaunchServices(s, harvestPath, uid, forbid)
	}
}

// runTool invokes a macOS system binary in its own process group so cancelling
// ctx immediately kills the child tree and leaves zero orphan processes.
func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return out.Bytes(), err
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return out.Bytes(), ctx.Err()
	}
}

func foldSQLiteWAL(ctx context.Context, tmpDir string, dbBytes, walBytes []byte, outPath string) error {
	work, err := os.MkdirTemp(tmpDir, "wal-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	p := filepath.Join(work, "r.db")
	if err := os.WriteFile(p, dbBytes, 0o600); err != nil {
		return err
	}
	if len(walBytes) > 0 {
		if err := os.WriteFile(p+"-wal", walBytes, 0o600); err != nil {
			return err
		}
	}
	sql := "PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode=DELETE;"
	if out, err := runTool(ctx, "/usr/bin/sqlite3", p, sql); err != nil {
		return fmt.Errorf("sqlite3 fold WAL: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, data, 0o644)
}

func neutralizeFontDB(ctx context.Context, dbPath string) (replaced []string, err error) {
	out, err := runTool(ctx, "/usr/bin/sqlite3", dbPath,
		fmt.Sprintf("SELECT path_column FROM dir_table WHERE domain_column = %d;", userDomain))
	if err != nil {
		return nil, fmt.Errorf("sqlite3 query dir_table: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			replaced = append(replaced, line)
		}
	}
	sql := fmt.Sprintf(
		"BEGIN; UPDATE dir_table SET path_column = '%s', bookmark_ref_column = NULL, flags_column = 0 WHERE domain_column = %d; COMMIT; VACUUM;",
		placeholder, userDomain,
	)
	if out, err := runTool(ctx, "/usr/bin/sqlite3", dbPath, sql); err != nil {
		return nil, fmt.Errorf("sqlite3 neutralize fontregistry: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return replaced, nil
}

func runFontRegistry(s *workerlib.Session, harvestPath string, wantUID int) int {
	s.Phase("extract")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	h, err := workerlib.OpenHarvest(harvestPath, wantUID)
	if err != nil {
		return s.Stop("input-invalid", "path", harvestPath, "reason", err.Error())
	}
	s.SetTotal(int64(len(h.Members)))

	byUID := map[int][]workerlib.HarvestMember{}
	for _, m := range h.Members {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Add(1)
		_, uid, rest, ok, err := h.Account(m.Name)
		if err != nil {
			return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
		}
		if ok && (rest == "com.apple.FontRegistry" || strings.HasPrefix(rest, "com.apple.FontRegistry/")) {
			byUID[uid] = append(byUID[uid], m)
		}
	}

	findDB := func(uid int) (dbM workerlib.HarvestMember, walData []byte, ok bool) {
		for _, m := range byUID[uid] {
			if !m.File {
				continue
			}
			switch path.Base(m.Name) {
			case "fontregistry.user":
				dbM, ok = m, true
			case "fontregistry.user-wal":
				walData = m.Data
			}
		}
		return dbM, walData, ok
	}
	setupDBMember, setupWAL, hasSetup := findDB(setupUID)
	if !hasSetup {
		return s.Stop("input-invalid", "path", harvestPath, "reason", fmt.Sprintf("uid %d has no com.apple.FontRegistry/fontregistry.user", setupUID))
	}
	userDBMember, userWAL, hasUser := findDB(h.UID)
	if !hasUser {
		return s.Stop("input-invalid", "path", harvestPath, "reason", fmt.Sprintf("uid %d has no com.apple.FontRegistry/fontregistry.user", h.UID))
	}

	tmpDir, err := os.MkdirTemp(s.Out(), ".fonts-work-*")
	if err != nil {
		return s.StopIO(s.Out(), err)
	}
	defer os.RemoveAll(tmpDir)

	s.Phase("pack")
	s.SetTotal(2)
	if s.Stopping() {
		return s.Stop("stopped")
	}

	setupDBPath := filepath.Join(tmpDir, "setup.db")
	if err := foldSQLiteWAL(s.Context(), tmpDir, setupDBMember.Data, setupWAL, setupDBPath); err != nil {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		return s.Stop("input-invalid", "path", setupDBMember.Name, "reason", err.Error())
	}
	setupFolded, err := os.ReadFile(setupDBPath)
	if err != nil {
		return s.StopIO(setupDBPath, err)
	}

	var tarEntries []workerlib.TarEntry
	seen := map[string]bool{}
	addTar := func(e workerlib.TarEntry) {
		if seen[e.Name] {
			return
		}
		seen[e.Name] = true
		tarEntries = append(tarEntries, e)
	}
	ancs, err := h.Ancestors(setupDBMember.Name, "private/var/folders")
	if err != nil {
		return s.Stop("input-invalid", "path", setupDBMember.Name, "reason", err.Error())
	}
	for _, a := range ancs {
		addTar(a)
	}
	for _, m := range byUID[setupUID] {
		if m.Dir {
			addTar(workerlib.TarEntry{Name: m.Name, Dir: true, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime})
		} else if m.Name == setupDBMember.Name {
			addTar(workerlib.TarEntry{Name: m.Name, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime, Data: setupFolded})
		} else if m.File && !strings.HasSuffix(m.Name, "-wal") && !strings.HasSuffix(m.Name, "-shm") {
			addTar(workerlib.TarEntry{Name: m.Name, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime, Data: m.Data})
		}
	}

	s.Item("setup.tar")
	setupTarPath := filepath.Join(s.Out(), "setup.tar")
	if err := workerlib.WritePAXTar(setupTarPath, tarEntries); err != nil {
		return s.StopIO(setupTarPath, err)
	}
	s.Add(1)

	userDir := filepath.Join(s.Out(), "user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		return s.StopIO(userDir, err)
	}
	userOutPath := filepath.Join(userDir, "fontregistry.user")
	if err := foldSQLiteWAL(s.Context(), tmpDir, userDBMember.Data, userWAL, userOutPath); err != nil {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		return s.Stop("input-invalid", "path", userDBMember.Name, "reason", err.Error())
	}
	replaced, err := neutralizeFontDB(s.Context(), userOutPath)
	if err != nil {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		return s.Stop("input-invalid", "path", userDBMember.Name, "reason", err.Error())
	}
	userFinalBytes, err := os.ReadFile(userOutPath)
	if err != nil {
		return s.StopIO(userOutPath, err)
	}
	for _, dirPath := range replaced {
		if home, ok := strings.CutSuffix(dirPath, "/Library/Fonts"); ok && home != "" {
			if bytes.Contains(userFinalBytes, []byte(home)) {
				return s.Stop("contaminated", "path", "user/fontregistry.user", "needle", home)
			}
		}
	}
	s.Item("user/fontregistry.user")
	s.Add(1)

	if err := s.File("setup.tar"); err != nil {
		return s.StopIO(setupTarPath, err)
	}
	if err := s.File("user/fontregistry.user"); err != nil {
		return s.StopIO(userOutPath, err)
	}
	s.Count("setup-members", int64(len(tarEntries)))
	s.Count("replaced-user-dirs", int64(len(replaced)))
	return s.Done()
}

func templateKept(rel string) bool {
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return false
	}
	if parts[0] == "Containers" {
		if len(parts) == 3 && parts[2] == metaFile {
			return true
		}
		return len(parts) > 2 && strings.HasPrefix(strings.Join(parts[2:], "/"), placeholders)
	}
	if strings.HasPrefix(rel, "Group Containers/") {
		if len(parts) == 3 && parts[2] == metaFile {
			return true
		}
		if rel == chronoSQL {
			return true
		}
		return strings.HasPrefix(rel, storesPrefix) && strings.HasSuffix(rel, ".sqlite") &&
			strings.Count(rel, "/") == strings.Count(storesPrefix, "/")
	}
	return rel == chronodPlist
}

func deletePlistKey(d *coreplist.PlistDict, key string) bool {
	i := slices.Index(d.Keys, key)
	if i < 0 {
		return false
	}
	d.Keys = append(d.Keys[:i], d.Keys[i+1:]...)
	d.Values = append(d.Values[:i], d.Values[i+1:]...)
	return true
}

func editMetadataPlist(p string, isContainer bool, stats map[string]int64) error {
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	root, isBin, err := coreplist.ReadPlist(raw)
	if err != nil {
		return fmt.Errorf("parse plist %s: %w", p, err)
	}
	d, ok := root.(*coreplist.PlistDict)
	if !ok {
		return fmt.Errorf("%s is not a plist dict", p)
	}
	d.Set("MCMMetadataSchemaVersion", int64(0))
	var info *coreplist.PlistDict
	if v, exists := d.Get("MCMMetadataInfo"); exists {
		info, _ = v.(*coreplist.PlistDict)
	}
	if info == nil {
		info = &coreplist.PlistDict{}
		d.Set("MCMMetadataInfo", info)
	}
	if deletePlistKey(info, "SandboxProfileData") {
		stats["sandbox-profiles-removed"]++
	}
	deletePlistKey(info, "SandboxProfileDataValidationInfo")
	if isContainer {
		if v, exists := info.Get("LSDataContainerPersonalityInfo"); !exists || v != true {
			stats["personality-flags-added"]++
		}
		info.Set("LSDataContainerPersonalityInfo", true)
	}
	encoded, err := coreplist.WritePlist(d, isBin)
	if err != nil {
		return err
	}
	// Write in-place so the file preserves its extended attributes.
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Truncate(int64(len(encoded))); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func cleanChronoDB(ctx context.Context, dbPath string, stats map[string]int64) error {
	out, err := runTool(ctx, "/usr/bin/sqlite3", dbPath,
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%';")
	if err != nil {
		return fmt.Errorf("sqlite3 list chrono tables: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var tables []string
	hasExt, hasDesc := false, false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		tables = append(tables, line)
		if line == "ExtensionMetadata" {
			hasExt = true
		}
		if line == "Descriptors" {
			hasDesc = true
		}
	}
	if !hasExt || !hasDesc {
		return fmt.Errorf("chrono.sql missing ExtensionMetadata or Descriptors table")
	}

	var sql strings.Builder
	sql.WriteString("BEGIN;\n")
	for _, t := range tables {
		if t != "ExtensionMetadata" && t != "Descriptors" {
			fmt.Fprintf(&sql, "DELETE FROM \"%s\";\n", strings.ReplaceAll(t, `"`, `""`))
		}
	}
	sql.WriteString("SELECT (SELECT count(*) FROM ExtensionMetadata WHERE instr(bundleIdentifier, '" + peopleMarker + "') > 0) + (SELECT count(*) FROM Descriptors WHERE instr(bundleIdentifier, '" + peopleMarker + "') > 0);\n")
	sql.WriteString("DELETE FROM \"ExtensionMetadata\" WHERE instr(bundleIdentifier, '" + peopleMarker + "') > 0;\n")
	sql.WriteString("DELETE FROM \"Descriptors\" WHERE instr(bundleIdentifier, '" + peopleMarker + "') > 0;\n")
	sql.WriteString("COMMIT;\nVACUUM;\n")
	out, err = runTool(ctx, "/usr/bin/sqlite3", dbPath, sql.String())
	if err != nil {
		return fmt.Errorf("sqlite3 clean chrono.sql: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var removed int64
	_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &removed)
	stats["chrono-people-rows-removed"] += removed
	return nil
}

func runUserTemplate(s *workerlib.Session, harvestPath string) int {
	s.Phase("extract")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	tmpDir, err := os.MkdirTemp(s.Out(), ".template-work-*")
	if err != nil {
		return s.StopIO(s.Out(), err)
	}
	defer os.RemoveAll(tmpDir)

	xDir := filepath.Join(tmpDir, "x")
	s.SetTotal(2)
	s.Item(filepath.Base(harvestPath))
	if out, err := runTool(s.Context(), "/usr/bin/ditto", "-x", harvestPath, xDir); err != nil {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		return s.Stop("input-invalid", "path", harvestPath, "reason", fmt.Sprintf("ditto -x failed: %v (%s)", err, strings.TrimSpace(string(out))))
	}
	s.Add(1)

	acctRaw, err := os.ReadFile(filepath.Join(xDir, "diag", "account.txt"))
	if err != nil {
		return s.Stop("input-invalid", "path", "diag/account.txt", "reason", err.Error())
	}
	acct := map[string]string{}
	for _, line := range strings.Split(string(acctRaw), "\n") {
		if k, v, ok := strings.Cut(line, "\t"); ok {
			acct[k] = v
		}
	}
	if acct["user"] == "" || acct["home"] == "" {
		return s.Stop("input-invalid", "path", "diag/account.txt", "reason", "missing user or home")
	}
	sysRaw, err := os.ReadFile(filepath.Join(xDir, "diag", "system.txt"))
	if err != nil {
		return s.Stop("input-invalid", "path", "diag/system.txt", "reason", err.Error())
	}
	hasBuild := false
	for _, line := range strings.Split(string(sysRaw), "\n") {
		if strings.HasPrefix(line, "BuildVersion") && len(strings.Fields(line)) > 1 {
			hasBuild = true
			break
		}
	}
	if !hasBuild {
		return s.Stop("input-invalid", "path", "diag/system.txt", "reason", "missing BuildVersion")
	}

	libDir := filepath.Join(xDir, filepath.FromSlash(nlPrefix), "Library")
	if st, err := os.Stat(libDir); err != nil || !st.IsDir() {
		return s.Stop("input-invalid", "path", harvestPath, "reason", "missing "+nlPrefix+"/Library")
	}

	// Capture harvest mtimes before applying rules.
	type fileTimes struct {
		atime time.Time
		mtime time.Time
	}
	times := map[string]fileTimes{}
	_ = filepath.WalkDir(libDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if st, err := os.Lstat(p); err == nil {
			times[p] = fileTimes{atime: st.ModTime(), mtime: st.ModTime()}
		}
		return nil
	})
	s.Add(1)

	s.Phase("pack")
	s.SetTotal(3)
	if s.Stopping() {
		return s.Stop("stopped")
	}

	stats := map[string]int64{}
	// Remove symlinks and non-kept files.
	var toUnlink []string
	err = filepath.WalkDir(libDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || p == libDir {
			return werr
		}
		rel, _ := filepath.Rel(libDir, p)
		relSlash := filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			toUnlink = append(toUnlink, p)
			stats["symlinks-removed"]++
			return nil
		}
		if !d.IsDir() && !templateKept(relSlash) {
			toUnlink = append(toUnlink, p)
			stats["files-removed"]++
		}
		return nil
	})
	if err != nil {
		return s.Stop("fault", "reason", err.Error())
	}
	for _, p := range toUnlink {
		_ = os.Remove(p)
	}

	// Process Containers & Group Containers.
	if entries, err := os.ReadDir(filepath.Join(libDir, "Containers")); err == nil {
		for _, e := range entries {
			if s.Stopping() {
				return s.Stop("stopped")
			}
			cPath := filepath.Join(libDir, "Containers", e.Name())
			stats["containers"]++
			if xout, xerr := runTool(s.Context(), "/usr/bin/xattr", cPath); xerr == nil {
				for _, line := range strings.Split(string(xout), "\n") {
					if strings.TrimSpace(line) == "com.apple.data-container-personality" {
						stats["personality-xattrs"]++
						break
					}
				}
			}
			metaP := filepath.Join(cPath, metaFile)
			if st, serr := os.Stat(metaP); serr == nil && !st.IsDir() {
				if err := editMetadataPlist(metaP, true, stats); err != nil {
					return s.Stop("input-invalid", "path", metaP, "reason", err.Error())
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(libDir, "Group Containers")); err == nil {
		for _, e := range entries {
			if s.Stopping() {
				return s.Stop("stopped")
			}
			gPath := filepath.Join(libDir, "Group Containers", e.Name())
			stats["group-containers"]++
			metaP := filepath.Join(gPath, metaFile)
			if st, serr := os.Stat(metaP); serr == nil && !st.IsDir() {
				if err := editMetadataPlist(metaP, false, stats); err != nil {
					return s.Stop("input-invalid", "path", metaP, "reason", err.Error())
				}
			}
		}
	}

	_ = os.RemoveAll(filepath.Join(libDir, filepath.FromSlash(chronoDropDir)))
	chronoPath := filepath.Join(libDir, filepath.FromSlash(chronoSQL))
	if st, err := os.Stat(chronoPath); err == nil && !st.IsDir() {
		if err := cleanChronoDB(s.Context(), chronoPath, stats); err != nil {
			if s.Stopping() {
				return s.Stop("stopped")
			}
			return s.Stop("input-invalid", "path", chronoSQL, "reason", err.Error())
		}
	}

	chronodPath := filepath.Join(libDir, filepath.FromSlash(chronodPlist))
	if st, err := os.Stat(chronodPath); err == nil && !st.IsDir() {
		raw, rerr := os.ReadFile(chronodPath)
		if rerr != nil {
			return s.StopIO(chronodPath, rerr)
		}
		root, isBin, perr := coreplist.ReadPlist(raw)
		if perr != nil {
			return s.Stop("input-invalid", "path", chronodPlist, "reason", perr.Error())
		}
		if d, ok := root.(*coreplist.PlistDict); ok {
			for _, k := range []string{"lastKnownTimes", "NetworkEnabledAfterBootNotification.lastLaunchBootSessionUUID", "extensionsPendingDescriptorRefetch"} {
				deletePlistKey(d, k)
			}
			encoded, werr := coreplist.WritePlist(d, isBin)
			if werr != nil {
				return s.Stop("fault", "reason", werr.Error())
			}
			if werr := os.WriteFile(chronodPath, encoded, 0o644); werr != nil {
				return s.StopIO(chronodPath, werr)
			}
		}
	}

	for _, x := range []string{"com.apple.provenance", "com.apple.quarantine"} {
		_, _ = runTool(s.Context(), "/usr/bin/xattr", "-r", "-d", x, libDir)
	}

	// Restore harvest mtimes bottom-up.
	var paths []string
	for p := range times {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		return strings.Count(paths[i], string(os.PathSeparator)) > strings.Count(paths[j], string(os.PathSeparator))
	})
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			_ = os.Chtimes(p, times[p].atime, times[p].mtime)
		}
	}

	// Contamination scan across all surviving files.
	needles := [][]byte{[]byte(acct["home"]), []byte("/" + acct["user"] + "/")}
	if rn := acct["realname"]; len(rn) >= 4 {
		needles = append(needles, []byte(rn))
	}
	var contaminated string
	_ = filepath.WalkDir(libDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || contaminated != "" {
			return nil
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		for _, n := range needles {
			if bytes.Contains(data, n) {
				rel, _ := filepath.Rel(libDir, p)
				contaminated = fmt.Sprintf("%s contains %q", filepath.ToSlash(rel), string(n))
				return filepath.SkipAll
			}
		}
		return nil
	})
	if contaminated != "" {
		return s.Stop("contaminated", "detail", contaminated)
	}
	s.Add(1)

	stageDir := filepath.Join(tmpDir, "stage")
	dstNL := filepath.Join(stageDir, filepath.FromSlash(nlPrefix))
	if err := os.MkdirAll(filepath.Dir(dstNL), 0o755); err != nil {
		return s.StopIO(dstNL, err)
	}
	if err := os.Rename(filepath.Join(xDir, filepath.FromSlash(nlPrefix)), dstNL); err != nil {
		return s.StopIO(dstNL, err)
	}

	s.Item("user-template.cpio")
	outCPIO := filepath.Join(s.Out(), "user-template.cpio")
	if out, err := runTool(s.Context(), "/usr/bin/ditto", "-c", stageDir, outCPIO); err != nil {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		return s.Stop("fault", "reason", fmt.Sprintf("ditto -c failed: %v (%s)", err, strings.TrimSpace(string(out))))
	}
	s.Add(1)

	if err := normalizeCPIO(outCPIO, harvestPath); err != nil {
		return s.Stop("fault", "reason", err.Error())
	}
	s.Add(1)

	if err := s.File("user-template.cpio"); err != nil {
		return s.StopIO(outCPIO, err)
	}
	for k, v := range stats {
		s.Count(k, v)
	}
	return s.Done()
}

func runLaunchServices(s *workerlib.Session, harvestPath string, wantUID int, forbid []string) int {
	s.Phase("extract")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	h, err := workerlib.OpenHarvest(harvestPath, wantUID)
	if err != nil {
		return s.Stop("input-invalid", "path", harvestPath, "reason", err.Error())
	}
	s.SetTotal(int64(len(h.Members)))

	var userCacheDir string
	for c, u := range h.CacheUID {
		if u == h.UID {
			userCacheDir = strings.TrimSuffix(c, "/C")
			break
		}
	}
	wantPrefix := userCacheDir + "/0/" + lsDirName + "/"
	files := map[string][]byte{}
	for _, m := range h.Members {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Add(1)
		if m.File && strings.HasPrefix(m.Name, wantPrefix) {
			files[strings.TrimPrefix(m.Name, wantPrefix)] = m.Data
		}
	}

	var userStores []string
	for name := range files {
		if m := lsStoreRe.FindStringSubmatch(name); m != nil && m[1] == "" {
			userStores = append(userStores, name)
		}
	}
	if len(userStores) != 1 {
		return s.Stop("input-invalid", "path", harvestPath, "reason", fmt.Sprintf("expected 1 user LaunchServices store under %s, got %d", wantPrefix, len(userStores)))
	}
	storeNum := lsStoreRe.FindStringSubmatch(userStores[0])[2]
	selected := map[string][]byte{}
	for name, data := range files {
		if m := lsStoreRe.FindStringSubmatch(name); m != nil && m[2] == storeNum {
			selected[name] = data
		}
	}

	var needles []string
	for _, a := range h.Accounts() {
		needles = append(needles, "/Users/"+a, "/"+a+"/")
	}
	needles = append(needles, forbid...)
	for name, data := range selected {
		for _, needle := range needles {
			if needle != "" && (bytes.Contains(data, []byte(needle)) || workerlib.ContainsUTF16LE(data, needle)) {
				return s.Stop("contaminated", "path", name, "needle", needle)
			}
		}
	}

	var names []string
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)

	s.Phase("pack")
	s.SetTotal(int64(len(names)))
	if s.Stopping() {
		return s.Stop("stopped")
	}
	lsDir := filepath.Join(s.Out(), "ls")
	if err := os.MkdirAll(lsDir, 0o755); err != nil {
		return s.StopIO(lsDir, err)
	}
	for _, name := range names {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		rel := "ls/" + name
		s.Item(rel)
		dst := filepath.Join(lsDir, name)
		if err := os.WriteFile(dst, selected[name], 0o644); err != nil {
			return s.StopIO(dst, err)
		}
		s.Add(1)
		if err := s.File(rel); err != nil {
			return s.StopIO(dst, err)
		}
	}
	s.Count("stores", int64(len(names)))
	return s.Done()
}
