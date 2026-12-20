package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Catalog is what an image can contain: every pack, its recipes and what each installs, from the hao tree's
// packs/*.json and patches/*/patch.json when they are there, and always from release.json (which recipes this
// release carries). The composer turns it into a choice of packs; the choice is written as a hao detect profile,
// the file hao create-installer --profile and build-image --profile read.
type Catalog struct {
	Packs    []*PackInfo
	ByID     map[string]*PackInfo
	Checkout bool
}

// PackInfo is one pack.
type PackInfo struct {
	Name, Description string
	Layer, Kind       string   // layer os | platform | dev; kind gpu | wifi | audio | model | recovery for platform packs
	OptIn             bool     // chosen by name only
	AnyIntel          bool     // detected on any Intel Mac
	OCLPPatchsets     []string // detect: a Mac with one of these is detected
	Covers            []string // the OCLP patch sets the pack installs (compose.covered_sets)
	BoardIDs          []string
	ProvenOn          []string
	Phase             string // installer: in the image; recovery packs are the installer's own
	Recipes           []*RecipeInfo
	InRelease         bool // the release lists the pack (a pack may carry no recipes and only cover OCLP patch sets)
}

// RecipeInfo is one recipe in a pack.
type RecipeInfo struct {
	Name, Status, Summary string
	Optional              string // a group of recipes whose inputs most builders do not have (e.g. harvested caches)
	Variant, Replaces     string // a variant replaces another recipe of the same pack
	Files                 int
	Origins               [5]int // files by origin: Apple, Tahoe, OCLP, hao, other
	InRelease             bool   // this release carries it (release.json "recipes")
	Digest                string
}

// Available reports whether the release offers the pack: it carries one of its recipes, or lists the pack and the
// pack covers OCLP patch sets (audio-modern installs OCLP's Modern Audio and has no recipe of its own).
func (p *PackInfo) Available() bool {
	for _, r := range p.Recipes {
		if r.InRelease {
			return true
		}
	}
	return p.InRelease && len(p.Covers) > 0
}

// Origins sums the pack's files by origin, over the recipes this release carries.
func (p *PackInfo) Origins() (o [5]int) {
	for _, r := range p.Recipes {
		if !r.InRelease {
			continue
		}
		for i, n := range r.Origins {
			o[i] += n
		}
	}
	return o
}

