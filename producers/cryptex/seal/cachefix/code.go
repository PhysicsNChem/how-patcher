package cachefix

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Install paths of the images the code repairs change.
const (
	multitouch       = "/System/Library/PrivateFrameworks/MultitouchSupport.framework/Versions/A/MultitouchSupport"
	endpointSecurity = "/usr/lib/libEndpointSecurity.dylib"
	coreRoutine      = "/System/Library/PrivateFrameworks/CoreRoutine.framework/Versions/A/CoreRoutine"
)

// Locators is compat-locators.json: for each image the instruction shapes to find, each exactly once.
type Locators map[string][]struct {
	Pattern string `json:"pattern"`
	Offset  uint64 `json:"offset"`
	Length  uint64 `json:"length"`
	Reason  string `json:"reason"`
}

type found struct {
	address uint64
	bytes   []byte
	reason  string
}

// shape is a pattern of bytes; nil stands for any byte ("??").
type shape []*byte

func parseShape(text string) (shape, error) {
	var s shape
	for _, token := range strings.Fields(text) {
		if token == "??" {
			s = append(s, nil)
			continue
		}
		b, err := hex.DecodeString(token)
		if err != nil {
			return nil, fmt.Errorf("code shape %q: %w", token, err)
		}
		for i := range b {
			s = append(s, &b[i])
		}
	}
	if len(s) == 0 {
		return nil, errors.New("empty code shape")
	}
	return s, nil
}

// each yields every place in CODE where the shape matches, left to right, overlapping ones too.
func (s shape) each(code []byte) iter.Seq[int] {
	return func(yield func(int) bool) {
		// the longest run of fixed bytes finds the candidates
		best, bestAt, run := 0, 0, 0
		for i := 0; i <= len(s); i++ {
			if i < len(s) && s[i] != nil {
				run++
				continue
			}
			if run > best {
				best, bestAt = run, i-run
			}
			run = 0
		}
		anchor := make([]byte, best)
		for i := range anchor {
			anchor[i] = *s[bestAt+i]
		}
		for at := 0; at+len(s) <= len(code); at++ {
			if best > 0 {
				k := bytes.Index(code[at+bestAt:], anchor)
				if k < 0 {
					return
				}
				if at += k; at+len(s) > len(code) {
					return
				}
			}
			ok := true
			for i, b := range s {
				if b != nil && code[at+i] != *b {
					ok = false
					break
				}
			}
			if ok && !yield(at) {
				return
			}
		}
	}
}

// count gives the number of places in CODE where the shape matches, overlapping ones too, and the first.
func (s shape) count(code []byte) (n, first int) {
	for at := range s.each(code) {
		if n == 0 {
			first = at
		}
		n++
	}
	return n, first
}

// matches are the places where the shape matches CODE and OK (nil: any) accepts the bytes there, left to right and
// none inside the one before: what re.finditer finds for a pattern of the same bytes.
func (s shape) matches(code []byte, ok func(at []byte) bool) []int {
	var out []int
	next := 0
	for at := range s.each(code) {
		if at >= next && (ok == nil || ok(code[at:at+len(s)])) {
			out, next = append(out, at), at+len(s)
		}
	}
	return out
}

func mustShape(text string) shape {
	s, err := parseShape(text)
	if err != nil {
		panic(err)
	}
	return s
}

// ripTarget is the address the 32-bit RIP-relative field at FIELD of the instruction bytes CODE, found at ADDRESS,
// reaches: the field is the instruction's last 4 bytes.
func ripTarget(code []byte, address uint64, field int) uint64 {
	return uint64(int64(address) + int64(field) + 4 + i32(code[field:]))
}

// sites is code_sites: one match of every shape of IMAGE in the __text of the image at BASE, or a refusal.
func (x *X86) sites(base uint64, image string, locators Locators) ([]found, error) {
	_, sections, _, err := x.layout(base)
	if err != nil {
		return nil, err
	}
	text := sections["__text"]
	code, err := x.read(text[0], text[1])
	if err != nil {
		return nil, err
	}
	recipes, ok := locators[image]
	if !ok {
		return nil, fmt.Errorf("no code shapes for %s", image)
	}
	var out []found
	for _, r := range recipes {
		s, err := parseShape(r.Pattern)
		if err != nil {
			return nil, err
		}
		n, first := s.count(code)
		if n != 1 {
			return nil, fmt.Errorf("MISSING/unsupported: %s %s: expected one code shape, found %d", image, r.Reason, n)
		}
		address := text[0] + uint64(first) + r.Offset
		b, err := x.read(address, r.Length)
		if err != nil {
			return nil, err
		}
		out = append(out, found{address, b, r.Reason})
	}
	return out, nil
}

