// Package schema3 implements Hao's unified single-file patch format (*.patch.json, schema: 3).
//
// A schema: 3 patch consolidates recipe metadata, hardware/build requirements, whole-file
// installs, declarative Group 1 edits (macho.*, plist.*, dsc.replace, bytes.replace, mkdir,
// install, sign), Group 2 typed late ops (kc.link, hao.embed-stubs, hao.record-identities,
// oc.bind-kernel-repairs, cryptex.rebuild, aot.build), and hardware validation records
// (proven_on) into one self-contained JSON document.
//
// Content digests intentionally exclude proven_on so recording new hardware validations
// never invalidates a patch's content hash.
package schema3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	mk "github.com/lythka/hao/plan/make"
	"github.com/lythka/hao/plan/patch"
)

// SchemaVersion is the schema integer for unified single-file patches.
const SchemaVersion = 3

// Stage names define the high-level phase in which a patch executes.
const (
	StageOCLPHook = "oclp-hook"
	StagePost     = "post"
	StageRecovery = "recovery"
	StageEFI      = "efi"
)

// StageOrder lists valid stages in canonical execution order.
var StageOrder = []string{StageOCLPHook, StagePost, StageRecovery, StageEFI}

// ValidInstallFlags lists allowed macOS BSD chflags values.
var ValidInstallFlags = []string{"restricted", "schg", "uchg", "sunlnk", "hidden", "nodump"}

// ValidOriginKinds lists allowed provenance origin kinds.
var ValidOriginKinds = []string{"apple", "tahoe", "oclp", "hao", "ventura", "opencore"}

var (
	rePatchID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	reMode    = regexp.MustCompile(`^0?[0-7]{3,4}$`)
	reOwner   = regexp.MustCompile(`^[a-zA-Z0-9_-]+:[a-zA-Z0-9_-]+$`)
	reSHA256  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reFrom    = regexp.MustCompile(`^(artifact|donor|oclp|file|opencore|apple|tahoe|generated):.+`)
)

// Patch is one unified *.patch.json (schema: 3) document.
type Patch struct {
	Schema   int           `json:"schema"`
	ID       string        `json:"id"`
	Version  int           `json:"version"`
	Summary  string        `json:"summary"`
	Status   delta.Status  `json:"status"`
	Pack     string        `json:"pack"`
	Stage    string        `json:"stage"`
	Part     delta.Part    `json:"part,omitempty"`
	Variant  string        `json:"variant,omitempty"`
	Replaces string        `json:"replaces,omitempty"`
	Optional   string        `json:"optional,omitempty"`
	NeedsAny   string        `json:"needs_any,omitempty"`
	After      []AfterDep    `json:"after,omitempty"`
	OrderGroup string        `json:"order_group,omitempty"`
	OrderRank  int           `json:"order_rank,omitempty"`
	Tests      []PatchTest   `json:"tests,omitempty"`
	Effects    []string      `json:"effects,omitempty"`
	States     []string      `json:"states,omitempty"`
	Provides   []string      `json:"provides,omitempty"`
	Requires   Requires      `json:"requires"`
	Inputs     []string      `json:"inputs,omitempty"`
	Mkdir      []MkdirItem   `json:"mkdir,omitempty"`
	Install    []InstallItem `json:"install,omitempty"`
	Edit       []EditTarget  `json:"edit,omitempty"`
	Remove     []RemoveItem  `json:"remove,omitempty"`
	Late       []LateOp      `json:"late,omitempty"`
	ProvenOn   []ProofRecord `json:"proven_on,omitempty"`
}

// PatchTest declares an applicability or invariant check (Standard B3) decided
// by input inventory, target bytes, or producer inspection — never build/model lists.
type PatchTest struct {
	Kind   string `json:"kind"` // "inventory" | "bytes" | "producer"
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail"`
}

// AfterDep declares an ordering dependency on another patch with a reason.
type AfterDep struct {
	Patch  string `json:"patch"`
	Reason string `json:"reason"`
}

// Constraint matches either "any" or a non-empty list of allowed string values.
type Constraint struct {
	Any    bool
	Values []string
}

