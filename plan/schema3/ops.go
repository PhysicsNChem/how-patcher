package schema3

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	mk "github.com/lythka/hao/plan/make"
	"github.com/lythka/hao/plan/patch"
	"howett.net/plist"
)

// Group 1 (direct) operations allowed in EditTarget.Ops.
var Group1Ops = []string{
	// Mach-O structural ops
	"macho.add-dylib",
	"macho.set-install-name",
	"macho.weaken-dylib",
	"macho.set-info-plist",
	// Byte / DSC patching ops
	"bytes.replace",
	"dsc.replace",
	// Document / plist / OpenCore config.plist ops
	"plist.set",
	"plist.delete",
	"plist.append",
	"opencore.set",
	"opencore.kernel-add",
	"opencore.kernel-patch",
	"text.insert",
}

// Group 2 (typed late) operations allowed in Patch.Late.
// This closed allowlist replaces all legacy target_step shell hooks.
const (
	LateKCLink              = "kc.link"
	LateHaoEmbedStubs       = "hao.embed-stubs"
	LateHaoRecordIdentities = "hao.record-identities"
	LateHaoStamp            = "hao.stamp"
	LateOCBindKernelRepairs = "oc.bind-kernel-repairs"
	LateCryptexRebuild      = "cryptex.rebuild"
	LateAOTBuild            = "aot.build"
	LateRecoveryDevSSH      = "recovery.dev-ssh"
)

// Group2LateOps lists the closed set of typed late operations.
var Group2LateOps = []string{
	LateKCLink,
	LateHaoEmbedStubs,
	LateHaoRecordIdentities,
	LateHaoStamp,
	LateOCBindKernelRepairs,
	LateCryptexRebuild,
	LateAOTBuild,
	LateRecoveryDevSSH,
}

// IsGroup1Op reports whether name is a supported Group 1 direct edit op.
func IsGroup1Op(name string) bool {
	return slices.Contains(Group1Ops, name)
}

// IsGroup2LateOp reports whether name is a supported Group 2 typed late op.
func IsGroup2LateOp(name string) bool {
	return slices.Contains(Group2LateOps, name)
}

func isDocOp(op string) bool {
	switch op {
	case "plist.set", "plist.delete", "plist.append",
		"opencore.set", "opencore.kernel-add", "opencore.kernel-patch",
		"text.insert":
		return true
	default:
		return false
	}
}

func isExtendedPlistOp(op string) bool {
	return op == "plist.delete" || op == "plist.append"
}

// bytesReplaceArgs are the structured arguments for bytes.replace and dsc.replace.
type bytesReplaceArgs struct {
	Find        string               `json:"find,omitempty"`
	Replace     string               `json:"replace,omitempty"`
	Mask        string               `json:"mask,omitempty"`
	ReplaceMask string               `json:"replace_mask,omitempty"`
	Count       *int                 `json:"count,omitempty"`
	At          json.RawMessage      `json:"at,omitempty"`
	Base        string               `json:"base,omitempty"`
	Limit       *int                 `json:"limit,omitempty"`
	Section     string               `json:"section,omitempty"`
	// Image is an optional sub-image label for dsc.replace (e.g. RosettaOS cache image path).
	Image string `json:"image,omitempty"`
	// Resolved holds input-sha256 -> pre-resolved byte patch sites for dsc.replace.
	Resolved map[string][]mk.Site `json:"resolved,omitempty"`
	// Fn is an optional matcher function label when Resolved is populated.
	Fn string `json:"fn,omitempty"`
}

func decodeBytesReplaceArgs(raw json.RawMessage, allowImage bool) (*bytesReplaceArgs, error) {
	var a bytesReplaceArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&a); err != nil {
		return nil, err
	}
	if !allowImage && (a.Image != "" || len(a.Resolved) > 0 || a.Fn != "") {
		return nil, errors.New("bytes.replace does not take image/resolved (use dsc.replace)")
	}
	if len(a.Resolved) > 0 {
		for sha, sites := range a.Resolved {
			if !reSHA256.MatchString(sha) {
				return nil, fmt.Errorf("dsc.replace: resolved key %q must be 64 lowercase hex chars", sha)
			}
			if len(sites) == 0 {
				return nil, fmt.Errorf("dsc.replace: resolved[%s] must be non-empty", sha)
			}
		}
		return &a, nil
	}
	if strings.TrimSpace(a.Find) == "" || strings.TrimSpace(a.Replace) == "" {
		return nil, errors.New("find and replace hex bytes are required")
	}
	find, err1 := decodeHex(a.Find)
	repl, err2 := decodeHex(a.Replace)
	if err1 != nil || err2 != nil {
		return nil, errors.New("find and replace must be valid hex bytes")
	}
	if len(find) != len(repl) {
		return nil, errors.New("find and replace must be the same length")
	}
	return &a, nil
}