// LoadCatalog reads the packs and recipes under TOP and marks what release R carries. Without a hao tree it is the
// release's own pack list.
func LoadCatalog(top string, r *Release) *Catalog {
	c := &Catalog{
		ByID:     map[string]*PackInfo{},
		Checkout: r != nil && r.Channel == "checkout",
	}
	files, _ := filepath.Glob(filepath.Join(top, "patches", "packs", "*.json"))
	if len(files) == 0 {
		files, _ = filepath.Glob(filepath.Join(top, "packs", "*.json"))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var d struct {
			Description string   `json:"description"`
			Layer       string   `json:"layer"`
			Kind        string   `json:"kind"`
			OptIn       bool     `json:"opt_in"`
			Phase       string   `json:"phase"`
			OCLP        []string `json:"oclp_patchsets"`
			ProvenOn    []string `json:"proven_on"`
			Detect      struct {
				AnyIntel bool     `json:"any_intel"`
				OCLP     []string `json:"oclp_patchsets"`
				BoardIDs []string `json:"board_ids"`
				OptIn    bool     `json:"opt_in"`
			} `json:"detect"`
		}
		if json.Unmarshal(b, &d) != nil {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		p := &PackInfo{Name: name, Description: d.Description, Layer: d.Layer, Kind: d.Kind, OptIn: d.OptIn || d.Detect.OptIn,
			AnyIntel: d.Detect.AnyIntel, OCLPPatchsets: d.Detect.OCLP, Covers: d.OCLP, BoardIDs: d.Detect.BoardIDs,
			ProvenOn: d.ProvenOn, Phase: d.Phase}
		c.add(p)
	}
	// The release's packs: those the tree did not describe, and every pack's recipe list as the release has it.
	if r != nil {
		names := make([]string, 0, len(r.Packs))
		for n := range r.Packs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p := c.ByID[n]
			if p == nil {
				p = &PackInfo{Name: n, Phase: r.Packs[n].Phase}
				c.add(p)
			}
			if p.Phase == "" {
				p.Phase = r.Packs[n].Phase
			}
			p.InRelease = true
			for _, rc := range r.Packs[n].Recipes {
				p.recipe(rc)
			}
		}
	}
	// Recipes the tree knows: schema 3 patches/*/*.patch.json first, then legacy patches/*/patch.json.
	v3Recipes, _ := filepath.Glob(filepath.Join(top, "patches", "*", "*.patch.json"))
	seenRecipes := map[string]bool{}
	for _, f := range v3Recipes {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var d struct {
			ID       string `json:"id"`
			Summary  string `json:"summary"`
			Pack     string `json:"pack"`
			Status   string `json:"status"`
			Optional string `json:"optional"`
			Variant  string `json:"variant"`
			Replaces string `json:"replaces"`
			Install  []struct {
				Origin struct {
					Kind string `json:"kind"`
				} `json:"origin"`
			} `json:"install"`
			Edit []struct {
				Origin struct {
					Kind string `json:"kind"`
				} `json:"origin"`
			} `json:"edit"`
		}
		if json.Unmarshal(b, &d) != nil || d.Pack == "" || d.ID == "" {
			continue
		}
		p := c.ByID[d.Pack]
		if p == nil {
			continue
		}
		rc := p.recipe(d.ID)
		seenRecipes[d.ID] = true
		rc.Status, rc.Optional, rc.Variant, rc.Replaces = d.Status, d.Optional, d.Variant, d.Replaces
		rc.Files = len(d.Install) + len(d.Edit)
		rc.Summary = d.Summary
		addOrigin := func(kind string) {
			switch kind {
			case "apple":
				rc.Origins[OriginGoldenGate]++
			case "tahoe":
				rc.Origins[OriginTahoe]++
			case "oclp":
				rc.Origins[OriginOCLP]++
			case "hao":
				rc.Origins[OriginHao]++
			default:
				rc.Origins[OriginTools]++
			}
		}
		for _, fe := range d.Install {
			addOrigin(fe.Origin.Kind)
		}
		for _, fe := range d.Edit {
			addOrigin(fe.Origin.Kind)
		}
	}
	recipes, _ := filepath.Glob(filepath.Join(top, "patches", "*", "patch.json"))
	for _, f := range recipes {
		name := filepath.Base(filepath.Dir(f))
		if seenRecipes[name] {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var d struct {
			Pack     string `json:"pack"`
			Status   string `json:"status"`
			Optional string `json:"optional"`
			Variant  string `json:"variant"`
			Replaces string `json:"replaces"`
			Files    []struct {
				Origin struct {
					Kind string `json:"kind"`
				} `json:"origin"`
			} `json:"files"`
		}
		if json.Unmarshal(b, &d) != nil || d.Pack == "" {
			continue
		}
		p := c.ByID[d.Pack]
		if p == nil {
			continue
		}
		rc := p.recipe(name)
		rc.Status, rc.Optional, rc.Variant, rc.Replaces, rc.Files = d.Status, d.Optional, d.Variant, d.Replaces, len(d.Files)
		for _, fe := range d.Files {
			switch fe.Origin.Kind {
			case "apple":
				rc.Origins[OriginGoldenGate]++
			case "tahoe":
				rc.Origins[OriginTahoe]++
			case "oclp":
				rc.Origins[OriginOCLP]++
			case "hao":
				rc.Origins[OriginHao]++
			default:
				rc.Origins[OriginTools]++
			}
		}
		rc.Summary = readmeSummary(filepath.Join(filepath.Dir(f), "README.md"))
	}
	for _, p := range c.Packs {
		for _, rc := range p.Recipes {
			if r != nil {
				rc.Digest, rc.InRelease = string(r.Recipes[rc.Name]), r.Recipes[rc.Name] != ""
				if !rc.InRelease { // the release may carry a recipe outside the set (a dev or opt-in pack's)
					for _, pk := range r.Packs {
						for _, x := range pk.Recipes {
							if x == rc.Name {
								rc.InRelease = true
							}
						}
					}
				}
			}
		}
		sort.SliceStable(p.Recipes, func(i, j int) bool { return p.Recipes[i].Name < p.Recipes[j].Name })
	}
	sort.SliceStable(c.Packs, func(i, j int) bool { return packOrder(c.Packs[i]) < packOrder(c.Packs[j]) })
	return c
}

func (c *Catalog) add(p *PackInfo) {
	c.ByID[p.Name] = p
	c.Packs = append(c.Packs, p)
}

func (p *PackInfo) recipe(name string) *RecipeInfo {
	for _, r := range p.Recipes {
		if r.Name == name {
			return r
		}
	}
	r := &RecipeInfo{Name: name}
	p.Recipes = append(p.Recipes, r)
	return r
}

// packOrder sorts the system first, then hardware, then the opt-in extras, then the installer's and the bench's.
func packOrder(p *PackInfo) string {
	rank := "5"
	switch {
	case p.Phase == "recovery" || strings.HasPrefix(p.Name, "recovery"):
		rank = "8"
	case p.Layer == "dev":
		rank = "9"
	case p.Layer == "os" && !p.OptIn:
		rank = "0"
	case p.Layer == "platform" && p.Kind == "model":
		rank = "1"
	case p.Layer == "platform" && !p.OptIn:
		rank = "2"
	case p.OptIn:
		rank = "6"
	}
	return rank + p.Name
}

// readmeSummary is the first sentence of a recipe README's first paragraph after its title.
func readmeSummary(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var para []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "#"):
			if len(para) > 0 {
				break
			}
			continue
		case l == "":
			if len(para) > 0 {
				goto done
			}
			continue
		}
		para = append(para, l)
	}