// UnmarshalJSON parses either the string "any" or a JSON array of strings.
func (c *Constraint) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New(`constraint must be "any" or a non-empty list of strings`)
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		if s != "any" {
			return fmt.Errorf(`string constraint must be "any", got %q`, s)
		}
		c.Any = true
		c.Values = nil
		return nil
	}
	var list []string
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return fmt.Errorf(`constraint must be "any" or a list of strings: %w`, err)
	}
	if len(list) == 0 {
		return errors.New(`constraint list must be non-empty (or use "any")`)
	}
	for _, v := range list {
		if strings.TrimSpace(v) == "" {
			return errors.New("constraint list contains empty value")
		}
	}
	c.Any = false
	c.Values = list
	return nil
}

// MarshalJSON writes either "any" or the sorted list of allowed values.
func (c Constraint) MarshalJSON() ([]byte, error) {
	if c.Any {
		return json.Marshal("any")
	}
	if len(c.Values) == 0 {
		return json.Marshal("any")
	}
	return json.Marshal(c.Values)
}

// Matches reports whether candidate satisfies this constraint.
func (c Constraint) Matches(candidate string) bool {
	if c.Any {
		return true
	}
	if candidate == "" {
		return false
	}
	return slices.Contains(c.Values, candidate)
}

// IsSet reports whether the constraint was explicitly populated.
func (c Constraint) IsSet() bool {
	return c.Any || len(c.Values) > 0
}

// Requires gates a patch on target OS, donor build, CPU, GPU, and firmware.
type Requires struct {
	OS       Constraint `json:"os"`
	Donor    Constraint `json:"donor"`
	CPU      Constraint `json:"cpu"`
	GPU      Constraint `json:"gpu"`
	Firmware Constraint `json:"firmware"`
}

// TargetEnv describes the build/hardware environment evaluated against Requires.
type TargetEnv struct {
	OS       string   `json:"os"`
	Donor    string   `json:"donor"`
	CPU      string   `json:"cpu"`
	CPUFlags []string `json:"cpu_flags,omitempty"`
	GPU      string   `json:"gpu"`
	Firmware string   `json:"firmware"`
}

// Matches reports whether env satisfies every requirement in r, and returns the first failing axis if not.
func (r Requires) Matches(env TargetEnv) (bool, string) {
	if !r.OS.Matches(env.OS) {
		return false, fmt.Sprintf("os %q not in %v", env.OS, r.OS.Values)
	}
	if !r.Donor.Matches(env.Donor) {
		return false, fmt.Sprintf("donor %q not in %v", env.Donor, r.Donor.Values)
	}
	if !r.CPU.Any {
		if len(env.CPUFlags) > 0 {
			if ok, why := matchesCPUFlags(r.CPU.Values, env.CPUFlags); !ok {
				return false, why
			}
		} else if !r.CPU.Matches(env.CPU) {
			return false, fmt.Sprintf("cpu %q not in %v", env.CPU, r.CPU.Values)
		}
	}
	if !r.GPU.Matches(env.GPU) {
		return false, fmt.Sprintf("gpu %q not in %v", env.GPU, r.GPU.Values)
	}
	if !r.Firmware.Matches(env.Firmware) {
		return false, fmt.Sprintf("firmware %q not in %v", env.Firmware, r.Firmware.Values)
	}
	return true, ""
}

func matchesCPUFlags(reqs, have []string) (bool, string) {
	set := make(map[string]bool, len(have))
	for _, f := range have {
		set[strings.ToLower(strings.TrimSpace(f))] = true
	}
	for _, req := range reqs {
		low := strings.ToLower(strings.TrimSpace(req))
		if neg, isNeg := strings.CutPrefix(low, "!"); isNeg {
			if set[neg] {
				return false, fmt.Sprintf("cpu has forbidden flag %q", neg)
			}
		} else if !set[low] {
			return false, fmt.Sprintf("cpu lacks required flag %q", low)
		}
	}
	return true, ""
}

