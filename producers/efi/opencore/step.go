package opencore

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/work"
)

// The step of the recipe hao-opencore (its apply.sh): the kernel repairs are bound to the Boot kernel collection the
// image has just linked and installed into the OpenCore configuration with IntelCommpage.kext, HaoExec is copied and
// stamped, AMFI's dyld policy patch and the boot settings are added, and the finished configuration is checked.

// Run starts one of macOS's tools by its name and waits for it.
type Run func(ctx context.Context, argv ...string) error

// The two parts that read the collection's kernel and AMFI (hao-runtime's stamp_identity.py and src/amfi_dyld.py). The
// step's tests replace them: their synthetic collection has neither.
var (
	stampHaoExec func(kc, exe []byte, kext string) ([]byte, string, error)
	amfiDyld     = amfiDyldSum
)

// Step is one run of the recipe's step.
type Step struct {
	// System and ESP are the mounted volumes, as entered folders and as the paths the kit's scripts get.
	System, ESP         *os.Root
	SystemPath, ESPPath string
	// RecipePath is the recipe's folder in the kit ($P). Its inputs may be links to where the kit keeps a row.
	RecipePath string
	// Output takes the records (PATCH_OUTPUT_DIR).
	Output string
	// Scratch is where the folder for the bound repairs is made and removed again; empty: /private/var/tmp.
	Scratch string
	// Target is the target's platform_data as JSON, or nil.
	Target []byte
	Run   Run
	Say   func(string)
	Now   func() time.Time
	Stamp func(kc, exe []byte, kext string) ([]byte, string, error)
}

const (
	bootCollection = "System/Library/KernelCollections/BootKernelExtensions.kc"
	haoExec        = "EFI/OC/Kexts/HaoExec.kext"
	haoExecBinary  = "Contents/MacOS/HaoExec"
	// internalInstall is the edit of golden-gate-dyld-internal: dyld's internalInstall() answers true.
	internalInstall = "554889e5bf1000000031c00f1f0085c00f94c05dc3"
)

// replaceFile puts CONTENT at NAME of ROOT through a new file beside it, so a stop leaves the old file or the new one.
func replaceFile(root *os.Root, name string, content []byte) error {
	tmp := name + ".new"
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// copyData copies SRC of FROM onto DST of TO as ditto --norsrc --noextattr --noacl does: content and modification
// times only, into what is there; the EFI partition keeps nothing else.
func copyData(from *os.Root, src string, to *os.Root, dst string) error {
	return fs.WalkDir(from.FS(), src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := path.Join(dst, strings.TrimPrefix(strings.TrimPrefix(p, src), "/"))
		st, err := from.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case st.IsDir():
			return to.MkdirAll(target, 0o755)
		case st.Mode().IsRegular():
			content, err := from.ReadFile(p)
			if err != nil {
				return err
			}
			if err := to.WriteFile(target, content, 0o644); err != nil {
				return err
			}
			return to.Chtimes(target, st.ModTime(), st.ModTime())
		}
		return fmt.Errorf("%s is neither a file nor a folder: it cannot be on the EFI partition", p)
	})
}