func decodeHex(s string) ([]byte, error) {
	clean := strings.Join(strings.Fields(s), "")
	b, err := hex.DecodeString(clean)
	if err != nil || len(b) == 0 {
		return nil, fmt.Errorf("invalid hex bytes: %.40q", s)
	}
	return b, nil
}

func validateEditTargetOps(target EditTarget) error {
	seen := map[string]bool{}
	docCount, binCount := 0, 0
	for i, op := range target.Ops {
		where := fmt.Sprintf("op[%d]", i)
		if !rePatchID.MatchString(op.ID) {
			return fmt.Errorf("%s: invalid op id %q", where, op.ID)
		}
		if seen[op.ID] {
			return fmt.Errorf("duplicate op id %q", op.ID)
		}
		seen[op.ID] = true
		if strings.TrimSpace(op.Reason) == "" {
			return fmt.Errorf("%s: reason is required", op.ID)
		}
		if !IsGroup1Op(op.Op) {
			return fmt.Errorf("%s: unsupported Group 1 op %q", op.ID, op.Op)
		}
		if len(bytes.TrimSpace(op.Args)) == 0 {
			return fmt.Errorf("%s: args object is required", op.ID)
		}
		if isDocOp(op.Op) {
			docCount++
			if err := validateDocOp(op); err != nil {
				return fmt.Errorf("%s: %w", op.ID, err)
			}
		} else {
			binCount++
			if err := validateBinaryOp(op); err != nil {
				return fmt.Errorf("%s: %w", op.ID, err)
			}
		}
	}
	if docCount > 0 && binCount > 0 {
		return errors.New("cannot mix document/plist ops with binary ops on the same target")
	}
	if docCount > 0 && target.Sign != nil {
		return errors.New("document/plist targets cannot carry a code signature")
	}
	// If the target converts cleanly to a patcher/make.Spec, validate via make.Spec.Check too.
	if !targetHasExtendedPlistOps(target) {
		if _, err := ConvertEditToMakeSpec(&Patch{ID: "check"}, target); err != nil {
			return err
		}
	}
	return nil
}

func targetHasExtendedPlistOps(target EditTarget) bool {
	for _, op := range target.Ops {
		if isExtendedPlistOp(op.Op) {
			return true
		}
	}
	return false
}

func validateDocOp(op EditOp) error {
	switch op.Op {
	case "plist.delete":
		var a struct {
			Key       []any `json:"key"`
			IfPresent bool  `json:"if_present"`
		}
		dec := json.NewDecoder(bytes.NewReader(op.Args))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if err := dec.Decode(&a); err != nil {
			return fmt.Errorf("plist.delete args: %w", err)
		}
		if len(a.Key) == 0 {
			return errors.New("plist.delete requires a non-empty key path")
		}
		return nil
	case "plist.append":
		var a struct {
			Key   []any           `json:"key"`
			Value json.RawMessage `json:"value"`
		}
		dec := json.NewDecoder(bytes.NewReader(op.Args))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if err := dec.Decode(&a); err != nil {
			return fmt.Errorf("plist.append args: %w", err)
		}
		if len(a.Key) == 0 || len(bytes.TrimSpace(a.Value)) == 0 {
			return errors.New("plist.append requires key and value")
		}
		return nil
	default:
		// plist.set, opencore.set, opencore.kernel-add, opencore.kernel-patch, text.insert
		// are validated through ConvertEditToMakeSpec + patch.ParseChanges.
		return nil
	}
}

func validateBinaryOp(op EditOp) error {
	switch op.Op {
	case "bytes.replace":
		_, err := decodeBytesReplaceArgs(op.Args, false)
		return err
	case "dsc.replace":
		_, err := decodeBytesReplaceArgs(op.Args, true)
		return err
	case "macho.add-dylib", "macho.set-install-name", "macho.weaken-dylib", "macho.set-info-plist":
		return nil
	default:
		return fmt.Errorf("unknown binary op %q", op.Op)
	}
}