// Origin describes where a file or binary came from.
type Origin struct {
	Kind   string `json:"kind"`
	Name   string `json:"name,omitempty"`
	Source string `json:"source,omitempty"`
	Row    string `json:"row,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Validate checks origin fields.
func (o Origin) Validate() error {
	if !slices.Contains(ValidOriginKinds, o.Kind) {
		return fmt.Errorf("origin.kind %q must be one of %s", o.Kind, strings.Join(ValidOriginKinds, ", "))
	}
	return nil
}

// InstallAttrs are filesystem attributes for an installed or edited file.
type InstallAttrs struct {
	Mode  string   `json:"mode,omitempty"`
	Owner string   `json:"owner,omitempty"`
	Flags []string `json:"flags,omitempty"`
}

// Validate checks mode, owner, and chflags values.
func (a InstallAttrs) Validate() error {
	if a.Mode != "" && !reMode.MatchString(a.Mode) {
		return fmt.Errorf("invalid mode %q", a.Mode)
	}
	if a.Owner != "" && !reOwner.MatchString(a.Owner) {
		return fmt.Errorf("invalid owner %q", a.Owner)
	}
	for _, fl := range a.Flags {
		if !slices.Contains(ValidInstallFlags, fl) {
			return fmt.Errorf("invalid flag %q", fl)
		}
	}
	return nil
}

// ToMakeAttributes converts to patcher/make.Attributes with defaults.
func (a InstallAttrs) ToMakeAttributes() mk.Attributes {
	mode := a.Mode
	if mode == "" {
		mode = "0644"
	}
	owner := a.Owner
	if owner == "" {
		owner = "root:wheel"
	}
	return mk.Attributes{
		Mode:  mode,
		Owner: owner,
		Flags: slices.Clone(a.Flags),
	}
}

// MkdirItem declares a directory to create on the target root (Group 1 mkdir).
type MkdirItem struct {
	Path   string   `json:"path"`
	Mode   string   `json:"mode,omitempty"`
	Owner  string   `json:"owner,omitempty"`
	Flags  []string `json:"flags,omitempty"`
	Reason string   `json:"reason"`
}

// InstallItem declares a whole file or directory tree installed onto the target root (Group 1 install).
type InstallItem struct {
	To         string   `json:"to"`
	From       string   `json:"from"`
	Origin     Origin   `json:"origin"`
	Tree       bool     `json:"tree,omitempty"`
	Unpack     bool     `json:"unpack,omitempty"`
	Exclude    []string `json:"exclude,omitempty"`
	Content    string   `json:"content,omitempty"`
	Mode       string   `json:"mode,omitempty"`
	Owner      string   `json:"owner,omitempty"`
	Flags      []string `json:"flags,omitempty"`
	DropXattrs []string `json:"drop_xattrs,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// EditTarget declares one or more Group 1 edits applied to an existing file on the target root.
type EditTarget struct {
	Path       string        `json:"path"`
	Arch       string        `json:"arch,omitempty"`
	InputFrom  string        `json:"input_from,omitempty"`
	WhenTarget string        `json:"when_target,omitempty"`
	Origin     Origin        `json:"origin"`
	Ops        []EditOp      `json:"ops"`
	Sign       *mk.Sign      `json:"sign,omitempty"`
	Holds      string        `json:"holds,omitempty"`
	HoldsWhy   string        `json:"holds_why,omitempty"`
	Install    *InstallAttrs `json:"install,omitempty"`
}

// EditOp is one Group 1 operation inside EditTarget.Ops.
type EditOp struct {
	ID         string            `json:"id"`
	Op         string            `json:"op"`
	Args       json.RawMessage   `json:"args"`
	ArgReasons map[string]string `json:"arg_reasons,omitempty"`
	Reason     string            `json:"reason"`
	Evidence   string            `json:"evidence,omitempty"`
}

// RemoveItem declares a stock file removed by the patch (emits delta.VerbRemoved).
type RemoveItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// LateOp declares one Group 2 typed late operation executed during image assembly.
type LateOp struct {
	ID     string         `json:"id"`
	Op     string         `json:"op"`
	Path   string         `json:"path"`
	Args   map[string]any `json:"args"`
	Reason string         `json:"reason"`
}

// ProofRecord captures hardware validation evidence for a specific patch version and content digest.
type ProofRecord struct {
	Model    string `json:"model"`
	OS       string `json:"os"`
	Donor    string `json:"donor"`
	Version  int    `json:"version,omitempty"`
	Digest   string `json:"digest"`
	Output   string `json:"output,omitempty"`
	Evidence string `json:"evidence"`
}

// ReadPatch parses and validates a schema: 3 *.patch.json payload, refusing unknown fields.
func ReadPatch(raw []byte) (*Patch, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var p Patch
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("parse schema 3 patch: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("parse schema 3 patch: trailing data after JSON object")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// LoadFile reads and validates a *.patch.json file from disk.
func LoadFile(path string) (*Patch, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, err := ReadPatch(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Discover walks root recursively and loads every *.patch.json file in deterministic order.
func Discover(root string) ([]*Patch, error) {
	walkRoot := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		walkRoot = resolved
	}
	var paths []string
	err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".patch.json") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	out := make([]*Patch, 0, len(paths))
	seen := map[string]string{}
	for _, p := range paths {
		parsed, err := LoadFile(p)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[parsed.ID]; dup {
			return nil, fmt.Errorf("duplicate patch id %q in %s and %s", parsed.ID, prev, p)
		}
		seen[parsed.ID] = p
		out = append(out, parsed)
	}
	return out, nil
}

// DiscoverDirs walks one or more patch roots and returns all discovered *.patch.json files.
// Missing optional roots after the first are silently skipped (used for gitignored local overlays
// such as store/patches).
func DiscoverDirs(roots ...string) ([]*Patch, error) {
	var out []*Patch
	seen := map[string]string{}
	for i, root := range roots {
		if root == "" {
			continue
		}
		if i > 0 {
			if st, err := os.Stat(root); err != nil || !st.IsDir() {
				continue
			}
		}
		found, err := Discover(root)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			if prev, dup := seen[p.ID]; dup {
				return nil, fmt.Errorf("duplicate patch id %q across %s and %s", p.ID, prev, root)
			}
			seen[p.ID] = root
			out = append(out, p)
		}
	}
	return out, nil
}

// Validate checks every structural, provenance, op, and proof invariant on p.
func (p *Patch) Validate() error {
	var bad []string
	add := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }

	if p.Schema != SchemaVersion {
		add("schema must be %d, got %d", SchemaVersion, p.Schema)
	}
	if !rePatchID.MatchString(p.ID) {
		add("id %q must match ^[a-z0-9][a-z0-9-]*$", p.ID)
	}
	if p.Version < 1 {
		add("version must be >= 1")
	}
	if strings.TrimSpace(p.Summary) == "" {
		add("summary is required")
	}
	if !delta.ValidStatus(p.Status) {
		add("status %q must be one of tested, experimental, dev", p.Status)
	}
	if !rePatchID.MatchString(p.Pack) {
		add("pack %q must match ^[a-z0-9][a-z0-9-]*$", p.Pack)
	}
	if !slices.Contains(StageOrder, p.Stage) {
		add("stage %q must be one of %s", p.Stage, strings.Join(StageOrder, ", "))
	}
	if p.Part != "" && !delta.ValidPart(p.Part) {
		add("part %q is not a valid 7-part name", p.Part)
	}
	if !p.Requires.OS.IsSet() || !p.Requires.Donor.IsSet() || !p.Requires.CPU.IsSet() || !p.Requires.GPU.IsSet() || !p.Requires.Firmware.IsSet() {
		add(`requires must specify os, donor, cpu, gpu, and firmware (each "any" or a non-empty list)`)
	}

	seenAfter := map[string]bool{}
	for i, dep := range p.After {
		if !rePatchID.MatchString(dep.Patch) {
			add("after[%d]: invalid patch id %q", i, dep.Patch)
		} else if dep.Patch == p.ID {
			add("after[%d]: patch cannot depend on itself", i)
		} else if seenAfter[dep.Patch] {
			add("after[%d]: duplicate dependency %q", i, dep.Patch)
		} else {
			seenAfter[dep.Patch] = true
		}
		if strings.TrimSpace(dep.Reason) == "" {
			add("after[%d] (%s): reason is required", i, dep.Patch)
		}
	}

	if len(p.Mkdir) == 0 && len(p.Install) == 0 && len(p.Edit) == 0 && len(p.Remove) == 0 && len(p.Late) == 0 {
		add("patch must declare at least one mkdir, install, edit, remove, or late action")
	}

	seenInstall := map[string]bool{}
	for i, m := range p.Mkdir {
		if !patch.PlainPath(m.Path) {
			add("mkdir[%d]: invalid relative path %q", i, m.Path)
		}
		if err := (InstallAttrs{Mode: m.Mode, Owner: m.Owner, Flags: m.Flags}).Validate(); err != nil {
			add("mkdir[%d] (%s): %v", i, m.Path, err)
		}
		if strings.TrimSpace(m.Reason) == "" {
			add("mkdir[%d] (%s): reason is required", i, m.Path)
		}
	}

	for i, item := range p.Install {
		if !patch.PlainPath(item.To) {
			add("install[%d]: invalid relative target path %q", i, item.To)
		} else if seenInstall[item.To] {
			add("install[%d]: duplicate target path %q", i, item.To)
		} else {
			seenInstall[item.To] = true
		}
		if !reFrom.MatchString(item.From) {
			add("install[%d] (%s): from %q must use a scheme (artifact:, donor:, oclp:, file:, opencore:)", i, item.To, item.From)
		}
		if err := item.Origin.Validate(); err != nil {
			add("install[%d] (%s): %v", i, item.To, err)
		}
		if err := (InstallAttrs{Mode: item.Mode, Owner: item.Owner, Flags: item.Flags}).Validate(); err != nil {
			add("install[%d] (%s): %v", i, item.To, err)
		}
	}

	seenEdit := map[string]bool{}
	for i, ed := range p.Edit {
		if !patch.PlainPath(ed.Path) {
			add("edit[%d]: invalid relative path %q", i, ed.Path)
		} else if seenEdit[ed.Path] {
			add("edit[%d]: duplicate edit target %q", i, ed.Path)
		} else {
			seenEdit[ed.Path] = true
		}
		if ed.Arch != "" && ed.Arch != "x86_64" && ed.Arch != "arm64" && ed.Arch != "universal" {
			add("edit[%d] (%s): arch %q must be x86_64, arm64, or universal", i, ed.Path, ed.Arch)
		}
		if err := ed.Origin.Validate(); err != nil {
			add("edit[%d] (%s): %v", i, ed.Path, err)
		}
		if ed.Holds != "" && ed.Holds != patch.Ours && ed.Holds != patch.Derived {
			add("edit[%d] (%s): holds must be %q or %q", i, ed.Path, patch.Ours, patch.Derived)
		}
		if ed.Holds == patch.Derived && strings.TrimSpace(ed.HoldsWhy) == "" {
			add("edit[%d] (%s): holds=derived requires holds_why", i, ed.Path)
		}
		if ed.Install != nil {
			if err := ed.Install.Validate(); err != nil {
				add("edit[%d] (%s): install: %v", i, ed.Path, err)
			}
		}
		if len(ed.Ops) == 0 {
			add("edit[%d] (%s): ops must be non-empty", i, ed.Path)
		}
		if err := validateEditTargetOps(ed); err != nil {
			add("edit[%d] (%s): %v", i, ed.Path, err)
		}
	}

	for i, rm := range p.Remove {
		if !patch.PlainPath(rm.Path) {
			add("remove[%d]: invalid relative path %q", i, rm.Path)
		}
		if strings.TrimSpace(rm.Reason) == "" {
			add("remove[%d] (%s): reason is required", i, rm.Path)
		}
	}

	seenLate := map[string]bool{}
	for i, lo := range p.Late {
		if !rePatchID.MatchString(lo.ID) {
			add("late[%d]: invalid id %q", i, lo.ID)
		} else if seenLate[lo.ID] {
			add("late[%d]: duplicate late id %q", i, lo.ID)
		} else {
			seenLate[lo.ID] = true
		}
		if !patch.PlainPath(lo.Path) {
			add("late[%d] (%s): invalid relative path %q", i, lo.ID, lo.Path)
		}
		if strings.TrimSpace(lo.Reason) == "" {
			add("late[%d] (%s): reason is required", i, lo.ID)
		}
		if err := ValidateLateOp(lo); err != nil {
			add("late[%d] (%s): %v", i, lo.ID, err)
		}
	}

	for i, pr := range p.ProvenOn {
		if strings.TrimSpace(pr.Model) == "" {
			add("proven_on[%d]: model is required", i)
		}
		if strings.TrimSpace(pr.OS) == "" {
			add("proven_on[%d]: os is required", i)
		}
		if strings.TrimSpace(pr.Donor) == "" {
			add("proven_on[%d]: donor is required", i)
		}
		if pr.Version < 0 {
			add("proven_on[%d]: version must be >= 0", i)
		}
		if !reSHA256.MatchString(pr.Digest) {
			add("proven_on[%d]: digest must be 64 lowercase hex chars", i)
		}
		if pr.Output != "" && !reSHA256.MatchString(pr.Output) {
			add("proven_on[%d]: output must be 64 lowercase hex chars when set", i)
		}
		if strings.TrimSpace(pr.Evidence) == "" {
			add("proven_on[%d]: evidence is required", i)
		}
	}

	if p.OrderGroup != "" && p.OrderRank <= 0 {
		add("order_group %q requires positive order_rank", p.OrderGroup)
	}
	if p.OrderRank != 0 && p.OrderGroup == "" {
		add("order_rank %d requires non-empty order_group", p.OrderRank)
	}
	for i, pt := range p.Tests {
		switch pt.Kind {
		case "inventory", "bytes", "producer":
		default:
			add("tests[%d]: kind must be inventory, bytes, or producer, got %q", i, pt.Kind)
		}
		if strings.TrimSpace(pt.Detail) == "" {
			add("tests[%d]: detail is required", i)
		}
		if pt.Path != "" && !patch.PlainPath(pt.Path) {
			add("tests[%d]: invalid relative path %q", i, pt.Path)
		}
	}

	if len(bad) > 0 {
		return fmt.Errorf("invalid schema 3 patch %q: %s", p.ID, strings.Join(bad, "; "))
	}
	return nil
}

// ContentDigest returns the canonical SHA-256 digest of p excluding ProvenOn.
// Adding or updating hardware validation entries in proven_on never changes this digest.
func (p *Patch) ContentDigest() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	cp := *p
	cp.ProvenOn = nil
	raw, err := json.Marshal(cp)
	if err != nil {
		return "", fmt.Errorf("marshal patch for content digest: %w", err)
	}
	// Round-trip through generic JSON so map keys (e.g. LateOp.Args, EditOp.Args) are canonically sorted.
	var canonical any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&canonical); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// PartForPath maps a relative volume path and patch stage to one of Hao's 7 delta parts.