// installRepairs is CONFIG with the artifact's recorded kernel repairs and its IntelCommpage entry; everything else of
// the target's configuration stays (src/repairs.py). COLLECTIONSHA must match the collection the artifact was bound to:
// the repairs hold addresses of its layout.
func installRepairs(config []byte, artifact *os.Root, collectionSHA string) ([]byte, int, error) {
	record, _, err := readObject(artifact, "build.json")
	if err != nil {
		return nil, 0, err
	}
	capture := record.Obj("inputs").Obj("early_vm_repair").Obj("capture")
	if capture == nil || collectionSHA != capture.Str("collection_sha256") {
		return nil, 0, errors.New("Target BootKC differs from the recorded kernel collection")
	}
	donorBytes, err := artifact.ReadFile(configPath)
	if err != nil {
		return nil, 0, err
	}
	patches, err := recordedPatches(record, donorBytes)
	if err != nil {
		return nil, 0, err
	}
	donor, _, err := plist.ReadPlist(donorBytes)
	if err != nil {
		return nil, 0, err
	}
	root, _, err := plist.ReadPlist(config)
	if err != nil {
		return nil, 0, fmt.Errorf("the OpenCore configuration is no property list: %w", err)
	}
	kernel, _ := plistGet(root, "Kernel").(*plist.PlistDict)
	existing, add := plistList(plistGet(kernel, "Patch")), plistList(plistGet(kernel, "Add"))
	if existing == nil || add == nil {
		return nil, 0, errors.New("the OpenCore configuration has no Kernel.Patch or Kernel.Add")
	}
	comments := map[string]bool{}
	for _, p := range patches {
		comments[plistGet(p, "Comment").(string)] = true
	}
	kept := &plist.PlistArray{}
	for _, p := range existing.Items {
		comment, ok := plistGet(p, "Comment").(string)
		if !ok {
			return nil, 0, errors.New("a Kernel.Patch entry of the OpenCore configuration has no Comment")
		}
		if !comments[comment] && !strings.HasPrefix(comment, "Startup trace ") {
			kept.Items = append(kept.Items, p)
		}
	}
	for _, p := range patches {
		kept.Items = append(kept.Items, p)
	}
	kernel.Set("Patch", kept)
	const bundle = "IntelCommpage.kext"
	var entries []any
	for _, e := range plistList(plistGet(plistGet(donor, "Kernel"), "Add")).Items {
		if plistGet(e, "BundlePath") == bundle {
			entries = append(entries, e)
		}
	}
	if len(entries) != 1 {
		return nil, 0, errors.New("the repair artifact has no single IntelCommpage Kernel.Add entry")
	}
	others := &plist.PlistArray{}
	for _, e := range add.Items {
		name, ok := plistGet(e, "BundlePath").(string)
		if !ok {
			return nil, 0, errors.New("a Kernel.Add entry of the OpenCore configuration has no BundlePath")
		}
		if name != bundle {
			others.Items = append(others.Items, e)
		}
	}
	others.Items = append(others.Items, entries[0])
	kernel.Set("Add", others)
	out, err := plist.WritePlist(sortedPlist(root), false)
	return out, len(patches), err
}

func (s Step) say(text string) {
	if s.Say != nil {
		s.Say(text)
	}
}

