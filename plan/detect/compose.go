package detect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/pyjson"
)

// Support is how far hao supports a Mac.
type Support string

const (
	Proven      Support = "proven"      // the reviewed target hao is tested on
	Composed    Support = "composed"    // composed from OCLP's model data, nothing left out
	Partial     Support = "partial"     // composed, with hardware left out
	Generic     Support = "generic"     // not a Mac hao has data for: software graphics
	Unsupported Support = "unsupported" // a processor without what the hao runtime needs
	Own         Support = "own"         // a machine with its own OpenCore; this package does not compose one
)

// LeftOut is an OCLP hardware item a Mac goes without, and why.
type LeftOut struct {
	Item    string   // OCLP's name: "Graphics: Intel Ivy Bridge"
	Missing []string // the patch sets no pack has; empty when the release has no hardware overlay for the Mac's patch sets
}

// Target is a build target for a Mac with its OCLP hardware profile: the reviewed files, or composed ones.
type Target struct {
	Name         string
	Support      Support
	Doc, OCLP    *pyjson.Object // the target and its OCLP profile
	TargetBytes  []byte         // their files
	ProfileBytes []byte
	Packs        []string
	Kept         []string  // OCLP hardware items it keeps
	Deferred     []string  // and those it leaves out, by name
	Left         []LeftOut // the same, with the reason
	Lacking      []string  // instruction sets the hao runtime needs and the processor lacks
	Unproven     []string  // packs with no proof on the model
	Notes        []string

	// After Fit: what this release can build of it.
	Overlay string // the reviewed target whose OCLP hardware overlay it uses, or empty
	Base    string // the reviewed target, or "blank", whose assembly it is derived from; empty: none
	fitted  bool
}

// OCLP's OpenCore build settings for some composed Mac
func efiSettings() *pyjson.Object {
	return obj("sip_status", false, "secure_status", false, "serial_settings", "None", "opencore_debug", false,
		"showpicker", false, "oc_timeout", 5, "disable_mediaanalysisd", true, "boot_efi", false)
}

// OCLP's stock GPU (the table's "VENDOR ARCH") to the family a recipe's "requires" names.
var gpuFamily = map[string]string{"Intel Sandy Bridge": "intel-snb", "Intel Ivy Bridge": "intel-ivb", "Intel Haswell": "intel-hsw",
	"Intel Broadwell": "intel-bdw", "Intel Skylake": "intel-skl", "Intel Kaby Lake": "intel-kbl",
	"NVIDIA Tesla": "nvidia-tesla", "NVIDIA Kepler": "nvidia-kepler", "AMD TeraScale 1": "amd-terascale",
	"AMD TeraScale 2": "amd-terascale", "AMD Legacy GCN v1": "amd-gcn", "AMD Legacy GCN v2": "amd-gcn",
	"AMD Legacy GCN v3": "amd-gcn", "AMD Polaris": "amd-polaris", "AMD Vega": "amd-vega", "AMD Navi": "amd-navi"}

// What a processor generation (OCLP's CPUGen) guarantees, lower case; used when no Mac was read.
var generations = []string{"pentium_4", "yonah", "conroe", "penryn", "nehalem", "sandy_bridge", "ivy_bridge", "haswell", "broadwell",
	"skylake", "kaby_lake", "coffee_lake", "comet_lake", "ice_lake"}
var adds = map[string][]string{"conroe": {"ssse3"}, "penryn": {"sse4.1"}, "nehalem": {"sse4.2", "popcnt"},
	"sandy_bridge": {"avx1.0", "aes", "pclmulqdq", "xsave"}, "ivy_bridge": {"f16c", "rdrand"},
	"haswell": {"avx2", "bmi1", "bmi2", "fma"}, "broadwell": {"adx", "rdseed"}}

// The hao runtime needs these: Nehalem and newer.
var cpuMinimum = []string{"ssse3", "sse4.1", "sse4.2", "popcnt"}