func PartForPath(relPath, stage string) delta.Part {
	clean := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
	switch {
	case stage == StageEFI || strings.HasPrefix(clean, "EFI/"):
		return delta.PartEFI
	case stage == StageRecovery:
		return delta.PartRecovery
	case strings.HasPrefix(clean, "System/Library/KernelCollections/") ||
		strings.HasPrefix(clean, "System/Library/Kernels/"):
		return delta.PartKernel
	case strings.HasPrefix(clean, "System/Cryptexes/") ||
		strings.HasPrefix(clean, "System/Volumes/Preboot/Cryptexes/"):
		return delta.PartCryptex
	case strings.HasPrefix(clean, "System/Volumes/Preboot/"):
		return delta.PartPreboot
	case strings.HasPrefix(clean, "System/Volumes/Data/") ||
		strings.HasPrefix(clean, "Users/") ||
		strings.HasPrefix(clean, "Library/") ||
		strings.HasPrefix(clean, "private/var/"):
		return delta.PartData
	default:
		return delta.PartSystem
	}
}

// IsDSCOnly reports whether p exclusively declares dsc.replace edit ops (handled inside
// shared-cache repair rather than direct System file installation).
func (p *Patch) IsDSCOnly() bool {
	if p == nil || len(p.Edit) == 0 || len(p.Install) > 0 || len(p.Mkdir) > 0 || len(p.Remove) > 0 || len(p.Late) > 0 {
		return false
	}
	for _, ed := range p.Edit {
		if len(ed.Ops) == 0 {
			return false
		}
		for _, op := range ed.Ops {
			if op.Op != "dsc.replace" {
				return false
			}
		}
	}
	return true
}

