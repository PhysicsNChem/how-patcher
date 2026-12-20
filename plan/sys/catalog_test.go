package engine

import (
	"path/filepath"
	"testing"
)

func TestCatalogForTheProvenMac(t *testing.T) {
	top, _ := filepath.Abs("../..")
	r, err := LoadRelease("testdata/release.json")
	if err != nil {
		t.Fatal(err)
	}
	c := LoadCatalog(top, r)
	if c.ByID["base"] == nil || c.ByID["metal-3802"] == nil {
		t.Fatal("the catalog reads packs/*.json")
	}
	var m Model
	for _, x := range LoadModels(top) {
		if x.ID == "MacBookPro9,2" {
			m = x
		}
	}
	if m.BoardID == "" {
		t.Fatal("MacBookPro9,2 is in OCLP's model table")
	}
	mac := Mac{Model: m.ID, BoardID: m.BoardID, Patchsets: m.Patchsets}
	var detected []string
	for _, p := range c.Packs {
		if p.Detected(mac) {
			detected = append(detected, p.Name)
		}
	}
	// The packs the proven Mac's target detects (release/sets/golden-gate-26B131 is built from these).
	want := map[string]bool{"base": true, "mbp92": true, "intel-hd4000": true, "metal-3802": true, "wifi-broadcom-modern": true, "audio-modern": true}
	for _, d := range detected {
		if !want[d] {
			t.Errorf("detected %s on the 9,2", d)
		}
		delete(want, d)
	}
	for w := range want {
		t.Errorf("%s not detected on the 9,2", w)
	}
	kept, deferred := c.Coverage(m, detected)
	if len(deferred) != 0 || len(kept) != len(m.Hardware) {
		t.Fatalf("every hardware item of the 9,2 is covered by its packs: kept %v deferred %v", kept, deferred)
	}
	// Without the Metal pack the graphics item is deferred, never half installed.
	var noMetal []string
	for _, d := range detected {
		if d != "metal-3802" {
			noMetal = append(noMetal, d)
		}
	}
	if _, deferred := c.Coverage(m, noMetal); len(deferred) != 1 {
		t.Fatalf("without metal-3802 the graphics item is deferred: %v", deferred)
	}
}

func TestCheckoutCatalogSupportsMacHardware(t *testing.T) {
	top, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	c := LoadCatalog(top, &Release{Channel: "checkout"})

	var model Model
	for _, m := range LoadModels(top) {
		if m.ID == "MacBookPro9,2" {
			model = m
			break
		}
	}
	if model.BoardID == "" {
		t.Fatal("MacBookPro9,2 missing from model catalog")
	}

	want := map[string]bool{
		"Graphics": true,
		"Wi-Fi":    true,
		"Audio":    true,
	}

	for _, check := range c.Support(model) {
		if _, ok := want[check.Name]; !ok {
			continue
		}
		if check.State != OK {
			t.Errorf("%s unexpectedly unsupported: %+v", check.Name, check)
		}
		delete(want, check.Name)
	}

	for name := range want {
		t.Errorf("missing hardware check: %s", name)
	}
}