// ConvertEditToMakeSpec converts a schema: 3 EditTarget into a validated patcher/make.Spec (Format 2)
// so Group 1 ops reuse the existing Mach-O, byte-diff, doc, and signing engine verbatim.
func ConvertEditToMakeSpec(p *Patch, target EditTarget) (*mk.Spec, error) {
	if targetHasExtendedPlistOps(target) {
		return nil, fmt.Errorf("%s: contains plist.delete/plist.append; apply via ApplyEditTarget", target.Path)
	}
	origin := map[string]string{"kind": target.Origin.Kind}
	if origin["kind"] == "opencore" {
		// patcher/make format 2 origin kinds predate opencore; map cleanly to hao for make.Spec validation.
		origin["kind"] = "hao"
	}
	if target.Origin.Name != "" {
		origin["name"] = target.Origin.Name
	}
	if target.Origin.Row != "" {
		origin["row"] = target.Origin.Row
	}
	if target.Origin.Note != "" {
		origin["note"] = target.Origin.Note
	}

	holds := target.Holds
	if holds == "" {
		holds = patch.Ours
	}

	kind := patch.KindBytes
	if len(target.Ops) > 0 && isDocOp(target.Ops[0].Op) {
		kind = patch.KindDoc
	}

	arch := target.Arch
	if arch == "universal" {
		arch = ""
	}

	spec := &mk.Spec{
		Format:     2,
		Path:       target.Path,
		Kind:       kind,
		Arch:       arch,
		Origin:     origin,
		WhenTarget: target.WhenTarget,
		Sign:       target.Sign,
		Holds:      holds,
		HoldsWhy:   target.HoldsWhy,
		Edits:      make([]mk.Edit, 0, len(target.Ops)),
	}

	for _, op := range target.Ops {
		switch op.Op {
		case "bytes.replace", "dsc.replace":
			a, err := decodeBytesReplaceArgs(op.Args, op.Op == "dsc.replace")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
			if len(a.Resolved) > 0 {
				spec.Edits = append(spec.Edits, mk.Edit{
					ID:       op.ID,
					Kind:     "matcher",
					Reason:   op.Reason,
					Evidence: op.Evidence,
					Fn:       a.Fn,
					Resolved: a.Resolved,
				})
			} else {
				spec.Edits = append(spec.Edits, mk.Edit{
					ID:          op.ID,
					Kind:        "literal",
					Reason:      op.Reason,
					Evidence:    op.Evidence,
					Find:        a.Find,
					Replace:     a.Replace,
					Mask:        a.Mask,
					ReplaceMask: a.ReplaceMask,
					Count:       a.Count,
					At:          a.At,
					Base:        a.Base,
					Limit:       a.Limit,
					Section:     a.Section,
				})
			}
		default:
			spec.Edits = append(spec.Edits, mk.Edit{
				ID:         op.ID,
				Kind:       "op",
				Op:         op.Op,
				Args:       op.Args,
				ArgReasons: op.ArgReasons,
				Reason:     op.Reason,
				Evidence:   op.Evidence,
			})
		}
	}

	if err := spec.Check(); err != nil {
		return nil, err
	}
	if spec.IsDoc() {
		if _, err := spec.Changes(); err != nil {
			return nil, err
		}
	}
	return spec, nil
}