// IsHardwareLayer reports whether p is an oclp-hook patch whose files are delivered by the
// dedicated hardware overlay layer (origin.kind == "oclp", no direct edits or late ops).
func (p *Patch) IsHardwareLayer() bool {
	if p == nil || p.Stage != StageOCLPHook || len(p.Install) == 0 || len(p.Edit) > 0 || len(p.Mkdir) > 0 || len(p.Remove) > 0 || len(p.Late) > 0 {
		return false
	}
	for _, ins := range p.Install {
		if ins.Origin.Kind != "oclp" {
			return false
		}
	}
	return true
}

// TestContext provides operational inputs for evaluating a patch's declarative Tests predicates
// ("inventory", "bytes", and "producer"). Nil fields skip checks that depend on unavailable context.
type TestContext struct {
	AvailableRows map[string]bool
	TargetRoot    string
	Source        SourceResolver
	HasProducer   func(lateOp string) bool
	// InstalledByPatch marks paths installed earlier in the same patch (so pre-apply bytes
	// checks skip targets that are created by this patch's own Install step).
	InstalledByPatch map[string]bool
	// UnpackedByPatch lists directory prefixes unpacked by this patch's own Install step
	// (e.g. CPIO archives whose extracted files are edited later in the same patch).
	UnpackedByPatch []string
}

