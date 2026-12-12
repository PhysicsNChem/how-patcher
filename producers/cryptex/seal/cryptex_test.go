package cryptex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestCacheManifestPython(t *testing.T) {
	r, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b := make([]byte, 104)
	copy(b, "dyld_v1  x86_64")
	for i := range 16 {
		b[88+i] = byte(i)
	}
	if err = r.WriteFile(prefix, b, 0644); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(map[string]any{"files": map[string]string{prefix: fmt.Sprintf("%x", sha256.Sum256(b))}, "cache_uuid": "00010203-0405-0607-0809-0a0b0c0d0e0f"})
	goBytes, err := CacheManifest(context.Background(), r, spec)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = json.Unmarshal(goBytes, &got); err != nil {
		t.Fatal(err)
	}
	if got["recipe"] != "golden-gate-shared-cache-install" || got["pack"] != "base" {
		t.Fatalf("unexpected manifest header: %s", string(goBytes))
	}
	filesMap, _ := got["files"].(map[string]any)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(b))
	wantKey := "System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld/" + prefix
	entry, _ := filesMap[wantKey].(map[string]any)
	if entry == nil || entry["sha256"] != wantHash {
		t.Fatalf("unexpected manifest entry for %s: %s", wantKey, string(goBytes))
	}
	if err = r.WriteFile(prefix+".extra", []byte("extra"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = CacheManifest(context.Background(), r, spec); err == nil {
		t.Fatal("accepted unpinned file")
	}
}

func TestCopiedCryptexContents(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	for _, p := range []string{"bin", ".Trashes"} {
		if err := os.Mkdir(filepath.Join(source, p), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for p, s := range map[string]string{"bin/command": "executable", ".Trashes/junk": "skip"} {
		if err := os.WriteFile(filepath.Join(source, p), []byte(s), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(source, "bin/command"), os.ModeSetuid|0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bin/command", filepath.Join(source, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(target, ".Trashes"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".Trashes", "own"), []byte("own"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(context.Background(), source, target, apple); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(target, "bin/command")); err != nil || st.Mode()&os.ModeSetuid == 0 {
		t.Fatal("set-ID mode lost", err)
	}
	if link, err := os.Readlink(filepath.Join(target, "alias")); err != nil || link != "bin/command" {
		t.Fatal("symlink changed", link, err)
	}
	if _, err := os.Stat(filepath.Join(target, ".Trashes", "own")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, ".Trashes", "junk")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("copied APFS folder contents")
	}
}
