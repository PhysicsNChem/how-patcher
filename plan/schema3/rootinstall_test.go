package schema3

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/delta"
)

func TestApplyToRootRefusesSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	outside := t.TempDir()
	root := t.TempDir()

	// Symlink parent pointing outside root must be refused.
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	p := &Patch{
		Schema:  SchemaVersion,
		ID:      "test-symlink-escape",
		Version: 1,
		Summary: "refuses symlink traversal",
		Status:  delta.StatusTested,
		Pack:    "base",
		Stage:   StageOCLPHook,
		Requires: Requires{
			OS:       Constraint{Any: true},
			Donor:    Constraint{Any: true},
			CPU:      Constraint{Any: true},
			GPU:      Constraint{Any: true},
			Firmware: Constraint{Any: true},
		},
		Install: []InstallItem{
			{
				To:     "escape/pwned.txt",
				From:   "file:payload.txt",
				Mode:   "0644",
				Origin: Origin{Kind: "hao", Name: "test"},
				Reason: "test",
			},
		},
	}
	src := MapSource{"file:payload.txt": []byte("nope")}
	if _, err := ApplyToRoot(ctx, p, root, src, nil, nil); err == nil {
		t.Fatal("expected symlink parent traversal to fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatal("file escaped root through symlink!")
	}

	// Symlink leaf must also be refused.
	if err := os.MkdirAll(filepath.Join(root, "usr/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(root, "usr/lib/leaf.txt")); err != nil {
		t.Fatal(err)
	}
	p.Install[0].To = "usr/lib/leaf.txt"
	if _, err := ApplyToRoot(ctx, p, root, src, nil, nil); err == nil {
		t.Fatal("expected symlink leaf overwrite to fail")
	}
}

func TestApplyToRootUserFlagsAndReplaceLocked(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	notSet := map[string][]string{}

	p := &Patch{
		Schema:  SchemaVersion,
		ID:      "test-flags",
		Version: 1,
		Summary: "tests uchg user flag and clearing on replace",
		Status:  delta.StatusTested,
		Pack:    "base",
		Stage:   StageOCLPHook,
		Requires: Requires{
			OS:       Constraint{Any: true},
			Donor:    Constraint{Any: true},
			CPU:      Constraint{Any: true},
			GPU:      Constraint{Any: true},
			Firmware: Constraint{Any: true},
		},
		Install: []InstallItem{
			{
				To:     "usr/local/bin/tool",
				From:   "file:tool",
				Mode:   "0755",
				Owner:  "root:wheel",
				Flags:  []string{"uchg", "restricted"},
				Origin: Origin{Kind: "hao", Name: "tool"},
				Reason: "install locked tool",
			},
		},
	}
	src := MapSource{"file:tool": []byte("v1")}
	opts := &ApplyOptions{Privileged: false, NotSet: notSet}
	if _, err := ApplyToRootWithOptions(ctx, p, root, src, nil, nil, opts); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	// Verify uchg was set on macOS and restricted/uid/gid were recorded in NotSet when unprivileged.
	target := filepath.Join(root, "usr/local/bin/tool")
	var st unix.Stat_t
	if err := unix.Lstat(target, &st); err != nil {
		t.Fatal(err)
	}
	defer unix.Chflags(target, 0) // allow TempDir cleanup
	if st.Flags&flagUchg == 0 {
		t.Fatalf("expected uchg flag set, got flags=0x%x", st.Flags)
	}
	if st.Mode&0o777 != 0o755 {
		t.Fatalf("expected mode 0755, got %#o", st.Mode&0o777)
	}
	if len(notSet["usr/local/bin/tool"]) == 0 {
		t.Fatalf("expected unprivileged restricted/owner recorded in NotSet")
	}

	// Second apply must clear uchg and atomically replace the file with v2.
	src["file:tool"] = []byte("v2-updated")
	p.Install[0].Flags = nil
	if _, err := ApplyToRootWithOptions(ctx, p, root, src, nil, nil, opts); err != nil {
		t.Fatalf("replace uchg-locked file: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "v2-updated" {
		t.Fatalf("got %q err=%v, want v2-updated", got, err)
	}
}

func TestKitSourceResolve(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "patches/system/files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "patches/system/files/a.plist"), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	artDir := t.TempDir()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	memberData := []byte("shader-bytes")
	if err := tw.WriteHeader(&tar.Header{Name: "./Library/Metal/foo.data", Mode: 0o644, Size: int64(len(memberData))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(memberData); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "data.tar"), tarBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	singleArt := filepath.Join(t.TempDir(), "libshim.dylib")
	if err := os.WriteFile(singleArt, []byte("dylib-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	ks := &KitSource{
		RepoRoot: repo,
		Artifacts: map[string]string{
			"shaders": artDir,
			"shim":    singleArt,
		},
	}

	b, err := ks.Resolve("file:patches/system/files/a.plist")
	if err != nil || string(b) != "<plist/>" {
		t.Fatalf("file resolve: %q err=%v", b, err)
	}
	b, err = ks.Resolve("artifact:shim")
	if err != nil || string(b) != "dylib-bytes" {
		t.Fatalf("single artifact resolve: %q err=%v", b, err)
	}
	b, err = ks.Resolve("artifact:shaders/data.tar!Library/Metal/foo.data")
	if err != nil || string(b) != "shader-bytes" {
		t.Fatalf("tar member resolve: %q err=%v", b, err)
	}
	if _, err := ks.Resolve("file:../../etc/passwd"); err == nil {
		t.Fatal("expected traversal to fail")
	}
}

func TestPlanFileRoundTripAndTamperDetection(t *testing.T) {
	p := &Patch{
		Schema:  SchemaVersion,
		ID:      "plan-roundtrip",
		Version: 1,
		Summary: "roundtrip test",
		Status:  delta.StatusTested,
		Pack:    "base",
		Stage:   StageOCLPHook,
		Requires: Requires{
			OS:       Constraint{Any: true},
			Donor:    Constraint{Any: true},
			CPU:      Constraint{Any: true},
			GPU:      Constraint{Any: true},
			Firmware: Constraint{Any: true},
		},
		Mkdir: []MkdirItem{{Path: "usr/lib/hao", Mode: "0755", Reason: "dir"}},
	}
	plan, err := Plan([]*Patch{p}, TargetEnv{OS: "26B131", Donor: "25G342"}, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(t.TempDir(), "schema3-plan.json")
	if err := WritePlanFile(planFile, plan); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadPlanFile(planFile)
	if err != nil {
		t.Fatalf("ReadPlanFile: %v", err)
	}
	if loaded.Digest != plan.Digest || len(loaded.Selected) != 1 {
		t.Fatalf("mismatch after reload: %+v", loaded)
	}

	// Tamper with the plan file and ensure ReadPlanFile refuses it.
	raw, _ := os.ReadFile(planFile)
	tampered := strings.Replace(string(raw), "usr/lib/hao", "usr/lib/evil", 1)
	if err := os.WriteFile(planFile, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPlanFile(planFile); err == nil {
		t.Fatal("expected tampered schema3 plan to fail digest verification")
	}
}

func TestApplyToRootPreservesTarOwnershipAndDirModes(t *testing.T) {
	ctx := context.Background()
	artDir := t.TempDir()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	writeDir := func(name string, mode int64, uid, gid int) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Typeflag: tar.TypeDir,
			Mode:     mode,
			Uid:      uid,
			Gid:      gid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(name string, mode int64, uid, gid int, body string) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Typeflag: tar.TypeReg,
			Mode:     mode,
			Uid:      uid,
			Gid:      gid,
			Size:     int64(len(body)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	writeDir("private/var/folders/zz/", 0o755, 0, 0)
	writeDir("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/", 0o755, 88, 88)
	writeDir("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/", 0o700, 88, 88)
	writeDir("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/", 0o700, 88, 88)
	writeFile("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data", 0o600, 88, 88, "metal-shader")
	writeDir("Library/Caches/com.apple.iconservices.store/", 0o711, 240, 80)
	writeFile("Library/Caches/com.apple.iconservices.store/store-info.plist", 0o640, 240, 80, "icon-store")
	writeFile("Library/Caches/com.apple.iconservices.store/override.plist", 0o640, 240, 80, "explicit-override")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "caches.tar"), tarBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	ks := &KitSource{Artifacts: map[string]string{"caches": artDir}}
	root := t.TempDir()
	// Pre-create Library/Caches/com.apple.iconservices.store as 0755 to prove existing dirs get updated too.
	if err := os.MkdirAll(filepath.Join(root, "Library/Caches/com.apple.iconservices.store"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := &Patch{
		Schema:  SchemaVersion,
		ID:      "test-tar-meta",
		Version: 1,
		Summary: "preserves tar file and directory uid/gid/mode",
		Status:  delta.StatusTested,
		Pack:    "base",
		Stage:   StagePost,
		Requires: Requires{
			OS:       Constraint{Any: true},
			Donor:    Constraint{Any: true},
			CPU:      Constraint{Any: true},
			GPU:      Constraint{Any: true},
			Firmware: Constraint{Any: true},
		},
		Install: []InstallItem{
			{
				To:     "private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data",
				From:   "artifact:caches/caches.tar!private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data",
				Origin: Origin{Kind: "hao", Name: "caches"},
			},
			{
				To:     "Library/Caches/com.apple.iconservices.store/store-info.plist",
				From:   "artifact:caches/caches.tar!Library/Caches/com.apple.iconservices.store/store-info.plist",
				Origin: Origin{Kind: "hao", Name: "caches"},
			},
			{
				To:     "Library/Caches/com.apple.iconservices.store/override.plist",
				From:   "artifact:caches/caches.tar!Library/Caches/com.apple.iconservices.store/override.plist",
				Mode:   "0644",
				Owner:  "root:wheel",
				Origin: Origin{Kind: "hao", Name: "caches"},
			},
		},
	}

	// Verify KitSource.ResolveMetaFor returns exact file and ancestor dir metadata.
	rf, err := ks.ResolveMetaFor(p.Install[0].From, p.Install[0].To)
	if err != nil {
		t.Fatalf("ResolveMetaFor: %v", err)
	}
	if rf.Owner != "88:88" || rf.Mode != 0o600 {
		t.Fatalf("file meta = (%q, %#o), want (88:88, 0600)", rf.Owner, rf.Mode)
	}
	if len(rf.Dirs) != 4 {
		t.Fatalf("expected 4 ancestor dirs, got %+v", rf.Dirs)
	}
	if rf.Dirs[2].Path != "private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C" || rf.Dirs[2].Mode != 0o700 || rf.Dirs[2].Owner != "88:88" {
		t.Fatalf("unexpected C dir meta: %+v", rf.Dirs[2])
	}

	// Apply unprivileged and verify modes, delta ownership, and NotSet recording for non-root UIDs/GIDs.
	notSet := map[string][]string{}
	ledger := delta.NewLedger("26B131", "25G342", "MacBookPro9,2")
	opts := &ApplyOptions{Privileged: false, NotSet: notSet}
	if _, err := ApplyToRootWithOptions(ctx, p, root, ks, ledger, nil, opts); err != nil {
		t.Fatalf("ApplyToRootWithOptions: %v", err)
	}

	checkMode := func(rel string, want uint32) {
		t.Helper()
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(root, rel), &st); err != nil {
			t.Fatalf("lstat %s: %v", rel, err)
		}
		if got := uint32(st.Mode) & 0o7777; got != want {
			t.Fatalf("%s mode = %#o, want %#o", rel, got, want)
		}
	}
	checkMode("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r", 0o755)
	checkMode("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C", 0o700)
	checkMode("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer", 0o700)
	checkMode("private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data", 0o600)
	checkMode("Library/Caches/com.apple.iconservices.store", 0o711)
	checkMode("Library/Caches/com.apple.iconservices.store/store-info.plist", 0o640)
	checkMode("Library/Caches/com.apple.iconservices.store/override.plist", 0o644)

	for _, rel := range []string{
		"private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r",
		"private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C",
		"private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data",
		"Library/Caches/com.apple.iconservices.store",
		"Library/Caches/com.apple.iconservices.store/store-info.plist",
	} {
		if len(notSet[rel]) == 0 {
			t.Fatalf("expected unprivileged chown attempt recorded in NotSet for %s", rel)
		}
	}

	// Verify delta ledger recorded effective tar ownership/mode and respected explicit overrides.
	dataDelta, err := ledger.Build(delta.PartData)
	if err != nil {
		t.Fatalf("ledger.Build: %v", err)
	}
	byPath := map[string]delta.Entry{}
	for _, e := range dataDelta.Entries {
		byPath[e.Path] = e
	}
	if e := byPath["private/var/folders/zz/zyxvpxvq6csfxvn_n00000b000002r/C/WindowServer/functions.data"]; e.Owner != "88:88" || e.Mode != "0600" {
		t.Fatalf("delta for functions.data = (owner=%q mode=%q), want (88:88, 0600)", e.Owner, e.Mode)
	}
	if e := byPath["Library/Caches/com.apple.iconservices.store/store-info.plist"]; e.Owner != "240:80" || e.Mode != "0640" {
		t.Fatalf("delta for store-info.plist = (owner=%q mode=%q), want (240:80, 0640)", e.Owner, e.Mode)
	}
	if e := byPath["Library/Caches/com.apple.iconservices.store/override.plist"]; e.Owner != "root:wheel" || e.Mode != "0644" {
		t.Fatalf("delta for override.plist = (owner=%q mode=%q), want (root:wheel, 0644)", e.Owner, e.Mode)
	}
}