// DefaultLateOpRegistered reports whether a schema: 3 Group 2 late op has a backing
// producer registered in reg.
func DefaultLateOpRegistered(reg *producer.Registry, lateOp string) bool {
	if reg == nil {
		return false
	}
	hasAny := func(ops ...string) bool {
		for _, op := range ops {
			if _, ok := reg.Get(op); ok {
				return true
			}
		}
		return false
	}
	switch lateOp {
	case LateKCLink:
		return hasAny(producer.OpKernelLink)
	case LateCryptexRebuild:
		return hasAny(producer.OpCryptexSeal)
	case LateHaoEmbedStubs:
		return hasAny(producer.OpRuntimeEmbed, producer.OpControlCenterGuards, producer.OpCryptexSeal)
	case LateHaoRecordIdentities:
		return hasAny(producer.OpNativeIdentities)
	case LateHaoStamp:
		return hasAny(producer.OpOpenCoreBindRepairs)
	case LateOCBindKernelRepairs:
		return hasAny(producer.OpOpenCoreBindRepairs, producer.OpOpenCoreGeneric, producer.OpOpenCoreMergeBack, producer.OpOpenCoreLiveText)
	case LateAOTBuild:
		return hasAny(producer.OpAOTLook, producer.OpAOTInstall)
	case LateRecoveryDevSSH:
		return hasAny(producer.OpOpenCoreBindRepairs)
	default:
		return false
	}
}