func i32(b []byte) int64 { return int64(int32(le.Uint32(b))) }

func packI32(v int64) ([]byte, error) {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return nil, errors.New("MISSING/unsupported: a branch does not reach its target")
	}
	return le.AppendUint32(nil, uint32(int32(v))), nil
}

func branch(opcode byte, source, target uint64) ([]byte, error) {
	d, err := packI32(int64(target) - int64(source) - 5)
	return append([]byte{opcode}, d...), err
}

func nops(n int) []byte { return bytes.Repeat([]byte{0x90}, n) }

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// Trackpad restores the V3 touch decoder in MultitouchSupport (legacy_trackpad.py).
func (x *X86) Trackpad(locators Locators) (*Plan, error) {
	return x.plan(multitouch, func(base uint64) ([]site, error) {
		sites, err := x.sites(base, "MultitouchSupport", locators)
		if err != nil {
			return nil, err
		}
		var out []site
		for i, s := range sites {
			var after []byte
			switch i {
			case 0:
				// the other packets keep their destination when report 0x74 is added
				if len(s.bytes) < 5 {
					return nil, errors.New("MISSING/unsupported: trackpad dispatch shape")
				}
				target := int64(s.address) + 5 + int64(int8(s.bytes[4]))
				d := target - int64(s.address+8)
				if d < math.MinInt8 || d > math.MaxInt8 {
					return nil, errors.New("MISSING/unsupported: trackpad dispatch target out of reach")
				}
				after = append(append(unhex("8d518d83fa0177"), byte(int8(d))), nops(13)...)
			case 3:
				// both failures of the original range and bit test reach the same fallback
				if len(s.bytes) < 31 {
					return nil, errors.New("MISSING/unsupported: trackpad contact shape")
				}
				fallback := int64(s.address) + 17 + i32(s.bytes[13:17])
				if fallback != int64(s.address)+31+i32(s.bytes[27:31]) {
					return nil, errors.New("MISSING/unsupported: trackpad contact fallback paths differ")
				}
				d, err := packI32(fallback - int64(s.address+30))
				if err != nil {
					return nil, err
				}
				after = append(append(unhex("410fb647083c7474162c283c1c770ab9030600100fa3c17206e9"), d...), 0x90)
			default:
				after = nops(len(s.bytes))
			}
			out = append(out, site{s.address, s.bytes, after, s.reason})
		}
		return out, nil
	})
}

// EndpointSecurity renumbers libEndpointSecurity's selectors for the retained provider (endpoint_security.py).
func (x *X86) EndpointSecurity(locators Locators) (*Plan, error) {
	return x.plan(endpointSecurity, func(base uint64) ([]site, error) {
		sites, err := x.sites(base, "libEndpointSecurity.dylib", locators)
		if err != nil {
			return nil, err
		}
		var out []site
		for _, s := range sites {
			old, err := strconv.ParseUint(strings.TrimSpace(s.reason), 10, 32)
			if err != nil {
				return nil, fmt.Errorf("EndpointSecurity selector %q: %w", s.reason, err)
			}
			if !bytes.Equal(s.bytes, le.AppendUint32([]byte{0xbe}, uint32(old))) {
				return nil, errors.New("MISSING/unsupported: EndpointSecurity selector operand")
			}
			now := old + 3
			if old == 5 {
				now = 7
			}
			out = append(out, site{s.address, s.bytes, le.AppendUint32([]byte{0xbe}, uint32(now)),
				fmt.Sprintf("EndpointSecurity selector %d -> %d", old, now)})
		}
		return out, nil
	})
}