// stageTo performs all kernel repair binding, HaoExec stamping, AMFI dyld policy patching, and
// OpenCore config edits using read-only reads from s.System, s.ESP, and s.RecipePath, writing
// ONLY the resulting EFI/OC kexts and config.plist into stageOut and returning diagnostic JSON records.
func (s Step) stageTo(ctx context.Context, stageOut *os.Root) (map[string][]byte, error) {
	if s.Now == nil {
		s.Now = time.Now
	}
	scratch := s.Scratch
	if scratch == "" {
		scratch = "/private/var/tmp"
	}
	if resolved, err := filepath.EvalSymlinks(scratch); err == nil {
		scratch = resolved
	}
	workDir, err := os.MkdirTemp(scratch, "kernel-repairs.")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)
	collection, err := s.System.ReadFile(bootCollection)
	if err != nil {
		return nil, err
	}
	collectionSHA := work.SHA256(collection)
	collectionPath := filepath.Join(s.SystemPath, bootCollection)
	recipe, err := os.OpenRoot(s.RecipePath)
	if err != nil {
		return nil, err
	}
	defer recipe.Close()
	// an input is a folder or file of the kit, or a link to one: it is entered where it really is
	input := func(name string) (string, error) {
		return filepath.EvalSymlinks(filepath.Join(s.RecipePath, "inputs", name))
	}
	rowPath, err := input("kernel_repair_efi")
	if err != nil {
		return nil, err
	}
	row, err := os.OpenRoot(rowPath)
	if err != nil {
		return nil, err
	}
	defer row.Close()
	profilePath, err := input("kernel_repair_binding")
	if err != nil {
		return nil, err
	}
	profile, err := os.ReadFile(filepath.Join(profilePath, "profile.json"))
	if err != nil {
		return nil, err
	}
	headerPath, err := input("intel_commpage_abi")
	if err != nil {
		return nil, err
	}
	header, err := os.ReadFile(headerPath)
	if err != nil {
		return nil, err
	}
	runtimePath, err := input("hao_runtime")
	if err != nil {
		return nil, err
	}
	runtime, err := os.OpenRoot(runtimePath)
	if err != nil {
		return nil, err
	}
	defer runtime.Close()
	stage, err := recipe.OpenRoot("build")
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}

	records := map[string][]byte{}
	// kmutil writes its build folder and a new UUID into every collection. The recorded repairs bind unchanged only
	// after every member they use was found identical.
	rowBound := filepath.Join(workDir, "artifact")
	record, err := Recorded{Recipe: recipe, Profile: profile, Artifact: row,
		ArtifactPath: rowPath, Collection: collection, CollectionSHA: collectionSHA,
		CollectionPath: collectionPath, Output: rowBound, Now: s.Now}.Bind()
	if err != nil {
		s.say("hao-opencore: " + err.Error())
		s.say("hao-opencore: the recorded repairs do not bind to this BootKC; kc-binder binds it on its own")
		rowBound = ""
	} else {
		records["kernel-repair-binding.json"] = record
	}
	// The binder computes the repairs from this collection. It refuses unless they equal the recorded repairs bound
	// above or, when those were refused, unless IntelCommpage's compiled facts hold for this collection.
	boundPath := filepath.Join(workDir, "bound")
	record, mode, err := Binding{Stage: stage, Collection: collection, CollectionSHA: collectionSHA, Row: row, Profile: profile, Header: header,
		RowBound: rowBound, Out: boundPath, Now: s.Now}.Bind()
	if err != nil {
		return nil, fmt.Errorf("kc_bind: %w", err)
	}
	records["kc-binder.json"] = record
	s.say(fmt.Sprintf("kc_bind: %s (%s)", mode, boundPath))
	bound, err := os.OpenRoot(boundPath)
	if err != nil {
		return nil, err
	}
	defer bound.Close()
	config, err := s.ESP.ReadFile(Config)
	if err != nil {
		return nil, err
	}
	repaired, count, err := installRepairs(config, bound, collectionSHA)
	if err != nil {
		return nil, err
	}
	dyld, err := s.System.ReadFile("usr/lib/dyld")
	if err != nil {
		return nil, err
	}
	pattern, _ := hex.DecodeString(internalInstall)
	if !bytes.Contains(dyld, pattern) {
		// Without that dyld, an image without the ic_csr_internal boot argument would run 27's Metal in place of OCLP's.
		return nil, fmt.Errorf("hao-opencore: %s lacks the internalInstall edit (golden-gate-dyld-internal missing from the set): OCLP's Metal roots would not load without ic_csr_internal",
			filepath.Join(s.SystemPath, "usr/lib/dyld"))
	}
	// HaoExec's executable is the row's, stamped for this collection; then AMFI's patch and the boot settings. All of it
	// is made before the staging root changes.
	exe, err := runtime.ReadFile(path.Join("HaoExec.kext", haoExecBinary))
	if err != nil {
		return nil, err
	}
	stampFn := s.Stamp
	if stampFn == nil {
		stampFn = stampHaoExec
	}
	if stampFn == nil {
		return nil, fmt.Errorf("hao-opencore: Stamp callback is required")
	}
	stamped, stampLine, err := stampFn(collection, exe, filepath.Join(s.ESPPath, haoExec))
	if err != nil {
		return nil, err
	}
	withAMFI, policy, err := amfiDyld(collection, collectionSHA, repaired)
	if err != nil {
		return nil, err
	}
	final, err := BootSettings(withAMFI)
	if err != nil {
		return nil, err
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}

	if err := copyData(bound, commpageKext, stageOut, commpageKext); err != nil {
		return nil, err
	}
	if err := copyData(runtime, "HaoExec.kext", stageOut, haoExec); err != nil {
		return nil, err
	}
	if err := stageOut.MkdirAll(path.Join(haoExec, "Contents/MacOS"), 0o755); err != nil {
		return nil, err
	}
	if err := stageOut.WriteFile(path.Join(haoExec, haoExecBinary), stamped, 0o644); err != nil {
		return nil, err
	}
	s.say(stampLine)
	if err := stageOut.MkdirAll(path.Dir(Config), 0o755); err != nil {
		return nil, err
	}
	if err := replaceFile(stageOut, Config, final); err != nil {
		return nil, err
	}
	s.say(fmt.Sprintf("Installed %d recorded kernel repairs and IntelCommpage.kext; retained target OCLP settings", count))
	records["amfi-dyld.json"] = policy.Record
	s.say(policy.Line)
	return records, nil
}