// stockFlags are the features a stock processor of GENERATION has.
func stockFlags(generation string) []string {
	out := []string{}
	i := slices.Index(generations, generation)
	for _, g := range generations[:i+1] {
		out = append(out, adds[g]...)
	}
	return out
}

// lacking is what of the minimum a processor lacks: by the features read from it when there are any (the processor as it is:
// an upgraded Mac Pro, a PC), else by what its generation guarantees, else nothing known.
func lacking(p *Profile, generation string) []string {
	var have []string
	if p != nil && len(p.Features) > 0 {
		for _, f := range p.Features {
			have = append(have, strings.ToLower(f))
		}
	} else if slices.Contains(generations, generation) {
		have = stockFlags(generation)
	} else {
		return nil
	}
	var out []string
	for _, f := range cpuMinimum {
		if !slices.Contains(have, f) {
			out = append(out, f)
		}
	}
	return out
}

var notAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// nameFor is a composed target's name: MacBookPro10,1 is macbookpro10-1.
func nameFor(model string) string {
	return strings.Trim(notAlnum.ReplaceAllString(strings.ToLower(model), "-"), "-")
}
// detectedGraphics reports whether an OCLP graphics item matches a GPU found on the actual Mac.
// The second return value says whether a usable hardware inventory exists.
func detectedGraphics(p *Profile, item string) (bool, bool) {
    // A named model has no actual machine inventory.
    if p == nil || p.From == "model" || len(p.GPU) == 0 {
        return false, false
    }

    name, ok := strings.CutPrefix(item, "Graphics:")
    if !ok {
        return false, false
    }

    name = strings.TrimSpace(name)

    for _, m := range p.Matched {
        if m.Role == "gpu" &&
            strings.HasPrefix(key(m.Family), key(name)) {
            return true, true
        }
    }

    return true, false
}

func key(s string) string { return notAlnum.ReplaceAllString(strings.ToLower(s), "") }

// table is OCLP's model table.
func (t *Tree) table() (*pyjson.Object, error) {
	const file = "release/host-tools/oclp-hardware/models.json"
	m, err := readObject(t.path(filepath.FromSlash(file)))
	if err != nil {
		return nil, damaged(file, err)
	}
	if _, ok := get(m, "models").(*pyjson.Object); !ok {
		return nil, damaged(file, errors.New("it has no models"))
	}
	return m, nil
}

// Models are the models of OCLP's table, in its order.
func (t *Tree) Models() ([]string, error) {
	m, err := t.table()
	if err != nil {
		return nil, err
	}
	return get(m, "models").(*pyjson.Object).Keys(), nil
}

// reviewed is the name of the reviewed, boot-proven target for MODEL, or empty. The generic target is no model's.
func (t *Tree) reviewed(model string) (string, *pyjson.Object, error) {
	return forModel(t.targets(), model, func(d *pyjson.Object) bool {
		return !truthy(get(d, "generic")) && !truthy(get(d, "composed"))
	})
}

// verbatim is a committed target with its OCLP profile, byte for byte, and the packs they detect.
func (t *Tree) verbatim(name string, support Support, notes ...string) (*Target, error) {
	tf, of := filepath.Join(t.targets(), name+".json"), t.recordedFile(name)
	out := &Target{Name: name, Support: support, Notes: notes, Deferred: []string{}}
	var err error
	if out.TargetBytes, err = os.ReadFile(tf); err != nil {
		return nil, damaged("release/targets/"+name+".json", err)
	}
	if out.ProfileBytes, err = os.ReadFile(of); err != nil {
		return nil, damaged("release/host-tools/oclp-hardware/profiles/"+name+".json", err)
	}
	if out.Doc, err = readObject(tf); err != nil {
		return nil, damaged("release/targets/"+name+".json", err)
	}
	if out.OCLP, err = readObject(of); err != nil {
		return nil, damaged("release/host-tools/oclp-hardware/profiles/"+name+".json", err)
	}
	out.Packs, err = t.rec.SelectPacks(strs(get(out.OCLP, "patchset_order")), get(out.Doc, "board_id"))
	return out, err
}

