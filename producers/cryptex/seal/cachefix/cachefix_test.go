package cachefix

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The tests here make small cache families of their own (no Apple bytes) and verify Go cachefix planners.

const (
	recipe   = "../../../../cryptex/seal/cachefix/data"
	testBase = 0x7ff800000000
	imageGap = 0x20000
)

// family writes a one-file cache family of ARCH into DIR: the header's tables and each image at its own address.
func family(t *testing.T, dir, arch string, slide uint32, images map[string]func(address uint64) []byte, order ...string) {
	t.Helper()
	size := 0x4000 + imageGap*len(order)
	data := make([]byte, size)
	copy(data, "dyld_v1  "+arch)
	if arch == "x86_64" {
		copy(data, "dyld_v1  x86_64")
	}
	le.PutUint32(data[16:], 0x200) // mappings
	le.PutUint32(data[20:], 1)
	le.PutUint64(data[0x200:], testBase)
	le.PutUint64(data[0x208:], uint64(size))
	le.PutUint32(data[0x138:], 0x240) // mappings with slide info
	le.PutUint32(data[0x13c:], 1)
	le.PutUint64(data[0x240:], testBase)
	le.PutUint64(data[0x248:], uint64(size))
	if slide != 0 {
		le.PutUint64(data[0x240+24:], 0x2c0)
		le.PutUint64(data[0x240+32:], 40)
		le.PutUint32(data[0x2c0:], slide)
	}
	le.PutUint32(data[0x1c0:], 0x400) // images
	le.PutUint32(data[0x1c4:], uint32(len(order)))
	names := 0x1000
	for i, path := range order {
		address := uint64(testBase + 0x4000 + imageGap*i)
		le.PutUint64(data[0x400+32*i:], address)
		le.PutUint32(data[0x400+32*i+24:], uint32(names))
		copy(data[names:], path)
		names += len(path) + 1
		body := images[path](address)
		if len(body) > imageGap {
			t.Fatal("image too large")
		}
		copy(data[0x4000+imageGap*i:], body)
	}
	if err := os.WriteFile(filepath.Join(dir, "dyld_shared_cache_"+arch), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type sect struct {
	name      string
	off, size uint64
}

// machO is an x86_64 Mach-O header for an image at ADDRESS whose __TEXT has SECTIONS.
func machO(address uint64, size int, sections ...sect) []byte {
	data := make([]byte, size)
	le.PutUint32(data, 0xfeedfacf)
	le.PutUint32(data[4:], 0x1000007)
	le.PutUint32(data[12:], 6)
	le.PutUint32(data[16:], 1)
	le.PutUint32(data[20:], uint32(72+80*len(sections)))
	le.PutUint32(data[32:], 0x19)
	le.PutUint32(data[36:], uint32(72+80*len(sections)))
	copy(data[40:], "__TEXT")
	le.PutUint64(data[56:], address)
	le.PutUint64(data[64:], uint64(size))
	le.PutUint32(data[96:], uint32(len(sections)))
	for i, s := range sections {
		row := data[104+80*i:]
		copy(row, s.name)
		copy(row[16:], "__TEXT")
		le.PutUint64(row[32:], address+s.off)
		le.PutUint64(row[40:], s.size)
	}
	return data
}

func locators(t *testing.T) Locators {
	t.Helper()
	var l Locators
	load(t, recipe+"/compat-locators.json", &l)
	return l
}

// codeImage is an image with the instruction shapes of IMAGE, each at a place of its own, moved by SHIFT.
func codeImage(t *testing.T, image string, shift int, twice bool) func(uint64) []byte {
	return func(address uint64) []byte {
		data := machO(address, 0x10000, sect{"__text", 0x1100, 0xd000}, sect{"__stubs", 0xf000, 0x100})
		var sites []int
		for i, r := range locators(t)[image] {
			start := 0x1200 + i*0x100 + shift
			var pattern []byte
			for _, token := range strings.Fields(r.Pattern) {
				b, _ := hex.DecodeString(strings.ReplaceAll(token, "??", "00"))
				pattern = append(pattern, b...)
			}
			copy(data[start:], pattern)
			if twice && i == 1 {
				copy(data[0x9000:], pattern)
			}
			sites = append(sites, start+int(r.Offset))
		}
		switch image {
		case "MultitouchSupport":
			data[sites[0]+4] = 0x2a
			le.PutUint32(data[sites[3]+13:], 0x100)
			le.PutUint32(data[sites[3]+27:], 0x100-14)
		case "CoreRoutine":
			le.PutUint32(data[sites[0]+9:], uint32(0xf000-(sites[0]+13)))
		}
		return data
	}
}

func modelImage(list string) func(uint64) []byte {
	return func(address uint64) []byte {
		data := machO(address, 0x1000, sect{"__text", 0x400, 16}, sect{"__const", 0x500, uint64(len(list))}, sect{"__cstring", 0x800, 1})
		copy(data[0x500:], list)
		return data
	}
}

func asRows(p *Plan) map[string][][]any {
	out := map[string][][]any{}
	for _, n := range p.Names() {
		out[n] = [][]any{}
		for _, e := range p.Edits(n) {
			out[n] = append(out[n], []any{float64(e.Offset), hex.EncodeToString(e.Before), hex.EncodeToString(e.After), e.Reason})
		}
	}
	return out
}

func TestCodeRepairs(t *testing.T) {
	gates := Gates{Images: []struct {
		Path    string `json:"path"`
		Feature string `json:"feature"`
	}{{"/gate", "Sidecar"}}}

	targets := []struct {
		model   string
		renamed string
	}{
		{"MacBookPro9,2", "NacBookPro9,2"},
		{"iMac13,2", "iNac13,2"},
		{"iMac13,1", "iNac13,1"},
		{"MacBookPro10,1", "NacBookPro10,1"},
	}

	cases := []struct {
		name      string
		shift     int
		twice     bool
		list      string
		wantOK    bool
		wantGates bool
	}{
		{
			"as authored", 0, false,
			"\x00MacBookAir7,2\x00MacBookPro9,1\x00MacBookPro9,2\x00MacBookPro10,1\x00MacBookPro11,1\x00iMac13,1\x00iMac13,2\x00iMac13,3\x00",
			true, true,
		},
		{
			"moved", 0x333, false,
			"\x00MacBookPro9,2\x00MacBookPro9,2\x00iMac13,2\x00iMac13,2\x00iMac13,1\x00iMac13,1\x00MacBookPro10,1\x00MacBookPro10,1\x00",
			true, false,
		},
		{
			"a shape twice", 0, true,
			"\x00hello\x00MacBookPro9,2\x00MacBookPro10,1\x00hello\x00iMac13,2\x00iMac13,3\x00",
			false, false,
		},
		{
			"another model", 7, false,
			"\x00MacBookPro9,1\x00MacBookPro9,23\x00MacBookPro10,1\x00",
			true, false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			family(t, dir, "x86_64", 0, map[string]func(uint64) []byte{
				multitouch:       codeImage(t, "MultitouchSupport", c.shift, c.twice),
				endpointSecurity: codeImage(t, "libEndpointSecurity.dylib", c.shift, c.twice),
				coreRoutine:      codeImage(t, "CoreRoutine", c.shift, c.twice),
				"/gate":          modelImage(c.list),
			}, multitouch, endpointSecurity, coreRoutine, "/gate")

			x, err := OpenX86(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()

			l := locators(t)
			ours, err := x.Trackpad(l)
			if (err == nil) != c.wantOK {
				t.Errorf("trackpad: err=%v wantOK=%v", err, c.wantOK)
			}
			if c.name == "as authored" && (err != nil || len(ours.Edits(Stem)) != 6) {
				t.Fatal("the authored image must give six edits", err)
			}
			if _, err = x.EndpointSecurity(l); (err == nil) != c.wantOK {
				t.Errorf("endpoint security: err=%v wantOK=%v", err, c.wantOK)
			}
			if _, err = x.CoreRoutine(l); (err == nil) != c.wantOK {
				t.Errorf("core routine: err=%v wantOK=%v", err, c.wantOK)
			}

			for _, target := range targets {
				data := []byte(`{"model_gates":{"renamed":"` + target.renamed + `"}}`)
				p, err := x.ModelGates(gates, Target{
					Model: target.model,
					Data:  data,
				})
				if (err == nil) != c.wantGates {
					t.Errorf("model gates for %s: err=%v wantOK=%v", target.model, err, c.wantGates)
				}
				if c.wantGates && err == nil {
					edits := p.Edits(Stem)
					if len(edits) != 1 ||
						!bytes.Equal(edits[0].Before, []byte(target.model)) ||
						!bytes.Equal(edits[0].After, []byte(target.renamed)) {
						t.Errorf("model gates for %s: got edits %#v; want one %q -> %q",
							target.model, edits, target.model, target.renamed)
					}
				}
			}
		})
	}

	// A target without model gates shall get no edit and read no cache.
	if p, err := (&X86{}).ModelGates(gates, Target{
		Model: "MacBookPro9,2",
		Data:  []byte(`{}`),
	}); err != nil || len(p.Names()) != 0 {
		t.Fatal(p, err)
	}

	if _, err := (&X86{}).ModelGates(gates, Target{
		Data: []byte(`{"model_gates":{"renamed":"NacBookPro9,2"}}`),
	}); err == nil {
		t.Fatal("model gates without a model were planned")
	}
}

// swiftImage is an image with Swift sections: a struct "Thing" in module "Mod", a protocol "Proto", and one
// conformance of Thing to Proto whose type reference is right or, with BROKEN, left pointing at zeros. TWICE lists
// Thing a second time.
func swiftImage(broken, twice bool) func(uint64) []byte {
	return func(address uint64) []byte {
		data := machO(address, 0x2000, sect{"__text", 0x400, 16}, sect{"__swift5_types", 0x1000, 12},
			sect{"__swift5_proto", 0x1010, 4}, sect{"__swift5_protos", 0x1020, 8})
		rel := func(at, to int) { le.PutUint32(data[at:], uint32(int32(to-at))) }
		copy(data[0x1800:], "Mod\x00Thing\x00Proto\x00Other\x00")
		// module 0x1100, struct 0x1120, protocol 0x1140, conformance 0x1160, a pointer slot 0x1180
		le.PutUint32(data[0x1100:], 0)
		rel(0x1108, 0x1800)
		le.PutUint32(data[0x1120:], 17)
		rel(0x1124, 0x1100)
		rel(0x1128, 0x1804)
		le.PutUint32(data[0x1140:], 3)
		rel(0x1144, 0x1100)
		rel(0x1148, 0x180a)
		le.PutUint32(data[0x11a0:], 17) // a second struct, "Other"
		rel(0x11a4, 0x1100)
		rel(0x11a8, 0x1810)
		le.PutUint64(data[0x1180:], address+0x11a0)
		if twice { // the slot names Thing as well: two descriptors of one path
			le.PutUint64(data[0x1180:], address+0x1120)
		}
		rel(0x1000, 0x1120)                                           // a direct type
		le.PutUint32(data[0x1004:], uint32(int32(0x1180-0x1004))|1)   // an indirect one
		le.PutUint32(data[0x1008:], uint32(int32(0x100000-0x1008))|0) // one outside every mapping
		rel(0x1010, 0x1160)
		rel(0x1020, 0x1140)
		le.PutUint32(data[0x1024:], uint32(int32(0x1180-0x1024))|1) // not a protocol
		rel(0x1160, 0x1140)
		if broken {
			rel(0x1164, 0x1c00)
		} else {
			rel(0x1164, 0x1120)
		}
		return data
	}
}

func TestSwiftRepairs(t *testing.T) {
	dir, good := t.TempDir(), t.TempDir()
	family(t, dir, "x86_64", 0, map[string]func(uint64) []byte{"/swift": swiftImage(true, false)}, "/swift")
	family(t, dir, "arm64e", 0, map[string]func(uint64) []byte{"/swift": swiftImage(false, false)}, "/swift")
	family(t, good, "x86_64", 0, map[string]func(uint64) []byte{"/swift": swiftImage(false, false)}, "/swift")
	images, totals, issues, err := VerifySwift(dir, "x86_64")
	if err != nil || images != 1 || totals != (Totals{3, 1, 2}) || len(issues) != 2 {
		t.Fatal(images, totals, issues, err)
	}
	ours, err := PlanSwift(dir, "")
	if err != nil || len(ours.Edits(Stem)) != 1 || ours.Edits(Stem)[0].Reason != "swift Mod.Thing: Mod.Proto type reference" {
		t.Fatal(ours, err)
	}
	// the repair makes the family the one with the right reference
	if err := Apply(filepath.Join(dir, Stem), ours.Edits(Stem)); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(filepath.Join(dir, Stem))
	b, _ := os.ReadFile(filepath.Join(good, Stem))
	if !bytes.Equal(a, b) {
		t.Fatal("the repaired family is not the family with the right reference")
	}
	// a type the image lists twice cannot be told apart: refused
	family(t, good, "x86_64", 0, map[string]func(uint64) []byte{"/swift": swiftImage(true, true)}, "/swift")
	family(t, good, "arm64e", 0, map[string]func(uint64) []byte{"/swift": swiftImage(false, false)}, "/swift")
	if _, err = PlanSwift(good, ""); err == nil {
		t.Fatal("a reference with two candidates was planned")
	}
	if paths, err := ImagePaths(dir); err != nil || !reflect.DeepEqual(paths, []string{"/swift"}) {
		t.Fatal(paths, err)
	}
}

func TestPrespecialization(t *testing.T) {
	dir, system := t.TempDir(), t.TempDir()
	family(t, dir, "x86_64", 0, map[string]func(uint64) []byte{"/usr/lib/a": swiftImage(false, false), "/usr/lib/b": modelImage("\x00"), "/usr/lib/dyld": modelImage("\x00")},
		"/usr/lib/a", "/usr/lib/b", "/usr/lib/dyld")
	main, _ := os.ReadFile(filepath.Join(dir, Stem))
	copy(main[0x58:], bytes.Repeat([]byte{0xab}, 16))
	os.WriteFile(filepath.Join(dir, Stem), main, 0o644)
	data := &Prespecialization{UUID: strings.Repeat("AB", 16), Overridden: []string{"/usr/lib/a"}, Dropped: map[string]int64{"/usr/lib/a": 3}, Blocked: json.RawMessage(`{}`)}
	json.Unmarshal([]byte(`{"`+Stem+`": {"edits": [{"at": 4096, "before": "2f75", "after": "0000", "reason": "r"}]}}`), &data.Files)
	plan, err := PlanPrespecialization(dir, data)
	if err != nil || len(plan.Edits(Stem)) != 1 {
		t.Fatal(plan, err)
	}
	put := func(rel string) {
		os.MkdirAll(filepath.Join(system, filepath.Dir(rel)), 0o755)
		os.WriteFile(filepath.Join(system, rel), []byte("x"), 0o644)
	}
	put("usr/lib/a")
	put("usr/lib/dyld") // dyld is never loaded from the cache: its file does not count
	g, err := GatePrespecialization(system, dir, data)
	if err != nil || g.Overridden != 1 || g.Dropped != 3 || len(g.Without) != 0 || len(g.Gone) != 0 {
		t.Fatal(g, err)
	}
	put("usr/lib/b") // an image without Swift metadata changes none of the edits: recorded, not refused
	if g, err = GatePrespecialization(system, dir, data); err != nil || !reflect.DeepEqual(g.Without, []string{"/usr/lib/b"}) {
		t.Fatal(g, err)
	}
	data.Overridden = []string{"/usr/lib/b"} // the System overrides a Swift image the edits were not made for
	_, err = GatePrespecialization(system, dir, data)
	var refusal *Refused
	if !asRefused(err, &refusal) || !strings.Contains(refusal.Text, "(new: ['/usr/lib/a']; each carries Swift metadata)") {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(system, "usr/lib/a")) // an image of the set that is not overridden is recorded
	data.Overridden = []string{"/usr/lib/a", "/usr/lib/b"}
	if g, err = GatePrespecialization(system, dir, data); err != nil || !reflect.DeepEqual(g.Gone, []string{"/usr/lib/a"}) {
		t.Fatal(g, err)
	}
	data.UUID = strings.Repeat("CD", 16)
	if _, err := PlanPrespecialization(dir, data); err == nil || !strings.Contains(err.Error(), "the edits are for") {
		t.Fatal(err)
	}
}

func asRefused(err error, to **Refused) bool {
	r, ok := err.(*Refused)
	*to = r
	return ok
}

// signedCache is a cache file of N pages of code and an Apple-shaped signature with 16 KiB pages.
func signedCache(t *testing.T, path string, pages int) {
	t.Helper()
	limit := pages * signPage
	data := make([]byte, limit)
	copy(data, "dyld_v1  x86_64")
	for i := 0x100; i < limit; i++ {
		data[i] = byte(i * 7)
	}
	ident := "com.apple.dyld.cache.x86_64.release\x00"
	cd := make([]byte, 88+len(ident)+64)
	for i, v := range []uint32{0xFADE0C02, uint32(len(cd)), 0x20400, 0x2, uint32(len(cd)), 88, 2, 0, uint32(limit)} {
		be.PutUint32(cd[4*i:], v)
	}
	cd[36], cd[37], cd[39] = 32, 2, 14
	be.PutUint64(cd[72:], 0x1234)
	copy(cd[88:], ident)
	sig := make([]byte, 20+len(cd))
	be.PutUint32(sig, 0xFADE0CC0)
	be.PutUint32(sig[4:], uint32(len(sig)))
	be.PutUint32(sig[8:], 1)
	be.PutUint32(sig[16:], 20)
	copy(sig[20:], cd)
	le.PutUint64(data[0x28:], uint64(limit))
	le.PutUint64(data[0x30:], uint64(len(sig)))
	if err := os.WriteFile(path, append(data, sig...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResign(t *testing.T) {
	dir := t.TempDir()
	path, copyPath := filepath.Join(dir, Stem), filepath.Join(dir, "copy")
	signedCache(t, path, 5)
	signedCache(t, copyPath, 5)
	wrote, err := Resign(path, false)
	if err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	signed, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	d, err := original(signed[:signPage], st.Size(), signed[5*signPage:])
	if err != nil || d.pageShift != 12 || d.flags != 2 || d.execLimit != 0x1234 || string(d.ident) != "com.apple.dyld.cache.x86_64.release" {
		t.Fatal(d, err)
	}
	if wrote, err := Resign(path, false); err != nil || wrote { // 4 KiB pages already: left alone
		t.Fatal(wrote, err)
	}
	// an edit, then the forced signature: other hashes, the same size
	if err := Apply(path, []Edit{{Offset: 0x2000, Before: signed[0x2000:0x2002], After: []byte{1, 2}}}); err != nil {
		t.Fatal(err)
	}
	if err := Apply(path, []Edit{{Offset: 0x2000, Before: signed[0x2000:0x2002], After: []byte{3, 4}}}); err == nil {
		t.Fatal("an edit over other bytes than planned was made")
	}
	if wrote, err := Resign(path, true); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	again, _ := os.ReadFile(path)
	if len(again) != len(signed) || bytes.Equal(again[5*signPage:], signed[5*signPage:]) {
		t.Fatal("the forced signature did not follow the edit")
	}
	// a file whose signature does not end the file is refused and not written
	os.WriteFile(copyPath, append(again, 0), 0o644)
	if _, err := Resign(copyPath, true); err == nil {
		t.Fatal("a signature that does not end the file was accepted")
	}
}

func TestCombine(t *testing.T) {
	thin := func(cpu uint32, fill byte) []byte {
		b := bytes.Repeat([]byte{fill}, 64)
		copy(b, "\xcf\xfa\xed\xfe")
		le.PutUint32(b[4:], cpu)
		le.PutUint32(b[8:], 3)
		return b
	}
	arm, intel := thin(0x100000c, 1), thin(0x1000007, 2)
	both, err := Combine(arm, intel)
	if err != nil || len(both) != 2*16384+64 || be.Uint32(both[4:]) != 2 || !bytes.Equal(both[16384:16384+64], arm) || !bytes.Equal(both[32768:], intel) {
		t.Fatal(len(both), err)
	}
	if same, err := Combine(both, intel); err != nil || &same[0] != &both[0] {
		t.Fatal("a file that has the slice already was changed", err)
	}
	if none, err := Combine([]byte("#!/bin/sh\n"), intel); err != nil || none != nil {
		t.Fatal(none, err)
	}
	if _, err := Combine(both[:40], intel); err == nil {
		t.Fatal("a universal file cut short was accepted")
	}
}

func TestShape(t *testing.T) {
	s, err := parseShape("aa ?? aa")
	if err != nil {
		t.Fatal(err)
	}
	if n, first := s.count([]byte{0, 0xaa, 1, 0xaa, 2, 0xaa, 0xaa}); n != 2 || first != 1 {
		t.Fatal(n, first) // overlapping places both count
	}
	if n, _ := s.count([]byte{0xaa, 0}); n != 0 {
		t.Fatal(n)
	}
	// as re.finditer: a place inside the one before is not one, and a place the test refuses takes none
	code := []byte{0xaa, 1, 0xaa, 2, 0xaa, 3, 0xaa, 0xaa, 4, 0xaa}
	if got := s.matches(code, nil); !reflect.DeepEqual(got, []int{0, 4, 7}) {
		t.Fatal(got)
	}
	if got := s.matches(code, func(at []byte) bool { return at[1] != 1 }); !reflect.DeepEqual(got, []int{2, 7}) {
		t.Fatal(got)
	}
	if _, err := parseShape("zz"); err == nil {
		t.Fatal("a shape that is no hex was read")
	}
}

func TestPrespecializationFilesArrayAndMapFormats(t *testing.T) {
	mapJSON := `{
		"cache_uuid": "5110770362BA38CD88A069B985B64F5A",
		"files": {
			"dyld_shared_cache_x86_64": {"edits": [{"at": 16, "before": "0102", "after": "0304", "reason": "main"}]},
			"dyld_shared_cache_x86_64.06": {"edits": [{"at": 32, "before": "0506", "after": "0708", "reason": "sub"}]}
		}
	}`
	arrJSON := `{
		"cache_uuid": "5110770362BA38CD88A069B985B64F5A",
		"files": [
			{"file": "main", "edits": [{"at": 16, "before": "0102", "after": "0304", "reason": "main"}]},
			{"file": ".06", "path": "/mnt/System/Library/dyld/dyld_shared_cache_x86_64.06", "edits": [{"at": 32, "before": "0506", "after": "0708", "reason": "sub"}]}
		]
	}`
	var fromMap, fromArr Prespecialization
	if err := json.Unmarshal([]byte(mapJSON), &fromMap); err != nil {
		t.Fatalf("unmarshal map format: %v", err)
	}
	if err := json.Unmarshal([]byte(arrJSON), &fromArr); err != nil {
		t.Fatalf("unmarshal array format: %v", err)
	}
	em, err := fromMap.Edits()
	if err != nil {
		t.Fatalf("fromMap.Edits: %v", err)
	}
	ea, err := fromArr.Edits()
	if err != nil {
		t.Fatalf("fromArr.Edits: %v", err)
	}
	if !reflect.DeepEqual(em, ea) {
		t.Fatalf("edits differ:\nmap: %#v\narr: %#v", em, ea)
	}
}