done:
	s := strings.Join(para, " ")
	// links read as their text
	for {
		i := strings.Index(s, "](")
		if i < 0 {
			break
		}
		j := strings.Index(s[i:], ")")
		k := strings.LastIndex(s[:i], "[")
		if j < 0 || k < 0 {
			break
		}
		s = s[:k] + s[k+1:i] + s[i+j+1:]
	}
	s = strings.ReplaceAll(s, "`", "")
	if i := strings.Index(s, ". "); i > 0 {
		s = s[:i+1]
	}
	return s
}

// Mac is what the composer knows about the Mac an image is for.
type Mac struct {
	Model, BoardID string
	Patchsets      []string // OCLP's patch sets for its hardware
	Generic        bool     // not a Mac, or not known: software graphics
	GPUName        string   // its stock GPU, for the profile's gpu_name (OCLP's model table)
}

// Detected reports whether a pack applies to MAC without being chosen by name, as patches.py select_packs does:
// any Intel Mac, one of its OCLP patch sets, or its board id.
func (p *PackInfo) Detected(m Mac) bool {
	if p.OptIn || p.Phase == "recovery" || p.Layer == "dev" {
		return false
	}
	if p.AnyIntel {
		return true
	}
	for _, b := range p.BoardIDs {
		if b == m.BoardID {
			return true
		}
	}
	for _, s := range p.OCLPPatchsets {
		for _, h := range m.Patchsets {
			if s == h {
				return true
			}
		}
	}
	return false
}

// Proven reports whether the pack was proven on MODEL.
func (p *PackInfo) Proven(model string) bool {
	for _, m := range p.ProvenOn {
		if m == model {
			return true
		}
	}
	return false
}

// Model is one Intel Mac in OCLP's model table (release/host-tools/oclp-hardware/models.json).
type Model struct {
	ID, Name, BoardID, CPUGen string
	Patchsets                 []string
	Hardware                  []Hardware
	StockGPUs                 []string
	Wifi                      string
}

// Hardware is one OCLP hardware item and the patch sets it needs.
type Hardware struct {
	Name      string   `json:"name"`
	Patchsets []string `json:"patchsets"`
}