// covered are the patch sets a pack that is detected (not chosen by name) declares.
func (t *Tree) covered() (map[string]bool, error) {
	packs, err := t.rec.Packs()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range packs {
		if p.OptIn() {
			continue
		}
		for _, s := range strs(get(p.Def, "oclp_patchsets")) {
			out[s] = true
		}
	}
	return out, nil
}

// NotIntel is a Mac that is not an Intel Mac: nothing is composed for it.
type NotIntel struct{ Machine string }

func (e *NotIntel) Error() string { return fmt.Sprintf("this Mac is %s, not an Intel Mac", e.Machine) }

// Compose is the target for a Mac: P, a profile read from it, or MODEL alone (P nil). In order:
//
//  1. A model with a reviewed target gets that target and its OCLP profile byte for byte (not when GOLDEN is false: a
//     test compares the composed view of the proven Mac with its reviewed target).
//  2. Not a Mac (a firmware vendor other than Apple: a PC, a virtual machine) or a model OCLP's table does not know: the
//     generic target.
//  3. A Mac in the table: a composed target. An OCLP hardware item is kept only when every patch set it needs belongs to
//     a detected pack; else it is left out whole, so an image never has half of a graphics or Wi-Fi stack.
func (t *Tree) Compose(p *Profile, model string, golden bool) (*Target, error) {
	if p == nil && model == "" {
		return nil, errors.New("compose needs a profile or a model")
	}
	if model == "" {
		model = p.Model
	}
	models, err := t.table()
	if err != nil {
		return nil, err
	}
	vendor, board := "", ""
	if p != nil {
		vendor, board = p.Firmware, p.Board
		if p.Machine != "" && p.Machine != "x86_64" {
			return nil, &NotIntel{p.Machine}
		}
	}
	mac := vendor == "" || vendor == "Apple"
	var notes []string
	name, mine, err := t.reviewed(model)
	if err != nil {
		return nil, err
	}
	if golden && name != "" && mac {
		if b := str(get(mine, "board_id")); board != "" && b != "" && board != b {
			notes = append(notes, noteOtherBoard(board, name, b))
		} else {
			return t.verbatim(name, Proven, noteReviewed(model, name))
		}
	}
	row, known := get(get(models, "models"), model).(*pyjson.Object)
	if !mac || !known {
		r, err := t.verbatim(generic, Generic, noteGeneric(vendor, model))
		if err != nil {
			return nil, err
		}
		if r.Lacking = lacking(p, ""); len(r.Lacking) > 0 {
			r.Support = Unsupported
			r.Notes = append(r.Notes, noteCPULacks(r.Lacking))
		}
		return r, nil
	}
	cover, err := t.covered()
	if err != nil {
		return nil, err
	}
	out := &Target{Name: nameFor(model), Kept: []string{}, Deferred: []string{}, Notes: notes}
	want := map[string]bool{}
	for _, x := range list(get(row, "hardware")) {
    item, sets := str(get(x, "name")), strs(get(x, "patchsets"))

    // Skip graphics that are not present on the detected Mac.
    if known, present := detectedGraphics(p, item); known && !present {
        out.Deferred = append(out.Deferred, item)
        out.Notes = append(out.Notes, item+": not detected on this Mac")
        continue
    }

    var missing []string
		var missing []string
		for _, s := range sets {
			if !cover[s] {
				missing = append(missing, s)
			}
		}
		if len(missing) > 0 {
			l := LeftOut{Item: item, Missing: missing}
			out.Deferred, out.Left = append(out.Deferred, item), append(out.Left, l)
			out.Notes = append(out.Notes, noteNoPack(l))
			continue
		}
		out.Kept = append(out.Kept, item)
		for _, s := range sets {
			want[s] = true
		}
	}
	generation := str(get(row, "cpu_generation"))
	if out.Lacking = lacking(p, generation); len(out.Lacking) > 0 {
		out.Notes = append(out.Notes, noteModelCPULacks(model, pyStr(get(row, "cpu_generation")), out.Lacking))
	}
	patchsets := []string{} // the kept items' patch sets, in OCLP's own order for the model
	for _, s := range strs(get(row, "patchsets")) {
		if want[s] {
			patchsets = append(patchsets, s)
		}
	}
	gpus := strs(get(row, "stock_gpus"))
	var graphics []string
	for _, k := range out.Kept {
		if g, ok := strings.CutPrefix(k, "Graphics:"); ok {
			graphics = append(graphics, key(g))
		}
	}
	families := []string{}
	for _, g := range gpus {
		f, ok := gpuFamily[g]
		if ok && slices.ContainsFunc(graphics, func(k string) bool { return strings.HasPrefix(key(g), k) }) && !slices.Contains(families, f) {
			families = append(families, f)
		}
	}
	sort.Strings(families)
	var flags []string
	why := whyStock(pyStr(get(row, "cpu_generation")))
	if p != nil && len(p.Features) > 0 {
		for _, f := range p.Features {
			if l := strings.ToLower(f); !slices.Contains(flags, l) {
				flags = append(flags, l)
			}
		}
		sort.Strings(flags)
		why = whyProbed()
	} else {
		flags = stockFlags(generation)
	}
	gpu := "none listed"
	if len(gpus) > 0 {
		gpu = strings.Join(gpus, ", ")
	}
	sorted := pyjson.Dumps(models, -1, true)
	commit := str(get(models, "source_commit"))
	facts := obj("gpu", anys(families), "firmware", "none", "cpu", obj("flags", anys(flags), "why", why))
	if p != nil {
		var pci []any
		for _, d := range slices.Concat(p.GPU, p.WiFi, p.Audio) {
			name := d.Name
			if name == "" {
				name = d.Vendor + ":" + d.Device
			}
			pci = append(pci, obj("name", name, "vendor_id", "0x"+d.Vendor, "device_id", "0x"+d.Device, "class_code", "0x"+d.Class+"00"))
		}
		if len(pci) > 0 {
			facts.Set("devices", pci)
		}
	}
	out.Doc = obj("model", model, "board_id", get(row, "board_id"), "gpu", gpu,
		"composed", obj("by", composedBy,
			"from", fmt.Sprintf("release/host-tools/oclp-hardware/models.json (OCLP %s, %s)", pyStr(get(models, "oclp_version")), commit[:min(9, len(commit))]),
			"models_sha256", work.SHA256(sorted), "kept", anys(out.Kept), "deferred", anys(out.Deferred),
			"marketing_name", get(row, "marketing_name")),
		"facts", facts,
		"efi_build", obj("source", efiSource, "settings", efiSettings()),
		"platform_data", pyjson.New())
	darwin := get(models, "darwin")
	patches := pyjson.New()
	for _, s := range patchsets {
		sets := get(models, "patchsets").(*pyjson.Object)
		if !sets.Has(s) {
			return nil, damaged("release/host-tools/oclp-hardware/models.json", fmt.Errorf("%s needs the patch set %q, which the table does not describe", model, s))
		}
		patches.Set(s, sets.Get(s))
	}
	out.OCLP = obj("schema", 1, "name", fmt.Sprintf("%s-composed-darwin%s", out.Name, pyStr(get(darwin, "major"))), "model", model,
		"composed", true, "oclp_version", get(models, "oclp_version"), "source_commit", get(models, "source_commit"),
		"donor_policy", obj("darwin_major", get(darwin, "major"), "darwin_minor", get(darwin, "minor"), "build", get(darwin, "build"), "role", donorRole),
		"patchset_order", anys(patchsets), "patches", patches, "entries", []any{}, "comment", oclpComment)
	if out.Packs, err = t.rec.SelectPacks(patchsets, get(row, "board_id")); err != nil {
		return nil, err
	}
	for _, n := range out.Packs {
		if !t.provenOn(n, model) {
			out.Unproven = append(out.Unproven, n)
		}
	}
	if len(out.Unproven) > 0 {
		out.Notes = append(out.Notes, noteTryIt(model, out.Unproven))
	}
	switch {
	case len(out.Lacking) > 0:
		out.Support = Unsupported
	case len(out.Deferred) > 0:
		out.Support = Partial
	default:
		out.Support = Composed
	}
	return out.rebytes(), nil
}