// ValidateLateOp validates a Group 2 typed late op against the closed allowlist and arg schema.
func ValidateLateOp(lo LateOp) error {
	if !IsGroup2LateOp(lo.Op) {
		return fmt.Errorf("unsupported Group 2 late op %q (allowed: %s)", lo.Op, strings.Join(Group2LateOps, ", "))
	}
	if lo.Args == nil {
		return fmt.Errorf("%s: args object is required", lo.Op)
	}
	switch lo.Op {
	case LateKCLink:
		col, ok := lo.Args["collection"].(string)
		if !ok || !slices.Contains([]string{"boot", "system", "auxiliary"}, col) {
			return errors.New(`kc.link requires args.collection ("boot", "system", or "auxiliary")`)
		}
		arch, ok := lo.Args["arch"].(string)
		if !ok || (arch != "x86_64" && arch != "arm64") {
			return errors.New(`kc.link requires args.arch ("x86_64" or "arm64")`)
		}
		return checkAllowedKeys(lo.Op, lo.Args, "collection", "arch", "allow_missing_kdk")
	case LateHaoEmbedStubs:
		// Supports either single-binary stub binding (identifier+stub+hashes) or manifest-driven system stub embedding (row+manifest).
		if row, hasRow := lo.Args["row"].(string); hasRow && strings.TrimSpace(row) != "" {
			return checkAllowedKeys(lo.Op, lo.Args, "row", "manifest", "verify_unbound")
		}
		for _, k := range []string{"identifier", "stub", "stub_sha256", "source_sha256", "result_sha256"} {
			v, ok := lo.Args[k].(string)
			if !ok || strings.TrimSpace(v) == "" {
				return fmt.Errorf("hao.embed-stubs requires string args.%s", k)
			}
			if strings.HasSuffix(k, "_sha256") && !reSHA256.MatchString(v) {
				return fmt.Errorf("hao.embed-stubs: args.%s must be 64 lowercase hex chars", k)
			}
		}
		return checkAllowedKeys(lo.Op, lo.Args, "identifier", "stub", "stub_sha256", "source_sha256", "result_sha256")
	case LateHaoRecordIdentities:
		progs, ok := stringSliceArg(lo.Args["programs"])
		if !ok || len(progs) == 0 {
			return errors.New("hao.record-identities requires non-empty string list args.programs")
		}
		for _, p := range progs {
			if !patch.PlainPath(p) {
				return fmt.Errorf("hao.record-identities: invalid relative path %q", p)
			}
		}
		return checkAllowedKeys(lo.Op, lo.Args, "programs")
	case LateHaoStamp:
		kc, ok := lo.Args["kernel_collection"].(string)
		if !ok || !patch.PlainPath(kc) {
			return errors.New("hao.stamp requires relative path args.kernel_collection")
		}
		sec, ok := lo.Args["section"].(string)
		if !ok || strings.TrimSpace(sec) == "" {
			return errors.New("hao.stamp requires args.section")
		}
		return checkAllowedKeys(lo.Op, lo.Args, "kernel_collection", "section")
	case LateOCBindKernelRepairs:
		if kc, hasKC := lo.Args["kernel_collection"]; hasKC {
			s, ok := kc.(string)
			if !ok || !patch.PlainPath(s) {
				return errors.New("oc.bind-kernel-repairs: args.kernel_collection must be a relative path")
			}
		} else if _, hasMode := lo.Args["mode"]; !hasMode {
			if _, hasChanges := lo.Args["changes"]; !hasChanges {
				return errors.New("oc.bind-kernel-repairs requires args.kernel_collection, args.changes, or args.mode")
			}
		}
		if rawAdd, has := lo.Args["add"]; has {
			if _, ok := stringSliceArg(rawAdd); !ok {
				return errors.New("oc.bind-kernel-repairs: args.add must be a list of kext names")
			}
		}
		return checkAllowedKeys(lo.Op, lo.Args, "kernel_collection", "add", "changes", "mode", "preserve_user_config")
	case LateCryptexRebuild:
		cx, ok := lo.Args["cryptex"].(string)
		if !ok || (cx != "os" && cx != "app") {
			return errors.New(`cryptex.rebuild requires args.cryptex ("os" or "app")`)
		}
		step, ok := lo.Args["step"].(string)
		if !ok || strings.TrimSpace(step) == "" {
			return errors.New("cryptex.rebuild requires args.step")
		}
		if rawReads, has := lo.Args["reads"]; has {
			reads, ok := stringSliceArg(rawReads)
			if !ok {
				return errors.New("cryptex.rebuild: args.reads must be a list of relative paths")
			}
			for _, r := range reads {
				if !patch.PlainPath(r) {
					return fmt.Errorf("cryptex.rebuild: invalid read path %q", r)
				}
			}
		}
		return checkAllowedKeys(lo.Op, lo.Args, "cryptex", "step", "reads")
	case LateAOTBuild:
		if rawTargets, has := lo.Args["targets"]; has {
			targets, ok := stringSliceArg(rawTargets)
			if !ok || len(targets) == 0 {
				return errors.New("aot.build: args.targets must be a non-empty list of relative paths")
			}
			for _, t := range targets {
				if !patch.PlainPath(t) {
					return fmt.Errorf("aot.build: invalid target path %q", t)
				}
			}
		}
		return checkAllowedKeys(lo.Op, lo.Args, "targets", "parallel")
	case LateRecoveryDevSSH:
		return checkAllowedKeys(lo.Op, lo.Args)
	default:
		return fmt.Errorf("unknown late op %q", lo.Op)
	}
}