// LoadModels reads OCLP's model table under TOP, sorted by model identifier.
func LoadModels(top string) []Model {
	b, err := os.ReadFile(filepath.Join(top, "release", "host-tools", "oclp-hardware", "models.json"))
	if err != nil {
		return nil
	}
	var d struct {
		Models map[string]struct {
			Name      string     `json:"marketing_name"`
			BoardID   string     `json:"board_id"`
			CPUGen    string     `json:"cpu_generation"`
			Patchsets []string   `json:"patchsets"`
			Hardware  []Hardware `json:"hardware"`
			StockGPUs []string   `json:"stock_gpus"`
			Wifi      string     `json:"wifi"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &d) != nil {
		return nil
	}
	var out []Model
	for id, m := range d.Models {
		out = append(out, Model{ID: id, Name: m.Name, BoardID: m.BoardID, CPUGen: m.CPUGen, Patchsets: m.Patchsets,
			Hardware: m.Hardware, StockGPUs: m.StockGPUs, Wifi: m.Wifi})
	}
	sort.Slice(out, func(i, j int) bool { return modelLess(out[i].ID, out[j].ID) })
	return out
}

// modelLess orders MacBookPro9,2 before MacBookPro10,1: family, then the numbers.
func modelLess(a, b string) bool {
	fa, na := splitModel(a)
	fb, nb := splitModel(b)
	if fa != fb {
		return fa < fb
	}
	for i := 0; i < 2; i++ {
		if na[i] != nb[i] {
			return na[i] < nb[i]
		}
	}
	return a < b
}

func splitModel(s string) (string, [2]int) {
	i := strings.IndexAny(s, "0123456789")
	if i < 0 {
		return s, [2]int{}
	}
	var n [2]int
	part := 0
	for _, r := range s[i:] {
		switch {
		case r >= '0' && r <= '9':
			n[part] = n[part]*10 + int(r-'0')
		case r == ',' && part == 0:
			part = 1
		}
	}
	return s[:i], n
}

// Coverage is compose.split for a choice of packs: the hardware items every patch set of which a chosen pack
// installs (kept), and the rest (deferred: the Mac runs without that support).
func (c *Catalog) Coverage(m Model, chosen []string) (kept, deferred []Hardware) {
	cover := map[string]bool{}
	for _, n := range chosen {
		if p := c.ByID[n]; p != nil {
			for _, s := range p.Covers {
				cover[s] = true
			}
		}
	}
	for _, h := range m.Hardware {
		ok := true
		for _, s := range h.Patchsets {
			ok = ok && cover[s]
		}
		if ok {
			kept = append(kept, h)
		} else {
			deferred = append(deferred, h)
		}
	}
	return kept, deferred
}

// Support is which of a Mac's parts the release has drivers for: what OCLP's table lists for the model, and whether the packs the
// model detects install it.
func (c *Catalog) Support(m Model) []Check {
	mac := Mac{Model: m.ID, BoardID: m.BoardID, Patchsets: m.Patchsets}
	var chosen []string
	for _, p := range c.Packs {
		if p.Detected(mac) && (c.Checkout || p.Available()) {
			chosen = append(chosen, p.Name)
		}
	}
	kept, deferred := c.Coverage(m, chosen)
	var out []Check
	for _, h := range kept {
		name, what := h.words()
		out = append(out, Check{Name: name, State: OK, Detail: what})
	}
	for _, h := range deferred {
		name, what := h.words()
		out = append(out, Check{Name: name, State: Fail, Detail: strings.TrimPrefix(what+", not supported", ", ")})
	}
	return out
}

// words is a hardware item as a person knows it: "Graphics" and "Intel Ivy Bridge", "Wi-Fi", "Audio".
func (h Hardware) words() (name, what string) {
	kind, what, _ := strings.Cut(h.Name, ": ")
	switch {
	case strings.HasSuffix(what, "Wireless"):
		return "Wi-Fi", ""
	case strings.HasSuffix(what, "Audio"):
		return "Audio", ""
	case kind == "Graphics":
		return kind, what
	}
	return strings.TrimSuffix(strings.TrimPrefix(what, "Legacy "), " Control"), ""
}