// CoreRoutine sets CoreRoutine's console UID to zero before its lookup, which may fail (core_routine.py).
func (x *X86) CoreRoutine(locators Locators) (*Plan, error) {
	return x.plan(coreRoutine, func(base uint64) ([]site, error) {
		headerEnd, sections, _, err := x.layout(base)
		if err != nil {
			return nil, err
		}
		sites, err := x.sites(base, "CoreRoutine", locators)
		if err != nil {
			return nil, err
		}
		if len(sites) != 2 || len(sites[0].bytes) < 13 {
			return nil, errors.New("MISSING/unsupported: CoreRoutine needs its lookup and its UID check")
		}
		lookup, guard := sites[0], sites[1]
		if d := int64(guard.address) - int64(lookup.address); d <= 0 || d >= 512 {
			return nil, errors.New("MISSING/unsupported: CoreRoutine console UID branch is not near its lookup")
		}
		call := lookup.address + 8
		stub := uint64(int64(call) + 5 + i32(lookup.bytes[9:13]))
		if s, ok := sections["__stubs"]; !ok || stub < s[0] || stub >= s[0]+s[1] {
			return nil, errors.New("MISSING/unsupported: CoreRoutine lookup does not call a local stub")
		}
		code := sections["__text"][0]
		cave := code - 16
		jump, err := branch(0xe9, cave+6, stub)
		if err != nil {
			return nil, err
		}
		thunk := append(unhex("c70600000000"), jump...)
		size := uint64(len(thunk))
		free := cave >= base+headerEnd && cave/4096 == code/4096
		for _, s := range sections {
			if s[1] != 0 && s[0] < cave+size && cave < s[0]+s[1] {
				free = false
			}
		}
		if free {
			b, err := x.read(cave, size)
			free = err == nil && bytes.Equal(b, make([]byte, size))
		}
		if !free {
			return nil, errors.New("MISSING/unsupported: CoreRoutine unused executable header padding")
		}
		route, err := branch(0xe8, call, cave)
		if err != nil {
			return nil, err
		}
		return []site{{cave, make([]byte, size), thunk, "initialize local console UID before lookup"},
			{call, lookup.bytes[8:13], route, "route console lookup through local-output initializer"}}, nil
	})
}

// Gates is model-gates.json: the images that keep a list of unsupported Mac models.
type Gates struct {
	Images []struct {
		Path    string `json:"path"`
		Feature string `json:"feature"`
	} `json:"images"`
}

var macModel = regexp.MustCompile(`^(?:MacBook(?:Air|Pro)?|iMac(?:Pro)?|Macmini|MacPro)\d+,\d+$`)

// Target is the Mac an image is made for: its model, and its platform data (the file HAO_TARGET_DATA names; nil is none).
type Target struct {
	Model string
	Data  []byte
}

// gates is target_gates: the model and its new name, or ok false for a target without "model_gates".
func (t Target) gates() (model, renamed string, ok bool, err error) {
	var data struct {
		Gates *struct {
			Renamed string `json:"renamed"`
		} `json:"model_gates"`
	}
	if t.Data != nil {
		if err := json.Unmarshal(t.Data, &data); err != nil {
			return "", "", false, fmt.Errorf("the target's platform data: %w", err)
		}
	}
	if data.Gates == nil {
		return "", "", false, nil
	}
	if t.Model == "" {
		return "", "", false, errors.New("model gates: the target data has model_gates but no target model (HAO_TARGET_MODEL)")
	}
	return t.Model, data.Gates.Renamed, true, nil
}

// NormalizedModelGate returns the active model-gate substitution (model -> renamed)
// if target enables model_gates, ignoring unrelated platform metadata.
func (t Target) NormalizedModelGate() (model, renamed string, ok bool, err error) {
	return t.gates()
}

