package artifact

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIdentityKeyDeterministic(t *testing.T) {
	h1 := DigestBytes([]byte("producer-v1"))
	inA := DigestBytes([]byte("input-a"))
	inB := DigestBytes([]byte("input-b"))
	id1 := Identity{
		Scope:        ScopeCacheFamily,
		Producer:     "cryptex.seal",
		ProducerHash: h1,
		Inputs:       map[string]Digest{"a": inA, "b": inB},
	}
	id2 := Identity{
		Scope:        ScopeCacheFamily,
		Producer:     "cryptex.seal",
		ProducerHash: h1,
		Inputs:       map[string]Digest{"b": inB, "a": inA},
	}
	if err := id1.Validate(); err != nil {
		t.Fatal(err)
	}
	if id1.Key() != id2.Key() {
		t.Fatalf("key mismatch: %s vs %s", id1.Key(), id2.Key())
	}
	id2.ProducerHash = DigestBytes([]byte("producer-v2"))
	if id1.Key() == id2.Key() {
		t.Fatal("changing producer hash must change identity key")
	}
}

func TestTreeCanonicalizeAndFAT32Hygiene(t *testing.T) {
	d := DigestBytes([]byte("hello"))
	tr := &Tree{
		Entries: []TreeEntry{
			{Path: "EFI/OC/OpenCore.efi", Kind: KindFile, Digest: d, Mode: 0o644, Flags: []string{"uchg", "hidden", "uchg"}},
			{Path: "EFI/BOOT/BOOTx64.efi", Kind: KindFile, Digest: d, Mode: 0o644},
		},
		FAT32: true,
	}
	tr.Canonicalize()
	if err := tr.Validate(); err != nil {
		t.Fatalf("valid FAT32 tree rejected: %v", err)
	}
	if tr.Entries[0].Path != "EFI/BOOT/BOOTx64.efi" {
		t.Fatalf("entries not sorted: %+v", tr.Entries)
	}

	// AppleDouble file must fail FAT32 hygiene.
	bad := &Tree{
		Entries: []TreeEntry{
			{Path: "EFI/OC/._config.plist", Kind: KindFile, Digest: d},
		},
		FAT32: true,
	}
	bad.Canonicalize()
	if err := bad.Validate(); err == nil {
		t.Fatal("expected AppleDouble file to fail FAT32 hygiene")
	}

	// Case-insensitive collision must fail FAT32 hygiene.
	collide := &Tree{
		Entries: []TreeEntry{
			{Path: "EFI/OC/Config.plist", Kind: KindFile, Digest: d},
			{Path: "EFI/OC/config.plist", Kind: KindFile, Digest: d},
		},
		FAT32: true,
	}
	collide.Canonicalize()
	if err := collide.Validate(); err == nil {
		t.Fatal("expected case-insensitive collision to fail FAT32 hygiene")
	}
}

func TestInventoryRejectsOSBuildAndMacModels(t *testing.T) {
	d := DigestBytes([]byte("macho"))
	good := &Inventory{
		Subject: "system-root",
		Entries: []InventoryEntry{
			{Path: "usr/lib/libSystem.B.dylib", Kind: KindFile, Digest: d, Archs: []string{"x86_64", "arm64e"}},
		},
		Capabilities: []string{"macho:arm64e", "dyld:shared-cache"},
	}
	good.Canonicalize()
	if err := good.Validate(); err != nil {
		t.Fatalf("valid inventory rejected: %v", err)
	}

	for _, bad := range []string{"system-26B131", "donor-25G342", "99Z999", "MacBookPro9,2", "SyntheticMac99,1"} {
		inv := &Inventory{Subject: bad}
		inv.Canonicalize()
		if err := inv.Validate(); err == nil {
			t.Errorf("expected inventory subject %q to be rejected", bad)
		}
	}
}

func TestDirViewAndMapView(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f.txt")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	dv, err := OpenDirView("test", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer dv.Close()
	got, err := dv.ReadFile("sub/f.txt")
	if err != nil || string(got) != "abc" {
		t.Fatalf("DirView.ReadFile: %q %v", got, err)
	}

	mv := NewMapView("mem", map[string]MapFile{
		"sub/f.txt": {Data: []byte("abc"), Mode: 0o644, ModTime: time.Unix(12345, 0)},
		"sub/link":  {Target: "f.txt"},
	})
	got, err = mv.ReadFile("sub/f.txt")
	if err != nil || string(got) != "abc" {
		t.Fatalf("MapView.ReadFile: %q %v", got, err)
	}
	tgt, err := mv.ReadLink("sub/link")
	if err != nil || tgt != "f.txt" {
		t.Fatalf("MapView.ReadLink: %q %v", tgt, err)
	}
}