// EvaluateTests operationally evaluates every declarative PatchTest on p against eval.
// Returns the first failing predicate error, or nil when every applicable test passes.
func EvaluateTests(ctx context.Context, p *Patch, eval TestContext) error {
	if p == nil {
		return errors.New("evaluate tests: nil patch")
	}
	editByPath := make(map[string]EditTarget, len(p.Edit))
	for _, ed := range p.Edit {
		editByPath[ed.Path] = ed
	}
	lateOps := make(map[string]bool, len(p.Late))
	for _, lo := range p.Late {
		lateOps[lo.Op] = true
	}

	for _, pt := range p.Tests {
		switch pt.Kind {
		case "inventory":
			if err := evalInventoryTest(p, pt, eval); err != nil {
				return err
			}
		case "bytes":
			if err := evalBytesTest(ctx, p, pt, editByPath, eval); err != nil {
				return err
			}
		case "producer":
			if err := evalProducerTest(p, pt, lateOps, eval); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown test kind %q", pt.Kind)
		}
	}
	return nil
}

func evalInventoryTest(p *Patch, pt PatchTest, eval TestContext) error {
	det := strings.TrimSpace(pt.Detail)
	if rest, ok := strings.CutPrefix(det, "verified input row "); ok {
		row := strings.TrimSpace(strings.TrimSuffix(rest, " present"))
		if row == "" {
			return fmt.Errorf("inventory test missing input row name in %q", det)
		}
		if eval.AvailableRows != nil && !eval.AvailableRows[row] {
			return fmt.Errorf("inventory: required input row %q is missing", row)
		}
		return nil
	}
	if rest, ok := strings.CutPrefix(det, "declarative target paths valid for stage "); ok {
		stage := strings.TrimSpace(rest)
		if stage != p.Stage {
			return fmt.Errorf("inventory: declared test stage %q != patch stage %q", stage, p.Stage)
		}
		for _, m := range p.Mkdir {
			if !patch.PlainPath(m.Path) {
				return fmt.Errorf("inventory: invalid mkdir path %q", m.Path)
			}
		}
		for _, ins := range p.Install {
			if !patch.PlainPath(ins.To) {
				return fmt.Errorf("inventory: invalid install path %q", ins.To)
			}
		}
		for _, ed := range p.Edit {
			if !patch.PlainPath(ed.Path) {
				return fmt.Errorf("inventory: invalid edit path %q", ed.Path)
			}
		}
		for _, rm := range p.Remove {
			if !patch.PlainPath(rm.Path) {
				return fmt.Errorf("inventory: invalid remove path %q", rm.Path)
			}
		}
		return nil
	}
	return nil
}