func checkAllowedKeys(op string, args map[string]any, allowed ...string) error {
	for k := range args {
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("%s: unknown argument %q", op, k)
		}
	}
	return nil
}

func stringSliceArg(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

// applyExtendedPlistOps applies a sequence of plist.set, plist.delete, and plist.append ops directly
// to an XML or binary plist buffer and re-encodes in the input's original plist format.
func applyExtendedPlistOps(data []byte, ops []EditOp) ([]byte, error) {
	var doc any
	format, err := plist.Unmarshal(data, &doc)
	if err != nil {
		return nil, fmt.Errorf("unmarshal plist: %w", err)
	}
	for _, op := range ops {
		switch op.Op {
		case "plist.set":
			var a struct {
				Key   []any `json:"key"`
				Value any   `json:"value"`
			}
			dec := json.NewDecoder(bytes.NewReader(op.Args))
			dec.UseNumber()
			if err := dec.Decode(&a); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
			if err := setPlistKey(doc, a.Key, normalizeJSONValue(a.Value)); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
		case "plist.delete":
			var a struct {
				Key       []any `json:"key"`
				IfPresent bool  `json:"if_present"`
			}
			if err := json.Unmarshal(op.Args, &a); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
			if err := deletePlistKey(doc, a.Key, a.IfPresent); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
		case "plist.append":
			var a struct {
				Key   []any `json:"key"`
				Value any   `json:"value"`
			}
			dec := json.NewDecoder(bytes.NewReader(op.Args))
			dec.UseNumber()
			if err := dec.Decode(&a); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
			if err := appendPlistKey(doc, a.Key, normalizeJSONValue(a.Value)); err != nil {
				return nil, fmt.Errorf("%s: %w", op.ID, err)
			}
		default:
			return nil, fmt.Errorf("%s: op %q cannot be combined with extended plist ops", op.ID, op.Op)
		}
	}
	out, err := plist.MarshalIndent(doc, format, "\t")
	if err != nil {
		return nil, fmt.Errorf("marshal plist: %w", err)
	}
	return out, nil
}

func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeJSONValue(val)
		}
		return out
	default:
		return v
	}
}

func walkToParentDict(root any, key []any) (map[string]any, string, error) {
	if len(key) == 0 {
		return nil, "", errors.New("empty plist key path")
	}
	cur := root
	for i := 0; i < len(key)-1; i++ {
		k, ok := key[i].(string)
		if !ok {
			return nil, "", fmt.Errorf("plist key segment %d must be a string", i)
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("plist path segment %q is not a dictionary", k)
		}
		next, exists := m[k]
		if !exists {
			return nil, "", fmt.Errorf("plist key %q does not exist", k)
		}
		cur = next
	}
	m, ok := cur.(map[string]any)
	if !ok {
		return nil, "", errors.New("plist target parent is not a dictionary")
	}
	last, ok := key[len(key)-1].(string)
	if !ok {
		return nil, "", errors.New("final plist key must be a string")
	}
	return m, last, nil
}

func setPlistKey(root any, key []any, val any) error {
	m, last, err := walkToParentDict(root, key)
	if err != nil {
		return err
	}
	m[last] = val
	return nil
}

func deletePlistKey(root any, key []any, ifPresent bool) error {
	m, last, err := walkToParentDict(root, key)
	if err != nil {
		if ifPresent {
			return nil
		}
		return err
	}
	if _, exists := m[last]; !exists {
		if ifPresent {
			return nil
		}
		return fmt.Errorf("plist key %q not found", last)
	}
	delete(m, last)
	return nil
}

func appendPlistKey(root any, key []any, val any) error {
	m, last, err := walkToParentDict(root, key)
	if err != nil {
		return err
	}
	existing, ok := m[last]
	if !ok {
		m[last] = []any{val}
		return nil
	}
	arr, ok := existing.([]any)
	if !ok {
		return fmt.Errorf("plist key %q is not an array", last)
	}
	m[last] = append(arr, val)
	return nil
}
