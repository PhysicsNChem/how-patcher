package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestV3CommandsOnHD4000Planes(t *testing.T) {
	patchesDir := filepath.Join("..", "..", "patches")

	// 1. v3 check
	var out bytes.Buffer
	cmd := v3Cmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"check", "--dir", patchesDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("v3 check failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "hd4000-planes") || !strings.Contains(out.String(), "ok:") {
		t.Fatalf("unexpected v3 check output:\n%s", out.String())
	}

	// 2. v3 digest
	out.Reset()
	cmd = v3Cmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"digest", filepath.Join(patchesDir, "metal", "hd4000-planes.patch.json")})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("v3 digest failed: %v", err)
	}
	digest := strings.TrimSpace(out.String())
	if len(digest) != 64 {
		t.Fatalf("expected 64-char hex digest, got %q", digest)
	}

	// 3. v3 plan matching MacBookPro9,2 (runs across all schema 3 patches)
	out.Reset()
	cmd = v3Cmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"plan", "--dir", patchesDir,
		"--os", "26B131", "--donor", "25G342", "--gpu", "intel-ivb",
		"--release", "--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("v3 plan failed: %v\n%s", err, out.String())
	}
	var parsed struct {
		Selected []struct {
			Patch struct {
				ID string `json:"id"`
			} `json:"patch"`
			ContentDigest string `json:"content_digest"`
		} `json:"selected"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal v3 plan JSON: %v", err)
	}
	foundHD4000 := false
	for _, s := range parsed.Selected {
		if s.Patch.ID == "hd4000-planes" {
			foundHD4000 = true
			if s.ContentDigest != digest {
				t.Fatalf("hd4000-planes digest mismatch in plan: %s != %s", s.ContentDigest, digest)
			}
		}
	}
	if !foundHD4000 {
		t.Fatalf("hd4000-planes missing from MacBookPro9,2 release plan (%d selected)", len(parsed.Selected))
	}

	// 4. v3 plan with --disable excludes hd4000-planes
	out.Reset()
	cmd = v3Cmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"plan", "--dir", patchesDir,
		"--os", "26B131", "--donor", "25G342", "--gpu", "intel-ivb",
		"--disable", "hd4000-planes", "--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("v3 plan --disable failed: %v", err)
	}
	parsed.Selected = nil
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal v3 plan --disable JSON: %v", err)
	}
	for _, s := range parsed.Selected {
		if s.Patch.ID == "hd4000-planes" {
			t.Fatalf("expected hd4000-planes to be excluded by --disable")
		}
	}
}