func evalBytesTest(ctx context.Context, p *Patch, pt PatchTest, editByPath map[string]EditTarget, eval TestContext) error {
	if pt.Path == "" {
		return fmt.Errorf("bytes test missing target path")
	}
	ed, ok := editByPath[pt.Path]
	if !ok {
		return fmt.Errorf("bytes: path %q is not a declared edit target in patch %q", pt.Path, p.ID)
	}
	// DSC edits target inside the shared cache (verified by cryptex/seal cachefix, not on-disk files).
	allDSC := len(ed.Ops) > 0
	for _, op := range ed.Ops {
		if op.Op != "dsc.replace" {
			allDSC = false
			break
		}
	}
	if allDSC {
		return nil
	}
	if eval.TargetRoot == "" && eval.Source == nil {
		return nil
	}
	if ed.InputFrom == "" {
		if eval.InstalledByPatch[ed.Path] {
			return nil
		}
		for _, dir := range eval.UnpackedByPatch {
			if dir != "" && strings.HasPrefix(ed.Path, dir+"/") {
				return nil
			}
		}
	}
	var (
		input []byte
		err   error
	)
	if ed.InputFrom != "" {
		if eval.Source == nil {
			return fmt.Errorf("bytes(%s): input_from %q requires a SourceResolver", ed.Path, ed.InputFrom)
		}
		input, err = eval.Source.Resolve(ed.InputFrom)
		if err != nil {
			return fmt.Errorf("bytes(%s): resolve %s: %w", ed.Path, ed.InputFrom, err)
		}
	} else {
		if eval.TargetRoot == "" {
			return nil
		}
		input, err = os.ReadFile(filepath.Join(eval.TargetRoot, filepath.FromSlash(ed.Path)))
		if err != nil {
			return fmt.Errorf("bytes(%s): target file missing or unreadable: %w", ed.Path, err)
		}
	}
	var entitlements []byte
	if ed.Sign != nil && len(ed.Sign.EntitlementsFrom) > 0 {
		kind := ed.Sign.EntitlementsFrom["kind"]
		refPath := ed.Sign.EntitlementsFrom["path"]
		if kind != "" && refPath != "" && eval.Source != nil {
			entitlements, err = eval.Source.Resolve(kind + ":" + refPath)
			if err != nil {
				return fmt.Errorf("bytes(%s): resolve entitlements %s:%s: %w", ed.Path, kind, refPath, err)
			}
		}
	}
	if _, _, _, err := ApplyEditTarget(ctx, p.ID, ed, input, entitlements); err != nil {
		return fmt.Errorf("bytes(%s): target bytes incompatible with declared ops: %w", ed.Path, err)
	}
	return nil
}

func evalProducerTest(p *Patch, pt PatchTest, lateOps map[string]bool, eval TestContext) error {
	det := strings.TrimSpace(pt.Detail)
	rest, ok := strings.CutPrefix(det, "late producer ")
	if !ok {
		return nil
	}
	op, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
	if op == "" {
		return fmt.Errorf("producer test missing late op name in %q", det)
	}
	if !lateOps[op] {
		return fmt.Errorf("producer: declared test op %q is not present in patch %q late ops", op, p.ID)
	}
	if eval.HasProducer != nil && !eval.HasProducer(op) {
		return fmt.Errorf("producer: backing producer for late op %q is not registered", op)
	}
	return nil
}