// ModelGates renames the target's entry in the unsupported-model lists of Sidecar, AirPlay to Mac and Continuity
// Camera (model_gates.py); an empty plan for a target without model gates.
func (x *X86) ModelGates(gates Gates, target Target) (*Plan, error) {
	plan := &Plan{}
	m, r, ok, err := target.gates()
	if err != nil || !ok {
		return plan, err
	}
	model, renamed := []byte(m), []byte(r)
	if len(model) != len(renamed) || !macModel.Match(model) {
		return nil, errors.New("model gates: the renamed model must be a Mac model name of the same length")
	}
	needle := append(append([]byte{0}, model...), 0)
	for _, image := range gates.Images {
		p, err := x.plan(image.Path, func(base uint64) ([]site, error) {
			_, sections, _, err := x.layout(base)
			if err != nil {
				return nil, err
			}
			type hit struct {
				start   uint64
				strings []byte
				at      int
			}
			var hits []hit
			for _, name := range []string{"__cstring", "__const"} {
				s, ok := sections[name]
				if !ok {
					continue
				}
				text, err := x.read(s[0], s[1])
				if err != nil {
					return nil, err
				}
				for from := 0; ; {
					k := bytes.Index(text[from:], needle)
					if k < 0 {
						break
					}
					hits = append(hits, hit{s[0], text, from + k + 1})
					from += k + 1
				}
			}
			if len(hits) != 1 {
				return nil, fmt.Errorf("MISSING/unsupported: model gate: expected %s once in __TEXT __cstring/__const, found %d", m, len(hits))
			}
			h := hits[0]
			// Inside a model list: flanked by model names on both sides, or at the end of a run of
			// at least three consecutive model names (iMac13,2 ends its list in the 26C91 cache).
			before := h.strings[:h.at-1]
			before = before[bytes.LastIndexByte(before, 0)+1:]
			after := h.strings[h.at+len(model)+1:]
			if k := bytes.IndexByte(after, 0); k >= 0 {
				after = after[:k]
			}
			backRun := 1
			for i := bytes.LastIndexByte(h.strings[:h.at-1], 0) + 1; i >= 0; {
				j := bytes.LastIndexByte(h.strings[:i], 0) + 1
				if !macModel.Match(h.strings[j:i]) {
					break
				}
				backRun++
				i = j - 1
			}
			if !(macModel.Match(before) && macModel.Match(after)) && backRun < 3 {
				return nil, fmt.Errorf("MISSING/unsupported: model gate: %s is not inside a model list", m)
			}
			return []site{{h.start + uint64(h.at), model, renamed, fmt.Sprintf("take %s off the unsupported-model list", m)}}, nil
		})
		if err != nil {
			return nil, err
		}
		for _, n := range p.Names() {
			for _, e := range p.Edits(n) {
				e.Reason = image.Feature + ": " + e.Reason
				plan.Add(n, e)
			}
		}
	}
	return plan, nil
}

type prespecEdit struct {
	At     int64
	Before string
	After  string
	Reason string
}

type prespecFile struct {
	Edits []prespecEdit `json:"edits"`
}

type prespecFiles map[string]prespecFile

// UnmarshalJSON accepts both the map format {"<filename>": {"edits": [...]}} (committed
// prespecialization.json) and the array format [{"file": "main"|".NN", "path": "...", "edits": [...]}]
// emitted directly by `make prespecialization-overrides`.
func (f *prespecFiles) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var list []struct {
			File  string        `json:"file"`
			Path  string        `json:"path"`
			Edits []prespecEdit `json:"edits"`
		}
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return err
		}
		out := make(prespecFiles, len(list))
		for _, item := range list {
			name := ""
			if item.Path != "" {
				name = filepath.Base(item.Path)
			} else if item.File == "main" {
				name = Stem
			} else if item.File != "" {
				if strings.HasPrefix(item.File, ".") {
					name = Stem + item.File
				} else {
					name = item.File
				}
			}
			if name == "" {
				return errors.New("prespecialization: file entry missing file/path name")
			}
			out[name] = prespecFile{Edits: item.Edits}
		}
		*f = out
		return nil
	}
	var m map[string]prespecFile
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	*f = m
	return nil
}

// Prespecialization is prespecialization-BUILD.json: the edits that keep Swift prespecialized metadata on, and the set
// of overridden images they were made for.
type Prespecialization struct {
	UUID       string `json:"cache_uuid"`
	Overridden []string
	Dropped    map[string]int64 `json:"descriptor_slots_dropped"`
	Blocked    json.RawMessage
	Files      prespecFiles
}

// Regenerate says how the prespecialization edits are made again.
const Regenerate = "the shared-cache generator: make prespecialization-overrides CACHE_MAIN --overridden LIST " +
	"--output RECIPE.json, then prespecialization.json"

// PlanPrespecialization is the data's edits for the cache family in DIR after its UUID and the bytes at every site
// were checked. Every file of the data is in the plan.
func PlanPrespecialization(dir string, data *Prespecialization) (*Plan, error) {
	main, err := os.Open(filepath.Join(dir, Stem))
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	_, err = main.ReadAt(id, 0x58)
	main.Close()
	if err != nil {
		return nil, err
	}
	if got := strings.ToUpper(hex.EncodeToString(id)); got != data.UUID {
		return nil, fmt.Errorf("prespecialization: cache UUID %s, the edits are for %s", got, data.UUID)
	}
	plan := &Plan{}
	for _, name := range slices.Sorted(mapKeys(data.Files)) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		edits, err := data.fileEdits(name)
		for i := 0; err == nil && i < len(edits); i++ {
			got := make([]byte, len(edits[i].Before))
			if _, e := f.ReadAt(got, edits[i].Offset); e != nil || !bytes.Equal(got, edits[i].Before) {
				err = fmt.Errorf("prespecialization: %s %#x: bytes differ from the recipe", name, edits[i].Offset)
			}
		}
		f.Close()
		if err != nil {
			return nil, err
		}
		plan.Add(name, edits...)
	}
	return plan, nil
}

