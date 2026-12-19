package detect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/sys"
)

// The tree these tests read is the one this package is in.
func realTree(t *testing.T) *Tree {
	t.Helper()
	tree, err := Open("../..")
	if err != nil {
		t.Fatal(err)
	}
	tree.Composed = filepath.Join(realpath(t.TempDir()), "composed")
	return tree
}

// A property list as ioreg -a prints it.
func plist(v any) []byte { return engine.EncodePlist(v) }

func pci(vendor, device, class uint32, name string) map[string]any {
	le := func(n uint32) []byte { return []byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)} }
	return map[string]any{"vendor-id": le(vendor), "device-id": le(device), "class-code": le(class), "name": []byte(name + "\x00")}
}

func utf16le(s string) []byte {
	var out []byte
	for _, r := range s + "\x00" {
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}

// mac is a fake Mac: the proven laptop unless changed. A nil answer is a tool that fails.
type mac struct {
	model, board, machine, firmware string
	cpu, features                   string
	devices                         []any
	answers                         map[string][]byte // by command, in place of the usual answer
	fails                           []string
}

func bcm4331() any {
	return pci(0x14e4, 0x4331, 0x028000, "BCM4331")
}

func ivyBridgeGraphics() any {
	return pci(0x8086, 0x0166, 0x030000, "Intel HD Graphics")
}
func ivyBridgeAudio() any {
	return pci(0x8086, 0x1e20, 0x040300, "Intel HD Audio")
}

func bcm57766() any {
	return pci(0x14e4, 0x1686, 0x020000, "BCM57766 Ethernet")
}
func bcm57765() any {
	return pci(0x14e4, 0x16b4, 0x020000, "BCM57765 Ethernet")
}

func macBookPro92() *mac {
	return &mac{
		model:    "MacBookPro9,2",
		board:    "Mac-6F01561E16C75D06",
		machine:  "x86_64",
		firmware: "Apple",
		cpu:      "Intel(R) Core(TM) i5-3210M CPU @ 2.50GHz",
		features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1 SSE4.2 POPCNT AES AVX1.0 RDRAND F16C",
		devices: []any{
			ivyBridgeGraphics(),
			bcm4331(),
			ivyBridgeAudio(),
			bcm57765(),
		},
	}
}

// macBookPro101 is the 2012 15-inch MacBook Pro: Intel Ivy Bridge iGPU plus an NVIDIA Kepler dGPU,
// with a non-standard GMUX managed by the SMC switching the panel between them without dropping frames.
// Its display topology differs from the 2012 iMac, where the Kepler dGPU is wired straight to the panel.
func macBookPro101() *mac {
	return &mac{
		model:    "MacBookPro10,1",
		board:    "Mac-C3EC7CD22292981F",
		machine:  "x86_64",
		firmware: "Apple",
		cpu:      "Intel(R) Core(TM) i7-3720QM CPU @ 2.60GHz",
		features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1 SSE4.2 POPCNT AES AVX1.0 RDRAND F16C",
		devices: []any{
			ivyBridgeGraphics(),
			bcm4331(),
			ivyBridgeAudio(),
			pci(0x10de, 0x0fd5, 0x030000, "GeForce GT 650M"),
		},
	}
}

// iMac131 is the 21.5-inch Late 2012 iMac: a single NVIDIA Kepler dGPU wired straight to the panel,
// The Intel iGPU is disabled in firmware; there is no GMUX.
func iMac131() *mac {
	return &mac{model: "iMac13,1", board: "Mac-00BE6ED71E35EB86", machine: "x86_64", firmware: "Apple",
		cpu:      "Intel(R) Core(TM) i5-3335S CPU @ 2.70GHz",
		features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1 SSE4.2 POPCNT AES AVX1.0 RDRAND F16C",
		devices: []any{bcm4331(),
			ivyBridgeAudio(),
			pci(0x10de, 0x0fd5, 0x030000, "GeForce GT 650M"),
			bcm57766(),
		},
	}
}

// iMac132 is the 27-inch Late 2012 iMac: a single NVIDIA Kepler dGPU (GTX 660M) wired straight to the panel.
// The Intel iGPU is disabled in firmware; there is no GMUX.
func iMac132() *mac {
	return &mac{model: "iMac13,2", board: "Mac-FC02E91DDD3FA6A4", machine: "x86_64", firmware: "Apple",
		cpu:      "Intel(R) Core(TM) i5-3470S CPU @ 2.90GHz",
		features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1 SSE4.2 POPCNT AES AVX1.0 RDRAND F16C",
		devices: []any{bcm4331(),
			ivyBridgeAudio(),
			pci(0x10de, 0x0fe0, 0x030000, "GeForce GTX 660M"),
			bcm57766(),
		},
	}
}

// cpuTooOld is a synthetic fixture whose CPU falls below Hao's runtime floor, used to test the CPU refusal path.
func cpuTooOld() *mac {
	return &mac{model: "MacBookPro5,3", board: "Mac-F22587C8", machine: "x86_64", firmware: "Apple",
		cpu:      "Intel(R) Core(TM)2 Duo T9600 @ 2.80GHz",
		features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1", devices: nil}
}

func (m *mac) Run(ctx context.Context, argv ...string) ([]byte, error) {
	cmd := strings.Join(argv, " ")
	if argv[0] == "/bin/ls" {
		return engine.System{}.Run(ctx, argv...)
	}
	if out, ok := m.answers[cmd]; ok {
		return out, nil
	}
	if slices.Contains(m.fails, cmd) {
		return nil, errors.New("exit status 1")
	}
	switch cmd {
	case "sysctl -n hw.model":
		return []byte(m.model + "\n"), nil
	case "sysctl -n machdep.cpu.brand_string":
		return []byte(m.cpu + "\n"), nil
	case "sysctl -n hw.memsize":
		return []byte("8589934592\n"), nil
	case "uname -m":
		return []byte(m.machine + "\n"), nil
	case "sysctl -n machdep.cpu.features":
		if m.features == "" {
			return nil, errors.New("unknown oid")
		}
		return []byte(m.features + "\n"), nil
	case "sysctl -n machdep.cpu.leaf7_features":
		if m.features == "" {
			return nil, errors.New("unknown oid")
		}
		return []byte("RDWRFSGS SMEP ERMS\n"), nil
	case "ioreg -a -r -d 1 -c IOPlatformExpertDevice":
		pe := map[string]any{"model": []byte(m.model + "\x00"), "IOPlatformSerialNumber": "NOT-A-REAL-SERIAL"}
		if m.board != "" {
			pe["board-id"] = []byte(m.board + "\x00")
		}
		return plist([]any{pe}), nil
	case "ioreg -a -r -c IOPCIDevice":
		if len(m.devices) == 0 {
			return nil, nil // ioreg prints nothing when nothing matches
		}
		return plist(m.devices), nil
	case "ioreg -a -r -p IODeviceTree -n efi -d 1":
		if m.firmware == "" {
			return nil, nil
		}
		return plist([]any{map[string]any{"firmware-vendor": utf16le(m.firmware)}}), nil
	}
	return nil, errors.New("not answered: " + cmd)
}

func TestReadMacBookPro92(t *testing.T) {
	f, err := Read(context.Background(), macBookPro92())
	if err != nil {
		t.Fatal(err)
	}
	if f.Model != "MacBookPro9,2" || f.Board != "Mac-6F01561E16C75D06" || f.Machine != "x86_64" || f.Firmware != "Apple" || f.Memory != 8<<30 {
		t.Errorf("facts: %+v", f)
	}
	want := []Device{{"8086", "0166", "0300", "gpu", "Intel HD Graphics"}, {"14e4", "4331", "0280", "wifi", "BCM4331"},
		{"8086", "1e20", "0403", "audio", "Intel HD Audio"}, {"14e4", "16b4", "0200", "ethernet", "BCM57765 Ethernet"}}
	if !slices.Equal(f.Devices, want) {
		t.Errorf("devices: %+v", f.Devices)
	}
	if !slices.Contains(f.Features, "AVX1.0") || !slices.IsSorted(f.Features) || slices.Contains(f.Features, "AVX2") {
		t.Errorf("features: %v", f.Features)
	}
	p, err := realTree(t).Profile(f)
	if err != nil {
		t.Fatal(err)
	}
	if !p.ProvenModel || p.Source.Kind != "recorded" || len(p.Unknown) != 0 || !slices.Contains(p.Packs, "intel-hd4000") {
		t.Errorf("profile: proven %v, from %s, packs %q", p.ProvenModel, p.Source.Kind, p.Packs)
	}
	if bytes.Contains(p.File(), []byte("SERIAL")) {
		t.Error("the profile file holds the serial number")
	}
}

func stopOf(t *testing.T, err error) *work.Stop {
	t.Helper()
	var stop *work.Stop
	if !errors.As(err, &stop) {
		t.Fatalf("not a Stop: %v", err)
	}
	if stop.What == "" || stop.Left != untouched || len(stop.Do) == 0 {
		t.Errorf("a Stop that does not say what, what state things are in and what to do: %+v", stop)
	}
	return stop
}

// hung is a tool that never answers.
type hung struct{ *mac }

func (h hung) Run(ctx context.Context, argv ...string) ([]byte, error) {
	if argv[0] == "ioreg" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.mac.Run(ctx, argv...)
}

func TestAToolThatFailsHangsOrAnswersNonsense(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		h    engine.Host
		why  string
		slow bool
	}{
		"sysctl fails":               {&mac{fails: []string{"sysctl -n hw.model"}}, "sysctl -n hw.model failed", false},
		"no model":                   {&mac{answers: map[string][]byte{"sysctl -n hw.model": []byte("\n")}}, "sysctl -n hw.model answered something hao cannot read", false},
		"ioreg fails":                {&mac{model: "X1,1", fails: []string{"ioreg -a -r -d 1 -c IOPlatformExpertDevice"}}, "ioreg -a -r -d 1 -c IOPlatformExpertDevice failed", false},
		"ioreg prints no plist":      {&mac{model: "X1,1", answers: map[string][]byte{"ioreg -a -r -c IOPCIDevice": []byte("ioreg: error 0x10000003\n")}}, "ioreg -a -r -c IOPCIDevice answered something hao cannot read", false},
		"ioreg prints a wrong plist": {&mac{model: "X1,1", answers: map[string][]byte{"ioreg -a -r -c IOPCIDevice": plist(map[string]any{"a": "b"})}}, "ioreg -a -r -c IOPCIDevice answered something hao cannot read", false},
		"ioreg hangs":                {hung{macBookPro92()}, "ioreg -a -r -d 1 -c IOPlatformExpertDevice took too long to answer", true},
	} {
		patience := Patience
		if c.slow {
			patience = time.Millisecond
		}
		_, err := read(reader{ctx, c.h, patience})
		if stop := stopOf(t, err); stop.What != "this Mac could not be read" || stop.Why != c.why {
			t.Errorf("%s: %v", name, stop)
		}
	}

	// what a Mac may rightly not have is no failure: no feature list, no firmware node, a board without an id, odd devices
	odd := &mac{
		model:   "MacBookPro9,2",
		machine: "x86_64",
		cpu:     "Intel(R) Core(TM) i5-3210M CPU @ 2.50GHz",
		devices: []any{
			map[string]any{"vendor-id": []byte{0x86, 0x80}, "device-id": int64(0x0166), "class-code": []byte{0, 0, 3, 0}, "model": "Intel HD"},
			map[string]any{"vendor-id": "text"},
			"not a device",
			map[string]any{},
		},
	}

	f, err := Read(ctx, odd)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Features) != 0 || f.Firmware != "" || f.Board != "" || len(f.Devices) != 1 || f.Devices[0] != (Device{"8086", "0166", "0300", "gpu", "Intel HD"}) {
		t.Errorf("facts: %+v", f)
	}

	// a person who gives up is not kept waiting, and it is not a Stop about the Mac
	gone, cancel := context.WithCancelCause(ctx)
	cancel(errors.New("closed"))
	if _, err := Read(gone, hung{macBookPro92()}); err == nil || err.Error() != "closed" {
		t.Errorf("an ended context: %v", err)
	}
}