func (r *Target) rebytes() *Target {
	r.TargetBytes, r.ProfileBytes = append(pyjson.Dumps(r.Doc, 1, false), '\n'), append(pyjson.Dumps(r.OCLP, 1, false), '\n')
	return r
}

// overlays are the reviewed targets whose OCLP profile selects patch sets: the hardware overlays a release has a row for.
func (t *Tree) overlays() ([]string, map[string]*pyjson.Object, error) {
	var names []string
	out := map[string]*pyjson.Object{}
	for _, n := range named(t.targets()) {
		d, err := readObject(filepath.Join(t.targets(), n+".json"))
		if err != nil {
			return nil, nil, err
		}
		if truthy(get(d, "generic")) || truthy(get(d, "composed")) || !isFile(t.recordedFile(n)) {
			continue
		}
		prof, err := readObject(t.recordedFile(n))
		if err != nil {
			return nil, nil, err
		}
		if truthy(get(prof, "patchset_order")) {
			names, out[n] = append(names, n), prof
		}
	}
	return names, out, nil
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// Fit is R cut to what this release can build. A composed target's OCLP patch sets need OCLP's hardware overlay, a row made
// for one list of patch sets; a release has the rows its reviewed targets use. So a composed target keeps its patch sets
// only when a reviewed target's OCLP profile has exactly the same ones with the same file operations (the other Ivy Bridge
// Macs share the MacBookPro9,2's); else every OCLP item is left out and the Mac gets the blank image with OCLP's OpenCore
// for its model: software graphics, Ethernet, no patched sound. Nothing is ever half installed.
func (t *Tree) Fit(r *Target) (*Target, error) {
	out := *r
	out.fitted = true
	switch r.Support {
	case Proven, Generic, Unsupported:
		if r.Support == Proven && truthy(get(r.OCLP, "patchset_order")) {
			out.Overlay = r.Name
		}
		if r.Support != Unsupported {
			out.Base = r.Name
		}
		return &out, nil
	}
	order := strs(get(r.OCLP, "patchset_order"))
	if len(order) == 0 {
		out.Base = blank
		return &out, nil
	}
	names, overlays, err := t.overlays()
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		prof := overlays[name]
		if !slices.Equal(strs(get(prof, "patchset_order")), order) || !pyjson.Equal(get(prof, "patches"), get(r.OCLP, "patches")) {
			continue
		}
		o := pyjson.Clone(r.OCLP).(*pyjson.Object)
		entries := get(prof, "entries")
		if entries == nil {
			entries = []any{}
		}
		o.Set("entries", entries)
		o.Set("comment", overlayComment(name))
		out.OCLP, out.Overlay, out.Base = o, name, name
		return out.rebytes(), nil
	}
	out.Notes = slices.Clone(r.Notes)
	out.Left = slices.Clone(r.Left)
	for _, item := range r.Kept {
		out.Notes = append(out.Notes, noteNoOverlay(item, order))
		out.Left = append(out.Left, LeftOut{Item: item})
	}
	out.Deferred = slices.Concat(r.Deferred, r.Kept)
	out.Kept = []string{}
	doc := pyjson.Clone(r.Doc).(*pyjson.Object)
	composed := get(doc, "composed").(*pyjson.Object)
	composed.Set("kept", []any{})
	composed.Set("deferred", anys(out.Deferred))
	doc.Set("composed", composed)
	facts := get(doc, "facts").(*pyjson.Object)
	facts.Set("gpu", []any{})
	doc.Set("facts", facts)
	o := pyjson.Clone(r.OCLP).(*pyjson.Object)
	o.Set("patchset_order", []any{})
	o.Set("patches", pyjson.New())
	out.Doc, out.OCLP, out.Support, out.Base = doc, o, Partial, blank
	if out.Packs, err = t.rec.SelectPacks(nil, get(doc, "board_id")); err != nil {
		return nil, err
	}
	return out.rebytes(), nil
}