// fileEdits are the data's edits of file NAME, each well formed.
func (d *Prespecialization) fileEdits(name string) ([]Edit, error) {
	var out []Edit
	for _, e := range d.Files[name].Edits {
		before, err1 := hex.DecodeString(e.Before)
		after, err2 := hex.DecodeString(e.After)
		if err1 != nil || err2 != nil || len(before) != len(after) || bytes.Equal(before, after) {
			return nil, fmt.Errorf("prespecialization: %s %#x: malformed edit", name, e.At)
		}
		out = append(out, Edit{e.At, before, after, e.Reason})
	}
	return out, nil
}

// Edits are the data's edits of every file, unchecked against a cache.
func (d *Prespecialization) Edits() (map[string][]Edit, error) {
	out := map[string][]Edit{}
	for name := range d.Files {
		e, err := d.fileEdits(name)
		if err != nil {
			return nil, err
		}
		out[name] = e
	}
	return out, nil
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// Overridden are the PATHS that are files of the System at SYSTEM: what dyld loads from the disk and not from the
// cache. dyld itself is in the list of images but is never loaded from the cache.
func Overridden(system string, paths []string) []string {
	var out []string
	for _, p := range paths {
		if p == "/usr/lib/dyld" {
			continue
		}
		if st, err := os.Stat(filepath.Join(system, strings.TrimLeft(p, "/"))); err == nil && st.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Gate is the record of the prespecialization gate.
type Gate struct {
	Overridden int
	Dropped    int64
	Blocked    json.RawMessage
	Without    []string // overridden images that differ from the edits' set but carry no Swift metadata
	Gone       []string // images of the edits' set the System does not override
}

// Refused is a refusal a recipe makes on purpose, in its own words.
type Refused struct{ Text string }

func (r *Refused) Error() string { return r.Text }

// pyList writes a list of strings as Python prints one.
func pyList(v []string) string {
	q := make([]string, len(v))
	for i, s := range v {
		q[i] = "'" + s + "'"
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// GatePrespecialization refuses a System that overrides a cache image with Swift metadata the edits were not made
// for; an image of the edits' set that the System does not override is recorded (prespecialization.py gate).
func GatePrespecialization(system, dir string, data *Prespecialization) (*Gate, error) {
	paths, err := ImagePaths(dir)
	if err != nil {
		return nil, err
	}
	have := Overridden(system, paths)
	want := slices.Sorted(slices.Values(data.Overridden))
	added, gone := difference(have, want), difference(want, have)
	without := []string{}
	if len(added)+len(gone) > 0 {
		x, err := OpenX86(dir)
		if err != nil {
			return nil, err
		}
		defer x.Close()
		for _, p := range append(slices.Clone(added), gone...) {
			swift := false
			if _, err := x.plan(p, func(base uint64) ([]site, error) {
				_, sections, _, err := x.layout(base)
				for name := range sections {
					swift = swift || strings.HasPrefix(name, "__swift5")
				}
				return nil, err
			}); err != nil {
				return nil, err
			}
			if !swift {
				without = append(without, p)
			}
		}
		sort.Strings(without)
		keep := func(p string) bool { return slices.Contains(without, p) }
		added, gone = slices.DeleteFunc(added, keep), slices.DeleteFunc(gone, keep)
	}
	if len(added) > 0 {
		return nil, &Refused{"prespecialization: the image overrides cache images the edits were not made for " +
			"(new: " + pyList(added) + "; each carries Swift metadata). Regenerate: " + Regenerate}
	}
	g := &Gate{Overridden: len(have), Blocked: data.Blocked, Without: without, Gone: append([]string{}, gone...)}
	for _, n := range data.Dropped {
		g.Dropped += n
	}
	return g, nil
}

// difference is the sorted set of A's members that are not in B.
func difference(a, b []string) []string {
	var out []string
	for _, s := range a {
		if !slices.Contains(b, s) && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