func TestRecordedProfileWithKnownAndUnknownGPUs(t *testing.T) {
	tree := realTree(t)
	m := macBookPro101()

	// The MacBookPro10,1 fixture normally has a recognised NVIDIA GPU.
	// Replace its device ID with one absent from detect-rules.json.
	replacedNvidia := false
	for i, device := range m.devices {
		d, ok := device.(map[string]any)
		if !ok {
			continue
		}
		vendor, ok := d["vendor-id"].([]byte)
		if ok && len(vendor) >= 2 && vendor[0] == 0xde && vendor[1] == 0x10 {
			m.devices[i] = pci(0x10de, 0xffff, 0x030000, "Unrecognised NVIDIA GPU")
			replacedNvidia = true
			break
		}
	}
	if !replacedNvidia {
		t.Fatal("the MacBookPro10,1 fixture has no NVIDIA GPU to replace")
	}

	// Add a genuinely unknown GPU vendor: not Intel (8086), not NVIDIA (10de) and not AMD (1002) which are the only brands
	// that ever shipped in an Intel Mac. A vendor outside that whitelist must remain Unknown.
	m.devices = append(m.devices, pci(0xdead, 0xbeef, 0x030000, "Mystery GPU"))

	f, err := Read(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}

	p, err := tree.Profile(f)
	if err != nil {
		t.Fatal(err)
	}

	wantUnknown := []Unknown{
		{"gpu", "10de:ffff", "Unrecognised NVIDIA GPU"},
		{"gpu", "dead:beef", "Mystery GPU"},
	}

	if len(p.GPU) != 3 ||
		!slices.Equal(p.Unknown, wantUnknown) ||
		p.Source.Kind != "recorded" {
		t.Fatalf("profile: %d graphics cards, unknown %+v, from %s",
			len(p.GPU), p.Unknown, p.Source.Kind)
	}

	reasons := tree.notProven(p)
	for _, reason := range []string{
		"unknown GPU 10de:ffff (Unrecognised NVIDIA GPU): no rule picks its packs",
		"unknown GPU dead:beef (Mystery GPU): no rule picks its packs",
	} {
		if !slices.Contains(reasons, reason) {
			t.Errorf("missing reason %q: %q", reason, reasons)
		}
	}

	r, err := tree.Compose(p, "", true)
	if err != nil {
		t.Fatal(err)
	}

	if r, err = tree.Fit(r); err != nil {
		t.Fatal(err)
	}

	if r.Support != Partial ||
		!slices.ContainsFunc(r.Deferred, func(d string) bool {
			return strings.HasPrefix(d, "Graphics: Nvidia")
		}) {
		t.Errorf("support %s, kept %q, left out %q",
			r.Support, r.Kept, r.Deferred)
	}

	without := r.Without()
	if len(without) == 0 ||
		!strings.HasPrefix(without[0], "Graphics run in software") {
		t.Errorf("what it is without: %q", without)
	}

	var nvidia, mystery bool

	for _, d := range list(get(get(r.Doc, "facts"), "devices")) {
		vendor := str(get(d, "vendor_id"))
		device := str(get(d, "device_id"))
		class := str(get(d, "class_code"))

		if vendor == "0x10de" && device == "0xffff" && class == "0x030000" {
			nvidia = true
		}
		if vendor == "0xdead" && device == "0xbeef" && class == "0x030000" {
			mystery = true
		}
	}

	if !nvidia {
		t.Error("the target does not retain the unrecognised NVIDIA GPU")
	}
	if !mystery {
		t.Error("the target does not retain the unknown GPU in its device facts")
	}
}

func TestNvidiaKeplerRecognition(t *testing.T) {
	tree := realTree(t)
	rules, err := tree.rules()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rules {
		if r.Vendor == "10de" && r.Role == "gpu" {
			ids = r.Devices
			break
		}
	}
	if len(ids) == 0 {
		t.Fatal("no NVIDIA Kepler rule found in detect-rules.json")
	}
	for _, id := range ids {
		t.Run(id, func(t *testing.T) {
			var n uint32
			for _, c := range []rune(id) {
				var d uint32
				switch {
				case c >= '0' && c <= '9':
					d = uint32(c - '0')
				case c >= 'a' && c <= 'f':
					d = uint32(c-'a') + 10
				case c >= 'A' && c <= 'F':
					d = uint32(c-'A') + 10
				}
				n = n<<4 | d
			}
			m := &mac{model: "iMac13,2", board: "Mac-FC02E91DDD3FA6A4", machine: "x86_64", firmware: "Apple",
				cpu:      "Intel(R) Core(TM) i5-3470S CPU @ 3.10GHz",
				features: "FPU SSE SSE2 SSE3 SSSE3 SSE4.1 SSE4.2 POPCNT AES AVX1.0 RDRAND F16C",
				devices:  []any{pci(0x10de, n, 0x030000, "Kepler GPU")}}
			f, err := Read(context.Background(), m)
			if err != nil {
				t.Fatal(err)
			}
			p, err := tree.Profile(f)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Unknown) != 0 {
				t.Fatalf("%s should be recognized, not unknown: %+v", id, p.Unknown)
			}
			found := false
			for _, match := range p.Matched {
				if match.Device == "10de:"+id && match.Family == "NVIDIA Kepler" {
					found = true
				}
			}
			if !found {
				t.Errorf("no Kepler match for %s: %+v", id, p.Matched)
			}
		})
	}
	// The "Nvidia Kepler" patch set must reach the profile so Compose can keep the Kepler graphics item.
	m := iMac132()
	f, err := Read(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	p, err := tree.Profile(f)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Patchsets, "Nvidia Kepler") {
		t.Errorf("the profile did not pick up the Nvidia Kepler patch set: %q", p.Patchsets)
	}
}

func TestTheProvenMacNeverChanges(t *testing.T) {
	tree := realTree(t)
	target, _ := os.ReadFile(filepath.Join(tree.targets(), "mbp92.json"))
	oclp, _ := os.ReadFile(tree.recordedFile("mbp92"))
	r, err := tree.Compose(nil, "MacBookPro9,2", true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Support != Proven || r.Name != "mbp92" || !bytes.Equal(r.TargetBytes, target) || !bytes.Equal(r.ProfileBytes, oclp) {
		t.Errorf("the reviewed target is not given as it is: %s %s", r.Support, r.Name)
	}
	// without rule 1 it composes from OCLP's table alone, and must select what the reviewed target does
	c, err := tree.Compose(nil, "MacBookPro9,2", false)
	if err != nil {
		t.Fatal(err)
	}
	if c.Support != Composed || len(c.Deferred) != 0 || !pyjson.Equal(get(c.OCLP, "patchset_order"), get(r.OCLP, "patchset_order")) ||
		!pyjson.Equal(get(c.OCLP, "patches"), get(r.OCLP, "patches")) || !pyjson.Equal(get(c.Doc, "board_id"), get(r.Doc, "board_id")) ||
		!pyjson.Equal(get(get(c.Doc, "efi_build"), "settings"), get(get(r.Doc, "efi_build"), "settings")) || !slices.Equal(c.Packs, r.Packs) {
		t.Errorf("the composed view of the proven Mac differs from its reviewed target: %s, left out %q, packs %q", c.Support, c.Deferred, c.Packs)
	}
	f, err := tree.Fit(c)
	if err != nil || f.Overlay != "mbp92" || f.Base != "mbp92" {
		t.Errorf("fit: %v", err)
	}
}

// release is a small release with two images of the proven Mac, as tools/hao/tests/test_chosen.py has it.
func release(t *testing.T, change func(map[string]any)) string {
	t.Helper()
	const mbp, stock = "mbp92-26B131-beta-v0.0.1", "mbp92-26B131"
	row := func(names ...string) (out []any) {
		for _, n := range names {
			out = append(out, map[string]any{"row": n, "name": n})
		}
		return out
	}
	r := map[string]any{"version": "v9.9.9", "release": "v9.9.9", "assembly": mbp, "hao_patcher": "c0ffee",
		"proven_models": []any{"MacBookPro9,2"}, "downloads": row("kdk", "installer", "python_site_idna"), "assets": []any{},
		"made_on_mac": []any{}, "installer": map[string]any{"patch_set": "recovery", "inputs": []any{"python_site_idna"}},
		"profiles": map[string]any{
			"beta-v0.0.1":        map[string]any{"assembly": mbp, "target": "mbp92", "patch_set": "beta-v0.0.1", "rows": []any{"kdk", "installer"}},
			"golden-gate-26B131": map[string]any{"assembly": stock, "target": "mbp92", "patch_set": "golden-gate-26B131", "rows": []any{"kdk"}}}}
	if change != nil {
		change(r)
	}
	data, _ := json.Marshal(r)
	path := filepath.Join(realpath(t.TempDir()), "release.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestChoose(t *testing.T) {
	tree, ctx := realTree(t), context.Background()
	top := realpath(tree.Top)

	got, err := tree.Choose(ctx, engine.System{}, release(t, nil), KindModel, "MacBookPro9,2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Assembly != filepath.Join(top, "profiles/mbp92-26B131-beta-v0.0.1.json") || got.Target != filepath.Join(top, "release/targets/mbp92.json") ||
		!isFile(got.Set) || got.View != "beta-v0.0.1" || len(got.Wrote) != 0 || got.Composed != nil {
		t.Errorf("the proven Mac: %s %s %s %s", got.Assembly, got.Target, got.Set, got.View)
	}
	if r := got.Record; r.Model != "MacBookPro9,2" || r.Target != "mbp92" || r.Assembly != "mbp92-26B131-beta-v0.0.1" || r.GoldenBuild != "26B131" ||
		r.DonorBuild != "25G342" || r.HaoCommit != "c0ffee" || len(r.Unproven) != 0 || r.Profile != "" {
		t.Errorf("its record: %+v", r)
	}

	// the release as this image sees it: its profile's rows and the installer Recovery's
	var view struct {
		Downloads []struct{ Row string }
		Profiles  any
		Profile   string
	}
	if err := json.Unmarshal(got.Release, &view); err != nil || len(view.Downloads) != 3 || view.Profiles != nil || view.Profile != "beta-v0.0.1" {
		t.Errorf("the release's view: %v %+v", err, view)
	}

	// this Mac, read: the same answer
	this, err := tree.Choose(ctx, macBookPro92(), release(t, nil), KindDetect, "")
	if err != nil || this.Assembly != got.Assembly || this.Mac.Firmware != "Apple" || len(this.Mac.GPU) != 1 {
		t.Errorf("this Mac: %v", err)
	}

	// a Mac nobody tried is composed: the other Ivy Bridge Macs share the proven Mac's hardware overlay
	other, err := tree.Choose(ctx, engine.System{}, release(t, nil), KindOther, "MacBookPro10,2")
	if err != nil {
		t.Fatal(err)
	}
	if other.Record.Model != "MacBookPro10,2" || len(other.Record.Unproven) == 0 || len(other.Wrote) != 4 || other.View != "golden-gate-26B131" ||
		other.Composed == nil || other.Composed.Overlay != "mbp92" || !strings.HasPrefix(other.Assembly, tree.Composed) {
		t.Errorf("a composed Mac: %+v, view %s, %d files", other.Record, other.View, len(other.Wrote))
	}
	for _, f := range append(other.Wrote, other.Assembly, other.Target, other.Set) {
		if !isFile(f) {
			t.Errorf("%s was not written", f)
		}
	}

	// composing again writes the same; a file someone changed is replaced, since what is composed now is what counts
	os.WriteFile(other.Target, []byte("{}"), 0o644)
	again, err := tree.Choose(ctx, engine.System{}, release(t, nil), KindOther, "MacBookPro10,2")
	if data, _ := os.ReadFile(other.Target); err != nil || !bytes.Equal(data, again.Composed.TargetBytes) {
		t.Errorf("composing again: %v", err)
	}
}

func TestAComposedTargetThatCannotBeWritten(t *testing.T) {
	tree := realTree(t)
	// a file where the folder of the last of the four files would be
	os.MkdirAll(filepath.Join(tree.Composed, "macbookpro10-2"), 0o755)
	os.WriteFile(filepath.Join(tree.Composed, "macbookpro10-2", "assemblies"), nil, 0o644)
	_, err := tree.Choose(context.Background(), engine.System{}, release(t, nil), KindOther, "MacBookPro10,2")
	if stop := stopOf(t, err); stop.What != "the composed target for MacBookPro10,2 could not be written" {
		t.Errorf("%v", stop)
	}
	left, _ := filepath.Glob(filepath.Join(tree.Composed, "macbookpro10-2", "*"))
	if len(left) != 1 {
		t.Errorf("a target half written was left: %q", left)
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()

	// no-no Hackintosh or VM
	pc := &mac{
		model:    "Surface Book",
		machine:  "x86_64",
		firmware: "Microsoft Corporation",
	}
	vm := &mac{
		model:    "iMac20,1",
		machine:  "x86_64",
		firmware: "EDK II",
	}

	// An Apple silicon host.
	arm := &mac{
		model:    "Mac16,5",
		machine:  "arm64",
		firmware: "Apple",
	}

	// A Mac this release has no image for: it needs the generic image's rows.
	air := &mac{
		model:    "MacBookAir6,2",
		board:    "Mac-7DF21CB3ED6977E5",
		machine:  "x86_64",
		firmware: "Apple",
	}

	old := cpuTooOld()

	// A host that cannot answer even the first hardware query.
	unreadable := &mac{
		fails: []string{"sysctl -n hw.model"},
	}

	const nonAppleWhy = "its startup files and hardware support are not described yet"

	for name, c := range map[string]struct {
		h         engine.Host
		kind, mac string
		change    func(map[string]any)
		what, why string
	}{
		"an old Mac": {
			nil, KindOther, "iMac4,1", nil,
			"iMac4,1 is not supported", "lacks ssse3",
		},
		"a model nobody knows": {
			nil, KindOther, "Foo1,1", nil,
			"hao has no model data for this machine (Foo1,1)", "not in OCLP's model table",
		},
		"a model that is not proven": {
			nil, KindModel, "MacBookPro10,2", nil,
			"MacBookPro10,2 is not a Mac hao has proven", "packs not proven on MacBookPro10,2",
		},
		"no such image": {
			nil, KindGeneric, "nope", nil,
			"no image profile nope", "",
		},
		"an image the release lacks": {
			nil, KindGeneric, "generic", nil,
			"release v9.9.9 has no image profile generic", "",
		},
		"the blank image": {
			nil, KindGeneric, "blank", func(r map[string]any) {
				r["profiles"].(map[string]any)["blank"] = map[string]any{"assembly": "blank-26B131"}
			},
			"the blank image has no platform", "",
		},
		"a release without a Recovery": {
			nil, KindModel, "MacBookPro9,2", func(r map[string]any) {
				r["installer"] = nil
			},
			"this release cannot make a USB installer", "",
		},
		"a release without the model": {
			nil, KindOther, "MacBookAir6,2", nil,
			"this release has no image for MacBookAir6,2", "carries only beta-v0.0.1, golden-gate-26B131",
		},
		"a release with another assembly": {
			nil, KindModel, "MacBookPro9,2", func(r map[string]any) {
				r["assembly"] = "generic-26B131"
				delete(r, "profiles")
			},
			"assembly generic-26B131 builds for target generic, the Mac is mbp92", "",
		},
		"a release whose assembly is gone": {
			nil, KindModel, "MacBookPro9,2", func(r map[string]any) {
				r["assembly"] = "mbp92-99Z999"
			},
			"no assembly mbp92-99Z999", "",
		},
		"this Mac is a PC": {
			pc, KindDetect, "", nil,
			"this Mac (Surface Book) is not one this release can install on", nonAppleWhy,
		},
		"this Mac is a virtual machine": {
			vm, KindDetect, "", nil,
			"hao has no image of its own for iMac20,1",
			"that model identifier is the one the generic image gives a virtual machine or a PC",
		},
		"this Mac has Apple silicon": {
			arm, KindDetect, "", nil,
			"hao cannot make an image for this Mac", "this Mac is arm64, not an Intel Mac",
		},
		"this Mac's processor is too old": {
			old, KindDetect, "", nil,
			"MacBookPro5,3 is not supported", "lacks sse4.2, popcnt",
		},
		"this Mac needs an image the release lacks": {
			air, KindDetect, "", nil,
			"this release has no image for MacBookAir6,2", "",
		},
		"this Mac cannot be read": {
			unreadable, KindDetect, "", nil,
			"this Mac could not be read", "sysctl -n hw.model failed",
		},
	} {
		tree := realTree(t)

		h := c.h
		if h == nil {
			h = engine.System{}
		}

		_, err := tree.Choose(ctx, h, release(t, c.change), c.kind, c.mac)
		if err == nil {
			t.Errorf("%s: not refused", name)
			continue
		}

		if stop := stopOf(t, err); !strings.Contains(stop.What, c.what) || !strings.Contains(stop.Why, c.why) {
			t.Errorf("%s: %q: %q", name, stop.What, stop.Why)
		}

		if _, err := os.Stat(tree.Composed); err == nil {
			t.Errorf("%s: a refusal left files behind", name)
		}
	}
}

// broken is a copy of what this package reads of the tree, with one file changed.
func broken(t *testing.T, file, content string) *Tree {
	t.Helper()
	real, top := realTree(t), realpath(t.TempDir())
	for _, pattern := range []string{"patches/packs/*.json", "release/targets/*.json", "release/profiles/*.json",
		"profiles/*.json", "release/host-tools/oclp-hardware/models.json", "release/host-tools/oclp-hardware/profiles/*.json",
		"release/data/detect-rules.json", "patches/*/*.patch.json"} {
		found, _ := filepath.Glob(filepath.Join(real.Top, pattern))
		for _, f := range found {
			rel, _ := filepath.Rel(real.Top, f)
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			os.MkdirAll(filepath.Dir(filepath.Join(top, rel)), 0o755)
			if err := os.WriteFile(filepath.Join(top, rel), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(top, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := Open(top)
	if err != nil {
		t.Fatal(err)
	}
	tree.Composed = filepath.Join(top, "composed")
	return tree
}

func TestADamagedTable(t *testing.T) {
	const table = "release/host-tools/oclp-hardware/models.json"
	whole, _ := os.ReadFile(filepath.Join(realTree(t).Top, table))
	cut := string(whole[:len(whole)/2])
	lost := strings.Replace(string(whole), `"Modern Audio": {`, `"Modern Audio (lost)": {`, 1)
	if lost == string(whole) {
		t.Fatal("the table has no patch set Modern Audio to lose")
	}

	for name, c := range map[string]struct{ file, content, why string }{
		"cut in half":            {table, cut, table + " cannot be read"},
		"not a table":            {table, `["models"]`, table + " cannot be read"},
		"no models":              {table, `{"patchsets": {}}`, "it has no models"},
		"a patch set is missing": {table, lost, `needs the patch set "Modern Audio", which the table does not describe`},
		"a damaged pack":         {"patches/packs/base.json", "{", "base.json"},
		"damaged rules":          {"release/data/detect-rules.json", "[]", "detect-rules.json"},
	} {
		tree := broken(t, c.file, c.content)

		kind := KindOther
		h := engine.Host(engine.System{})
		model := "MacBookPro10,2"

		if name == "damaged rules" {
			// Only hardware detection reads the detection rules.
			kind = KindDetect
			h = macBookPro92()
			model = ""
		}

		_, err := tree.Choose(context.Background(), h, release(t, nil), kind, model)
		if err == nil {
			t.Errorf("%s: not refused", name)
			continue
		}
		if stop := stopOf(t, err); stop.What != "hao's own files are damaged" || !strings.Contains(stop.Why, c.why) {
			t.Errorf("%s: %q: %q", name, stop.What, stop.Why)
		}
		if _, err := os.Stat(tree.Composed); err == nil {
			t.Errorf("%s: a refusal left files behind", name)
		}
	}

	// the untouched copy answers
	if _, err := broken(t, "extra.txt", "").Choose(
		context.Background(), engine.System{}, release(t, nil), KindOther, "MacBookPro10,2",
	); err != nil {
		t.Errorf("the copy itself: %v", err)
	}
}

func TestOthersCanChange(t *testing.T) {
	ctx, dir := context.Background(), realpath(t.TempDir())
	open, mine := filepath.Join(dir, "open"), filepath.Join(dir, "mine")
	os.Mkdir(open, 0o755)
	os.Chmod(open, 0o777)
	os.Mkdir(mine, 0o755)
	os.Symlink(filepath.Join(open, "later"), filepath.Join(mine, "link"))
	for path, want := range map[string]string{
		mine:                              "",
		filepath.Join(mine, "not", "yet"): "",
		open:                              open + " can be written by others",
		filepath.Join(open, "below"):      open + " can be written by others",
		filepath.Join(mine, "link"):       open + " can be written by others",
		filepath.Join(mine, "link", "x"):  open + " can be written by others",
	} {
		if got, err := OthersCanChange(ctx, engine.System{}, path, os.Geteuid()); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", path, got, err, want)
		}
	}
	// the access list, as macOS's ls prints it
	for out, want := range map[string]bool{
		"drwxr-xr-x  2 me  staff  64 Dec  8 10:00 /x\n":                                                                            false,
		"drwxr-xr-x+ 2 me  staff  64 Dec  8 10:00 /x\n 0: group:everyone deny delete\n":                                            false,
		"drwxr-xr-x+ 2 me  staff  64 Dec  8 10:00 /x\n 0: group:everyone deny delete\n 1: user:guest allow list,add_file,search\n": true,
		"drwxr-xr-x+ 2 me  staff  64 Dec  8 10:00 /x\n 0: user:guest inherited allow list,search,file_inherit\n":                   false,
		"drwxr-xr-x+ 2 me  staff  64 Dec  8 10:00 /x\n 0: user:guest inherited allow list,search,delete_child\n":                   true,
	} {
		h := &engine.Fake{Answer: func([]string) ([]byte, bool) { return []byte(out), true }}
		if got, err := aclAllowsWrite(ctx, h, "/x"); err != nil || got != want {
			t.Errorf("%q: %v %v", out, got, err)
		}
	}
	// a list that cannot be read counts as one that allows
	if got, _ := aclAllowsWrite(ctx, &engine.Fake{}, "/x"); !got {
		t.Error("an unreadable access list was taken as safe")
	}
}

// TestThisMac compares what this package reads from the Mac it runs on with the file `hao detect --out` wrote on it just
// before (HAO_DETECT_THISMAC). Nothing of the Mac is printed but its model.
func TestThisMac(t *testing.T) {
	file := os.Getenv("HAO_DETECT_THISMAC")
	if file == "" {
		t.Skip("HAO_DETECT_THISMAC is not set")
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	tree := realTree(t)
	f, err := Read(context.Background(), engine.System{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := tree.Profile(f)
	if err != nil {
		t.Fatal(err)
	}
	p.Target, _, _ = forModel(tree.targets(), p.Model, nil)
	if !bytes.Equal(p.File(), want) {
		t.Errorf("the profile of this Mac (%s) differs from hao detect's", p.Model)
	}
	t.Logf("%s, %s: %d bytes, the same as hao detect's", p.Model, p.Machine, len(want))
	_, err = tree.Choose(context.Background(), engine.System{}, release(t, nil), KindDetect, "")
	if f.Machine != "x86_64" {
		if stop := stopOf(t, err); stop.What != "hao cannot make an image for this Mac" {
			t.Errorf("a Mac that is not an Intel Mac: %v", stop)
		} else {
			t.Logf("choosing this Mac: %v; %s", stop, stop.Do[0])
		}
	}
}
