package cryptex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/cryptex/rebuild/client"
	"github.com/lythka/hao/producers/cryptex/seal/cachefix"
)

const (
	group       = "11111111-2222-3333-4444-555555555555"
	repoTop     = "../../.."
	sourceUUID  = "11111111-1111-1111-1111-111111111111"
	familyUUID  = "22222222-2222-2222-2222-222222222222"
	rootFile    = "usr/lib/libroot.dylib"
	keptFile    = "usr/lib/libkept.dylib"
	helper      = "usr/libexec/helper"
	safari      = "Applications/Safari.app/Contents/MacOS/Safari"
	versionText = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>ProductBuildVersion</key><string>26B131</string></dict></plist>`
)

// thin is a small Mach-O of one architecture.
func thin(cpu uint32, fill byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = fill
	}
	copy(b, "\xcf\xfa\xed\xfe")
	littleEndian.PutUint32(b[4:], cpu)
	littleEndian.PutUint32(b[8:], 3)
	return string(b)
}

// cacheFile is a small x86_64 cache file of its own (no Apple bytes): the header's tables, IMAGES at one address with an
// empty Mach-O header, the UUID FILL sixteen times, and a signature with 4 KiB pages.
func cacheFile(t *testing.T, fill byte, images ...string) []byte {
	t.Helper()
	const base, limit = 0x7ff800000000, 4 * 4096
	data := make([]byte, limit)
	copy(data, "dyld_v1  x86_64")
	littleEndian.PutUint32(data[16:], 0x200)
	littleEndian.PutUint32(data[20:], 1)
	littleEndian.PutUint32(data[0x138:], 0x240)
	littleEndian.PutUint32(data[0x13c:], 1)
	for _, at := range []int{0x200, 0x240} {
		littleEndian.PutUint64(data[at:], base)
		littleEndian.PutUint64(data[at+8:], limit)
	}
	copy(data[0x58:], bytes.Repeat([]byte{fill}, 16))
	littleEndian.PutUint32(data[0x1c0:], 0x400)
	littleEndian.PutUint32(data[0x1c4:], uint32(len(images)))
	names := 0x1000
	for i, path := range images {
		littleEndian.PutUint64(data[0x400+32*i:], base+0x2000)
		littleEndian.PutUint32(data[0x400+32*i+24:], uint32(names))
		copy(data[names:], path)
		names += len(path) + 1
	}
	littleEndian.PutUint32(data[0x2000:], 0xfeedfacf)
	littleEndian.PutUint32(data[0x2004:], 0x1000007)
	ident := "com.apple.dyld.cache.x86_64.release\x00"
	cd := make([]byte, 88+len(ident)+64)
	for i, v := range []uint32{0xFADE0C02, uint32(len(cd)), 0x20400, 0x2, uint32(len(cd)), 88, 2, 0, limit} {
		bigEndian.PutUint32(cd[4*i:], v)
	}
	cd[36], cd[37], cd[39] = 32, 2, 14
	copy(cd[88:], ident)
	sig := make([]byte, 20+len(cd))
	bigEndian.PutUint32(sig, 0xFADE0CC0)
	bigEndian.PutUint32(sig[4:], uint32(len(sig)))
	bigEndian.PutUint32(sig[8:], 1)
	bigEndian.PutUint32(sig[16:], 20)
	copy(sig[20:], cd)
	littleEndian.PutUint64(data[0x28:], limit)
	littleEndian.PutUint64(data[0x30:], uint64(len(sig)))
	path := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(path, append(data, sig...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cachefix.Resign(path, true); err != nil {
		t.Fatal(err)
	}
	return []byte(read(t, path))
}

// launcher is a thin x86_64 program signed with one CodeDirectory whose special slot -1 binds INFO (nil: nothing), as a
// hao launcher of a bundle's main program binds its Info.plist.
func launcher(info []byte) []byte {
	const at = 48 // the header and LC_CODE_SIGNATURE
	cd := make([]byte, 44+32)
	for i, v := range []uint32{0xfade0c02, uint32(len(cd)), 0x20400, 2, uint32(len(cd)), 0, 1} {
		bigEndian.PutUint32(cd[4*i:], v)
	}
	cd[36], cd[37], cd[39] = 32, 2, 12
	if info != nil {
		h := sha256.Sum256(info)
		copy(cd[44:], h[:])
	}
	sig := make([]byte, 20, 20+len(cd))
	for i, v := range []uint32{0xfade0cc0, uint32(20 + len(cd)), 1, 0, 20} {
		bigEndian.PutUint32(sig[4*i:], v)
	}
	mo := make([]byte, at)
	for i, v := range []uint32{0xfeedfacf, 0x1000007, 3, 2, 1, 16, 0, 0, 0x1d, 16, at, uint32(len(sig) + len(cd))} {
		littleEndian.PutUint32(mo[4*i:], v)
	}
	return append(append(mo, sig...), cd...)
}

// fixture is a target before the step, the two recipes' staged folders and the step for them.
type fixture struct {
	t       *testing.T
	s       *Step
	w       *world
	preboot string
	data    string
	current string
	work    string // private StageDir
	family  map[string]string
	source  []byte
	main    []byte
	builds  int
	// the OS cryptex's program with a launcher, before and after; the same for the App cryptex's
	guest, result, app, appResult []byte
}

// newFixture makes them. CACHE: the set has the cache recipe; without it RosettaOS's repaired cache is installed.
func newFixture(t *testing.T, w *world, cache bool) *fixture {
	t.Helper()
	base := t.TempDir()
	c := &fixture{t: t, w: w, source: cacheFile(t, 0x11, "/usr/lib/libsystem.dylib"), main: cacheFile(t, 0x22, "/"+rootFile, "/"+keptFile, "/usr/lib/dyld"),
		guest: []byte(thin(0x100000c, 7)), app: []byte(thin(0x100000c, 8))}
	stub, appStub := launcher([]byte("<plist/>")), launcher(nil)
	c.result = append(append([]byte(nil), c.guest...), stub...)
	c.appResult = append(append([]byte(nil), c.app...), appStub...)
	system, preboot, data, recipe, rebuild := filepath.Join(base, "system"), filepath.Join(base, "preboot"), filepath.Join(base, "data"), filepath.Join(base, "userspace"), filepath.Join(base, "cache")
	c.preboot = preboot
	c.data = data
	c.current = filepath.Join(preboot, group, "cryptex1/current")
	c.work = filepath.Join(base, "stage")
	const stubs = "System/Volumes/Preboot/Cryptexes/OS/"
	rows := pyjson.New().Set("builder", "builder_row").Set("catalog", "catalog_row")
	for _, role := range nativeRoles {
		rows.Set(role, role+"_row")
	}
	spec := fmt.Sprintf(`{"format": 1, "build": "26B131", "source_cache_uuid": %q, "cache_uuid": %q, "features": "fold-in", "space_bytes": 38000000000,
 "rows": %s, "files": {%q: %q}}`, sourceUUID, familyUUID, pyjson.Dumps(rows, -1, false), cachefix.Stem, sum(c.main))
	inventory := fmt.Sprintf(`{"format": 1, "build": "26B131", "install_space_bytes": 1000, "files": [
 {"view": "system", "path": "/%s", "sha256": %q, "size": 4}, {"view": "os", "path": "/%s", "sha256": %q, "size": %d},
 {"view": "os", "path": "/%s/%s", "sha256": %q, "size": %d}]}`, rootFile, sum([]byte("root")), helper, sum(c.result), len(c.result), dyldDir, cachefix.Stem, sum(c.source), len(c.source))
	for path, body := range map[string]string{
		filepath.Join(system, versionPlist):                                  versionText,
		filepath.Join(system, coreWiFi):                                      "tahoe",
		filepath.Join(system, rootFile):                                      "root",
		filepath.Join(system, keptFile):                                      "kept",
		filepath.Join(system, "usr/lib/dyld"):                                "dyld",
		filepath.Join(c.current, "os.dmg"):                                   "the earlier OS image",
		filepath.Join(c.current, "os.clone.dmg"):                             "the earlier OS image",
		filepath.Join(c.current, "app.dmg"):                                  "the earlier App image",
		filepath.Join(recipe, "inputs/golden_gate_userspace/userspace.json"): `{"unit": "u", "build": "26B131", "components": {"os": {"size": 1}}}`,
		filepath.Join(recipe, "prespecialization.json"):               `{"cache_uuid": "` + strings.Repeat("AB", 16) + `", "overridden": [], "descriptor_slots_dropped": {"a": 2}, "blocked": {"apple_entries": 0}, "files": {}}`,
		filepath.Join(recipe, "inputs/hao_runtime/embed/manifest.json"): fmt.Sprintf(`{"files": [{"path": "%s", "stub": "stubs/helper.stub", "source_sha256": %q,
 "result_sha256": %q, "bound": [{"slot": -1, "file": "%susr/libexec/Info.plist", "sha256": %q}]},
 {"path": "System/Applications/Other.app/Contents/MacOS/Other", "stub": "stubs/helper.stub"},
 {"path": "System/Volumes/Preboot/Cryptexes/App/%s", "stub": "stubs/safari.stub", "source_sha256": %q, "result_sha256": %q}]}`,
			stubs+helper, sum(c.guest), sum(c.result), stubs, sum([]byte("<plist/>")), safari, sum(c.app), sum(c.appResult)),
		filepath.Join(recipe, "inputs/hao_runtime/embed/stubs/helper.stub"):     string(stub),
		filepath.Join(recipe, "inputs/hao_runtime/embed/stubs/safari.stub"):     string(appStub),
		filepath.Join(rebuild, "build/cache/config.json"):                       spec,
		filepath.Join(rebuild, "build/cache/inputs.json"):                       inventory,
		filepath.Join(rebuild, "build/cache/builder_row.pin"):                   "# the builder\n" + sum([]byte("builder")) + " store/builder.tar.gz\n",
		filepath.Join(rebuild, "build/cache/catalog_row.pin"):                   sum([]byte("catalog")) + " store/catalog.bin\n",
		filepath.Join(rebuild, "inputs/builder_row"):                            "builder",
		filepath.Join(rebuild, "inputs/catalog_row"):                            "catalog",
		filepath.Join(rebuild, "build/cache/selection.json"):                    `{"providers": {}}`,
		filepath.Join(rebuild, "build/fold/providers.txt"):                      "# reviewed\nR " + rootFile + "\nC usr/lib/libcompanion.dylib\nN usr/lib/libkept*\n",
		filepath.Join(data, "private/var/db/hao/.keep"):                         "",
		filepath.Join(base, "driverkit/payload/driverkit-cache", cachefix.Stem): "driverkit",
		filepath.Join(base, "driverkit/manifest.json"): fmt.Sprintf(`{"entries": [{"role": "driverkit-cache", "path": %q, "kind": "file", "uid": %d, "gid": %d,
 "mode": "755", "flags": "0", "mtime_ns": null, "xattrs": {}, "sha256": %q}], "replacement_policy": "replace-maximal-declared-roots",
 "required_driverkit_families": [%[1]q]}`, cachefix.Stem, os.Getuid(), os.Getgid(), sum([]byte("driverkit"))),
	} {
		put(t, path, body)
	}
	for _, role := range nativeRoles {
		put(t, filepath.Join(rebuild, "inputs", role+"_row"), "asset-"+role)
		put(t, filepath.Join(rebuild, "build/cache", role+"_row.pin"), sum([]byte("asset-"+role))+" store/"+role+"\n")
	}
	payload := filepath.Join(recipe, "inputs/golden_gate_userspace")
	w.image(filepath.Join(payload, "os.dmg"), map[string]string{
		dyldDir + "/dyld_shared_cache_arm64e": "arm",
		"usr/bin/tool":                        thin(0x100000c, 1),
		"usr/bin/script":                      "#!/bin/sh\n",
		"usr/lib/link":                        "->tool",
		helper:                                string(c.guest),
		"usr/libexec/Info.plist":              "<plist/>",
	})
	w.image(filepath.Join(payload, "rosetta.dmg"), map[string]string{
		dyldDir + "/" + cachefix.Stem: string(c.source),
		"usr/bin/tool":                thin(0x1000007, 2),
		"usr/bin/script":              "#!/bin/sh\nother\n",
		"usr/libexec/intel":           "only in RosettaOS",
		".hidden":                     "not copied",
	})
	w.image(filepath.Join(payload, "app.dmg"), map[string]string{safari: string(c.app)})
	c.family = map[string]string{
		cachefix.Stem: string(c.main),
		sidecar:       "guest metadata",
		"build.json":  `{"system": "/views/system", "revision": 57, "git_commit": null, "git_dirty": null, "build": "26B131"}`,
		"provider-provenance.json": fmt.Sprintf(`{"schema": 1, "provider_sources": {"libroot": {"origin": "system", "path": "/views/system/%s", "install_path": "/%s", "sha256": %q}}}`,
			rootFile, rootFile, sum([]byte("root"))),
		"retired-roots.txt": "# folded in\n/" + rootFile + "\n",
	}
	c.s = &Step{Tools: w.tools(), System: system,
		Group: group, Recipe: recipe, DriverKit: filepath.Join(base, "driverkit"), Temp: filepath.Join(base, "temp"),
		Target: cachefix.Target{Model: "MacBookPro9,2", Data: []byte(`{"model_gates": {"renamed": "NacBookPro9,2"}}`)},
		now:    func() time.Time { return time.Unix(1_800_000_000, 0) }, euid: func() int { return 0 }, machine: "arm64",
		EmbedLaunchers: func(_ context.Context, payloadDir, cryptexName, mountDir string) (int, int, error) {
			raw, err := os.ReadFile(filepath.Join(payloadDir, "embed/manifest.json"))
			if err != nil {
				return 0, 0, err
			}
			var m struct {
				Files []struct {
					Path         string `json:"path"`
					SourceSHA256 string `json:"source_sha256"`
				} `json:"files"`
			}
			if err := json.Unmarshal(raw, &m); err != nil {
				return 0, 0, err
			}
			prefix := "System/Volumes/Preboot/Cryptexes/" + cryptexName + "/"
			embedded := 0
			for _, f := range m.Files {
				rel, ok := strings.CutPrefix(f.Path, prefix)
				if !ok {
					continue
				}
				target := filepath.Join(mountDir, rel)
				got, err := os.ReadFile(target)
				if err != nil {
					return 0, 0, err
				}
				if sum(got) != f.SourceSHA256 {
					return 0, 0, fmt.Errorf("%s cryptex: 1 of 1 hao stubs not embedded: %s (source hash differs)", cryptexName, f.Path)
				}
				var out []byte
				if cryptexName == "App" {
					out = c.appResult
				} else {
					out = c.result
				}
				if err := os.WriteFile(target, out, 0o755); err != nil {
					return 0, 0, err
				}
				embedded++
			}
			return embedded, 0, nil
		},
		InstallDriverKit: func(_ context.Context, _ *work.Report, artifactDir string, targetRoot *os.Root) error {
			raw, err := os.ReadFile(filepath.Join(artifactDir, "manifest.json"))
			if err != nil {
				return err
			}
			var m struct {
				Entries []struct {
					Role   string `json:"role"`
					Path   string `json:"path"`
					SHA256 string `json:"sha256"`
				} `json:"entries"`
			}
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			for _, e := range m.Entries {
				if e.Role != "driverkit-cache" {
					continue
				}
				data, err := os.ReadFile(filepath.Join(artifactDir, "payload", e.Role, e.Path))
				if err != nil {
					return err
				}
				if sum(data) != e.SHA256 {
					return errors.New("donor file differs from manifest")
				}
				if err := os.WriteFile(filepath.Join(targetRoot.Name(), e.Path), data, 0o755); err != nil {
					return err
				}
			}
			return nil
		},
		free:    func(string) (int64, error) { return 1 << 50, nil },
		repairs: func(_ context.Context, dyld, arm64e string, counts *pyjson.Object) error {
			if !exists(filepath.Join(dyld, cachefix.Stem)) || !exists(filepath.Join(arm64e, "dyld_shared_cache_arm64e")) || exists(filepath.Join(dyld, "dyld_shared_cache_arm64e")) {
				return errors.New("the repairs did not get a private x86_64 family and Apple's arm64e one")
			}
			counts.Set("resigned_4k", []any{cachefix.Stem})
			return nil
		},
		rebuilds: func(_ context.Context, req cacherebuild.NativeRequest, out string) error {
			n := len(w.log)
			w.log = append(w.log, "start the rebuild")
			if n == w.fail {
				return errors.New("the rebuild failed for the test")
			}
			// the worker's OS view is the working folder: the repaired family and the programs with their launchers
			if read(t, filepath.Join(req.OS, helper)) != string(c.result) || !bytes.Equal([]byte(read(t, filepath.Join(req.OS, dyldDir, cachefix.Stem))), c.source) {
				return errors.New("the rebuild's OS view lacks its files")
			}
			if req.GeneratorSHA256 != sum([]byte("asset-generator")) || req.Selection != filepath.Join(rebuild, "build/cache/selection.json") {
				return errors.New("the request does not name the pinned helpers")
			}
			c.builds++
			put(t, filepath.Join(req.Scratch, "left"), "left by the worker")
			for name, body := range c.family {
				put(t, filepath.Join(out, name), body)
			}
			return nil
		}}
	if cache {
		c.s.Cache = rebuild
	}
	if err := os.MkdirAll(c.s.Temp, 0o755); err != nil {
		t.Fatal(err)
	}
	return c
}

// prepare runs pure PrepareToStage against a read-only Rosetta mount, verifies the System was
// untouched by the producer, then simulates disk/image applying staged outputs onto System/Preboot.
func (c *fixture) prepare() error {
	ctx := context.Background()
	var v views
	mounts, err := c.s.mountFolder(&v)
	if err != nil {
		return err
	}
	rosetta, err := c.s.view(ctx, &v, filepath.Join(c.s.Recipe, "inputs/golden_gate_userspace/rosetta.dmg"), mounts, "rosetta", false)
	if err != nil {
		_ = v.close()
		return err
	}
	prepStage := c.t.TempDir()
	plan, err := PrepareToStage(ctx, c.s.System, rosetta, c.s.Recipe, c.s.Group, prepStage)
	err = errors.Join(err, v.close())
	if err != nil {
		return err
	}
	if exists(filepath.Join(c.s.System, recordPath)) {
		return errors.New("pure PrepareToStage mutated System directly")
	}
	for _, rel := range plan.PrebootVersionTargets {
		dst := filepath.Join(c.preboot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		b, err := os.ReadFile(filepath.Join(c.s.System, versionPlist))
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			return err
		}
	}
	rec, err := os.ReadFile(filepath.Join(prepStage, filepath.FromSlash(recordPath)))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(c.s.System, recordPath)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.s.System, recordPath), rec, 0o644)
}

// apply runs pure ApplyToStage into private c.work, verifies System/Preboot/Data were untouched
// during producer execution, then simulates disk/image placing the staged outputs.
func (c *fixture) apply() error {
	ctx := context.Background()
	_ = os.RemoveAll(c.work)
	if err := os.MkdirAll(c.work, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(c.work)
	beforeRec, _ := os.ReadFile(filepath.Join(c.s.System, recordPath))
	plan, sysDelta, _, err := c.s.ApplyToStage(ctx, nil, c.work)
	if err != nil {
		return err
	}
	// Mechanical purity check: System record and Preboot images must be untouched before disk/image runs,
	// and _work scratch must be cleaned up leaving only declared staged outputs.
	if afterRec, _ := os.ReadFile(filepath.Join(c.s.System, recordPath)); !bytes.Equal(beforeRec, afterRec) {
		return errors.New("pure ApplyToStage mutated System record directly")
	}
	if exists(filepath.Join(c.work, "_work")) {
		return errors.New("pure ApplyToStage left _work scratch in StageDir")
	}
	for name, want := range map[string]string{"os.dmg": "the earlier OS image", "os.clone.dmg": "the earlier OS image", "app.dmg": "the earlier App image"} {
		if got := read(c.t, filepath.Join(c.current, name)); got != want {
			return fmt.Errorf("pure ApplyToStage replaced Preboot %s directly", name)
		}
	}
	if !exists(filepath.Join(c.s.System, rootFile)) || exists(filepath.Join(c.s.System, foldRecord)) {
		return errors.New("pure ApplyToStage mutated System files directly")
	}
	// Simulate disk/image applying CryptexSealPlan + Delta onto Preboot, System, and Data.
	osData, err := os.ReadFile(filepath.Join(c.work, filepath.FromSlash(plan.OSImageStage)))
	if err != nil {
		return err
	}
	appData, err := os.ReadFile(filepath.Join(c.work, filepath.FromSlash(plan.AppImageStage)))
	if err != nil {
		return err
	}
	for name, body := range map[string][]byte{"os.dmg": osData, "os.clone.dmg": osData, "app.dmg": appData} {
		if err := os.WriteFile(filepath.Join(c.current, name), body, 0o600); err != nil {
			return err
		}
	}
	linkDir := filepath.Join(c.preboot, "Cryptexes/Rosetta/System/Library")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(linkDir, "dyld"))
	if err := os.Symlink("../../../OS/System/Library/dyld", filepath.Join(linkDir, "dyld")); err != nil {
		return err
	}
	for _, e := range sysDelta.Entries {
		dst := filepath.Join(c.s.System, filepath.FromSlash(e.Path))
		if e.Verb == delta.VerbRemoved {
			if err := os.Remove(dst); err != nil {
				return err
			}
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.work, filepath.FromSlash(e.Path)))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
	}
	for _, rel := range plan.DataWrites {
		raw, err := os.ReadFile(filepath.Join(c.work, "data", filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		dst := filepath.Join(c.data, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// run does the step as the assembler does: the first part at its own turn, then the images.
func (c *fixture) run() error {
	if err := c.prepare(); err != nil {
		return err
	}
	return c.apply()
}

func count(log []string, prefix string) (n int) {
	for _, line := range log {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

// unchanged says what of the target a stop before the images are placed has to leave as it was.
func (c *fixture) unchanged(t *testing.T, when string) {
	t.Helper()
	for name, want := range map[string]string{"os.dmg": "the earlier OS image", "os.clone.dmg": "the earlier OS image", "app.dmg": "the earlier App image"} {
		if got := read(t, filepath.Join(c.current, name)); got != want {
			t.Errorf("%s: %s was replaced before the new images were complete", when, name)
		}
	}
	for _, name := range []string{".golden-gate-os.dmg", ".golden-gate-app.dmg", ".hao-install-clone.dmg"} {
		if exists(filepath.Join(c.current, name)) {
			t.Errorf("%s: %s was left on Preboot", when, name)
		}
	}
	if left, _ := os.ReadDir(c.work); len(left) > 1 || len(left) == 1 && !strings.HasSuffix(left[0].Name(), "build.log") {
		t.Errorf("%s: the workspace keeps more than the rebuild's log: %v", when, left)
	}
	if !exists(filepath.Join(c.s.System, rootFile)) || exists(filepath.Join(c.s.System, foldRecord)) ||
		strings.Contains(read(t, filepath.Join(c.s.System, recordPath)), `"cryptex"`) {
		t.Errorf("%s: the System was changed", when)
	}
}

func TestOneImageWithRosettasRepairedCache(t *testing.T) {
	w := newWorld(t)
	c := newFixture(t, w, false)
	if err := c.run(); err != nil {
		t.Fatal(err, "\n", strings.Join(w.log, "\n"))
	}
	// each image is made, filled and sealed once
	if made, sealed := count(w.log, "newfs_apfs "), count(w.log, "apfs_prepare_cryptex "); made != 2 || sealed != 2 || c.builds != 0 {
		t.Fatalf("%d images made, %d seals, %d rebuilds", made, sealed, c.builds)
	}
	osVolume := w.volume(filepath.Join(c.current, "os.dmg"))
	for rel, want := range map[string]string{
		dyldDir + "/dyld_shared_cache_arm64e": "arm",
		dyldDir + "/" + cachefix.Stem:         string(c.source),
		"usr/bin/script":                      "#!/bin/sh\n", // not a Mach-O: the cryptex's own stays
		"usr/libexec/intel":                   "only in RosettaOS",
		helper:                                string(c.result),
		driverKitDir + "/" + cachefix.Stem:    "driverkit",
	} {
		if got := read(t, filepath.Join(osVolume, rel)); got != want {
			t.Errorf("%s: %q", rel, got)
		}
	}
	if tool := read(t, filepath.Join(osVolume, "usr/bin/tool")); len(tool) != 2*16384+64 || !strings.HasPrefix(tool, "\xca\xfe\xba\xbe") {
		t.Errorf("the program both have is not universal: %d bytes", len(tool))
	}
	if link, err := os.Readlink(filepath.Join(osVolume, "usr/lib/link")); err != nil || link != "tool" {
		t.Error("the link was not copied as a link", link, err)
	}
	if exists(filepath.Join(osVolume, ".hidden")) || exists(filepath.Join(osVolume, dyldDir, sidecar)) {
		t.Error("a file that is not the cryptex's was copied")
	}
	if !w.sealed[filepath.Join(c.work, "preboot/os.dmg")] || read(t, filepath.Join(c.current, "os.clone.dmg")) != read(t, filepath.Join(c.current, "os.dmg")) {
		t.Error("the OS image is not sealed, or the clone is not the new OS image")
	}
	appVolume := w.volume(filepath.Join(c.current, "app.dmg"))
	if read(t, filepath.Join(appVolume, safari)) != string(c.appResult) {
		t.Error("the App image lacks its files")
	}
	if link, _ := os.Readlink(filepath.Join(c.preboot, "Cryptexes/Rosetta/System/Library/dyld")); link != "../../../OS/System/Library/dyld" {
		t.Error("no Rosetta cache alias", link)
	}
	for _, rel := range []string{versionPlist, "boot/" + versionPlist, "cryptex1/current/SystemVersion.plist"} {
		if read(t, filepath.Join(c.preboot, group, rel)) != versionText {
			t.Error("no SystemVersion.plist at", rel)
		}
	}
	if entries, _ := os.ReadDir(c.s.Temp); len(entries) != 0 || exists(c.work) || len(w.attached) != 0 || exists(filepath.Join(c.s.System, foldRecord)) {
		t.Error("something was left behind", entries, w.attached)
	}
	// the record: the row's own fields first and in their order, then the step's, the cryptex where the Python step has it
	v, err := pyjson.Decode([]byte(read(t, filepath.Join(c.s.System, recordPath))))
	if err != nil {
		t.Fatal(err)
	}
	o := v.(*pyjson.Object)
	if got := strings.Join(o.Keys(), " "); got != "unit build components installation_order disabled_jobs corewifi prespecialization cryptex boot_metadata validation" {
		t.Error("record keys:", got)
	}
	k := o.Obj("cryptex")
	if got := strings.Join(k.Keys(), " "); got != "resigned_4k hao_stubs added_subtrees universal_files driverkit_x86_64 cache_architectures image_size seal container rosetta_cache_alias app" {
		t.Error("cryptex keys:", got)
	}
	// RosettaOS's cache file counts as added, as when the merge copied it
	if got := string(pyjson.Dumps(k, -1, false)); !strings.Contains(got, `"added_subtrees": 2, "universal_files": 1,`) || !strings.Contains(got, `"cache_architectures": ["arm64e", "x86_64"]`) ||
		!strings.Contains(got, `"seal": "Root hash: 1234"`) || strings.Contains(got, "built") || !strings.HasPrefix(o.Str("corewifi"), "Tahoe CoreWiFi") ||
		string(pyjson.Dumps(o.Get("prespecialization"), -1, false)) != `{"overridden": 0, "descriptor_slots_dropped": 2, "blocked": {"apple_entries": 0}, "ignored_without_swift": [], "gone_null_slots": []}` {
		t.Error("record:", got, string(pyjson.Dumps(o.Get("prespecialization"), -1, false)))
	}
	// one launcher in each cryptex, each said in the log as the recipe's Python printed it
	stubs := func(o *pyjson.Object) string { return string(pyjson.Dumps(o.Get("hao_stubs"), -1, false)) }
	if stubs(k) != `{"embedded": 1, "already": 0}` || stubs(k.Obj("app")) != `{"embedded": 1, "already": 0}` ||
		count(w.log, "say OS cryptex: embedded 1 hao stubs (0 already)") != 1 || count(w.log, "say App cryptex: embedded 1 hao stubs (0 already)") != 1 {
		t.Error("the launchers' record or log:", stubs(k), stubs(k.Obj("app")), strings.Join(w.log, "\n"))
	}
}

func TestOneImageWithTheRebuiltCache(t *testing.T) {
	w := newWorld(t)
	c := newFixture(t, w, true)
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
	// the first part, at its own turn, makes no image and leaves the record for the second
	if count(w.log, "newfs_apfs ") != 0 || strings.Contains(read(t, filepath.Join(c.s.System, recordPath)), `"cryptex"`) {
		t.Fatal("the first part built something")
	}
	c.unchanged(t, "after the first part")
	if err := c.apply(); err != nil {
		t.Fatal(err, "\n", strings.Join(w.log, "\n"))
	}
	if made, sealed := count(w.log, "newfs_apfs "), count(w.log, "apfs_prepare_cryptex "); made != 2 || sealed != 2 || c.builds != 1 {
		t.Fatalf("%d images made, %d seals, %d rebuilds", made, sealed, c.builds)
	}
	osVolume := w.volume(filepath.Join(c.current, "os.dmg"))
	for rel, want := range map[string]string{
		dyldDir + "/" + cachefix.Stem:         string(c.main), // the rebuilt family, never RosettaOS's
		dyldDir + "/" + sidecar:               "guest metadata",
		dyldDir + "/dyld_shared_cache_arm64e": "arm",
		helper:                                string(c.result),
		"usr/libexec/intel":                   "only in RosettaOS",
	} {
		if got := read(t, filepath.Join(osVolume, rel)); got != want {
			t.Errorf("%s differs", rel)
		}
	}
	if st, _ := os.Stat(filepath.Join(osVolume, dyldDir, sidecar)); st.Mode().Perm()&0o111 != 0 {
		t.Error("the guest metadata is executable")
	}
	if exists(filepath.Join(c.s.System, rootFile)) || !exists(filepath.Join(c.s.System, keptFile)) || exists(c.work) || len(w.attached) != 0 {
		t.Error("the provider was not retired, or something was left behind")
	}
	record := read(t, filepath.Join(c.s.System, foldRecord))
	v, err := pyjson.Decode([]byte(record))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(v.(*pyjson.Object).Keys(), " "); got != "artifact generator_revision generator_commit generator_dirty providers installed swift_references_x86_64 images image_size seal left_on_disk_not_loaded seconds" {
		t.Error("fold record keys:", got)
	}
	for _, want := range []string{`"artifact": "family"`, `"generator_revision": 57`, `"usr/lib/libroot.dylib": "` + sum([]byte("root")), `"hao-cache-provider"`, `"images": 3`, `"/usr/lib/libkept.dylib"`} {
		if !strings.Contains(record, want) {
			t.Errorf("the fold's record lacks %s:\n%s", want, record)
		}
	}
	manifest := read(t, filepath.Join(c.data, "private/var/db/hao/manifests/shared-cache-family.json"))
	if !strings.Contains(manifest, `"System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld/dyld_shared_cache_x86_64": {`) || !strings.Contains(manifest, sum(c.main)) {
		t.Error("the list of the installed family:", manifest)
	}
	if !strings.Contains(read(t, filepath.Join(c.s.System, recordPath)), `"cryptex": {`) {
		t.Error("the userspace record has no cryptex")
	}
}

// A stop at any command, in either form, leaves the target as it was until both images are complete: Preboot's own
// images, every file of the System, no record, nothing in the workspace but the rebuild's log, nothing attached.
func TestStopsLeaveTheTarget(t *testing.T) {
	for _, cache := range []bool{false, true} {
		w := newWorld(t)
		c := newFixture(t, w, cache)
		if err := c.prepare(); err != nil {
			t.Fatal(err)
		}
		first := len(w.log)
		if err := c.apply(); err != nil {
			t.Fatal(err)
		}
		commands, parts := w.log, map[string]int{}
		for i := first; i < len(commands); i++ {
			if strings.HasPrefix(commands[i], "say ") {
				continue
			}
			w := newWorld(t)
			c := newFixture(t, w, cache)
			if err := c.prepare(); err != nil {
				t.Fatal(err)
			}
			w.fail = i
			stage := t.TempDir()
			_, _, _, err := c.s.ApplyToStage(context.Background(), nil, stage)
			when := fmt.Sprintf("cache %v, command %d (%s)", cache, i, commands[i])
			var stop *work.Stop
			if !errors.As(err, &stop) || stop.Left == "" || len(stop.Do) == 0 {
				t.Fatalf("%s: the failure is no stop with a state: %v", when, err)
			}
			detach := strings.HasPrefix(commands[i], "hdiutil detach")
			if (len(w.attached) != 0 || len(must(os.ReadDir(c.s.Temp))) != 0) && !detach {
				t.Errorf("%s: images or mount points were left: %v", when, w.attached)
			}
			if !detach {
				c.unchanged(t, when)
			}
			parts[strings.Fields(commands[i])[0]]++
		}
		t.Logf("cache %v: %d commands, each failed once; target always unchanged; by tool: %v", cache, len(commands)-first, parts)
	}
}

func must[T any](v T, _ error) T { return v }

// A program that is not the one the payload's launcher was made for, or a DriverKit file that is not the donor's, stops
// the step before anything is placed.
func TestLaunchersAndDriverKitAreChecked(t *testing.T) {
	for _, k := range []struct{ name, why, file, body string }{
		{"a program of another build", "OS cryptex: 1 of 1 hao stubs not embedded: System/Volumes/Preboot/Cryptexes/OS/" + helper + " (source hash differs)", helper, "another"},
		{"a DriverKit file of another donor", "donor file differs from manifest", "", "another"},
	} {
		t.Run(k.name, func(t *testing.T) {
			w := newWorld(t)
			c := newFixture(t, w, false)
			if k.file != "" {
				put(t, filepath.Join(w.volume(filepath.Join(c.s.Recipe, "inputs/golden_gate_userspace/os.dmg")), k.file), k.body)
			} else {
				put(t, filepath.Join(c.s.DriverKit, "payload/driverkit-cache", cachefix.Stem), k.body)
			}
			var stop *work.Stop
			if err := c.run(); !errors.As(err, &stop) || !strings.Contains(stop.Why, k.why) {
				t.Fatalf("got %v, want a stop with %q", err, k.why)
			}
			c.unchanged(t, k.name)
		})
	}
}

func TestRefusals(t *testing.T) {
	check := func(name string, code int, text string, change func(c *fixture)) {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			c := newFixture(t, w, true)
			if err := c.prepare(); err != nil {
				t.Fatal(err)
			}
			change(c)
			_, _, _, err := c.s.ApplyToStage(context.Background(), nil, t.TempDir())
			var h *Halt
			var refused *cachefix.Refused
			if code == 0 && (!errors.As(err, &refused) || !strings.Contains(refused.Text, text)) || code != 0 && (!errors.As(err, &h) || h.Code != code || !strings.Contains(h.Text, text)) {
				t.Fatalf("%v", err)
			}
			c.unchanged(t, name)
			if len(w.attached) != 0 {
				t.Error("images left attached")
			}
		})
	}
	rewrite := func(c *fixture, rel, old, new string) {
		path := filepath.Join(c.s.Cache, rel)
		os.WriteFile(path, []byte(strings.Replace(read(t, path), old, new, 1)), 0o644)
	}
	check("not root", 5, "runs as root", func(c *fixture) { c.s.euid = func() int { return 501 } })
	check("another group", 5, "invalid target volume group", func(c *fixture) { c.s.Group = ".." })
	check("an inventory of another build", 4, "belongs to another build", func(c *fixture) { rewrite(c, "build/cache/inputs.json", `"build": "26B131"`, `"build": "26A428"`) })
	check("no space budget", 4, "invalid cache installation space budget", func(c *fixture) {
		rewrite(c, "build/cache/inputs.json", `"install_space_bytes": 1000`, `"install_space_bytes": 0`)
	})
	check("a source file that differs", 4, "cache source differs from the verified build: /"+rootFile, func(c *fixture) {
		os.WriteFile(filepath.Join(c.s.System, rootFile), []byte("r00t"), 0o644)
	})
	check("a program without the pinned launcher", 4, "cache source differs from the verified build: /"+helper, func(c *fixture) {
		rewrite(c, "build/cache/inputs.json", sum(c.result), sum(c.guest))
	})
	check("a source path that leaves the view", 4, "invalid cache source inventory", func(c *fixture) { rewrite(c, "build/cache/inputs.json", `"/`+helper+`"`, `"/usr/../x"`) })
	check("another System build", 5, "needs macOS build 26B131, found 26A428", func(c *fixture) {
		os.WriteFile(filepath.Join(c.s.System, versionPlist), []byte(strings.Replace(versionText, "26B131", "26A428", 1)), 0o644)
	})
	check("another source cache", 4, "source cache UUID differs", func(c *fixture) {
		rewrite(c, "build/cache/config.json", sourceUUID, "33333333-3333-3333-3333-333333333333")
	})
	check("a builder that is not the pinned one", 4, "cache rebuild asset hash differs: builder", func(c *fixture) {
		os.WriteFile(filepath.Join(c.s.Cache, "inputs/builder_row"), []byte("another"), 0o644)
	})
	check("a helper that is not the pinned one", 4, "cache rebuild asset hash differs: generator", func(c *fixture) {
		os.WriteFile(filepath.Join(c.s.Cache, "inputs/generator_row"), []byte("another"), 0o644)
	})
	check("no provider selection", 4, "missing cache rebuild provider selection", func(c *fixture) {
		os.Remove(filepath.Join(c.s.Cache, "build/cache/selection.json"))
	})
	check("no space for the build", 3, "not enough space to rebuild the cache", func(c *fixture) { c.s.free = func(string) (int64, error) { return 1 << 30, nil } })
	check("no space for the image", 3, "needs 40 GB free", func(c *fixture) {
		c.s.free = func(string) (int64, error) {
			if c.builds == 0 {
				return 1 << 50, nil
			}
			return 10, nil
		}
	})
	check("a family with another file list", 4, "rebuilt cache file list differs", func(c *fixture) { c.family[cachefix.Stem+".01"] = "more" })
	check("a family with another UUID", 4, "rebuilt cache UUID differs", func(c *fixture) { c.family[cachefix.Stem] = string(c.source) })
	// found while the file is copied into the image: the image is removed, nothing was placed
	check("a family that is not the pinned one", 4, "rebuilt cache SHA256 differs: "+cachefix.Stem, func(c *fixture) { c.family[cachefix.Stem] += "x" })
	// the fold's own refusals, in the recipe's words
	check("a root nobody reviewed", 0, "retired roots differ from src/providers.txt (not reviewed: ['usr/lib/libother.dylib']; required but not folded in: none)", func(c *fixture) {
		c.family["retired-roots.txt"] += "usr/lib/libother.dylib\n"
	})
	check("a required provider that is not folded in", 0, "required but not folded in: ['usr/lib/libroot.dylib']", func(c *fixture) { c.family["retired-roots.txt"] = "" })
	check("a provider with other bytes", 0, "1 provider(s) differ from the artifact (rebuild it from this image): usr/lib/libroot.dylib: ", func(c *fixture) {
		c.family["provider-provenance.json"] = strings.Replace(c.family["provider-provenance.json"], sum([]byte("root")), sum([]byte("other")), 1)
	})
	check("a cache image that would still load from the disk", 0, "1 cache image(s) still on disk, dyld would load them: ['/usr/lib/libkept.dylib']", func(c *fixture) {
		os.WriteFile(filepath.Join(c.s.Cache, "build/fold/providers.txt"), []byte("R "+rootFile+"\n"), 0o644)
	})

	// the images without the first part: refused before anything is made
	c := newFixture(t, newWorld(t), false)
	if _, _, _, err := c.s.ApplyToStage(context.Background(), nil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "first part") {
		t.Fatal(err)
	}
}

// A developer build's store: nothing staged, the family is built and offered; staged, it is used where it is and
// checked like one built here; one that is no family is passed over.
func TestDeveloperFamilyStore(t *testing.T) {
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(want int, outcome string, change func(c *fixture)) *fixture {
		t.Helper()
		c := newFixture(t, newWorld(t), true)
		c.s.Families = store
		if change != nil {
			change(c)
		}
		err := c.run()
		if result := read(t, filepath.Join(store, "result.json")); c.builds != want || !strings.Contains(result, `"outcome": "`+outcome+`"`) {
			t.Fatal(c.builds, err, result)
		}
		return c
	}
	c := run(1, "stored", nil)
	offered, _ := filepath.Glob(filepath.Join(store, "out/*/entry.json"))
	if len(offered) != 1 || !strings.Contains(read(t, offered[0]), `"sha256": "`+sum(c.main)) {
		t.Fatal(offered)
	}
	key := filepath.Base(filepath.Dir(offered[0]))
	if err := os.Rename(filepath.Join(store, "out", key), filepath.Join(store, "in", key)); err != nil {
		t.Fatal(err)
	}
	c = run(0, "hit", nil)
	if got := read(t, filepath.Join(c.w.volume(filepath.Join(c.current, "os.dmg")), dyldDir, cachefix.Stem)); got != string(c.main) {
		t.Fatal("the staged family is not in the image")
	}
	// a staged cache file with other bytes is found while it is copied: refused, nothing placed
	os.WriteFile(filepath.Join(store, "in", key, cachefix.Stem), append(bytes.Clone(c.main), 0), 0o644)
	if c = run(0, "hit", nil); exists(filepath.Join(c.s.System, foldRecord)) || read(t, filepath.Join(c.current, "os.dmg")) != "the earlier OS image" {
		t.Fatal("a staged family with another sha256 was installed")
	}
	os.WriteFile(filepath.Join(store, "in", key, cachefix.Stem), c.main, 0o644)
	// a staged file the release does not pin, with other bytes than its entry: passed over, the family is built
	os.WriteFile(filepath.Join(store, "in", key, sidecar), []byte("x"), 0o644)
	if c = run(1, "stored", nil); !exists(filepath.Join(c.s.System, foldRecord)) {
		t.Fatal("the family was not built and installed")
	}
	if len(key) != 24 {
		t.Fatalf("expected 24-hex store key, got %q", key)
	}
}

// The worker itself, a script that speaks the worker protocol: its request, the family it writes, the image.
func TestOneImageWithNativeCacheWorker(t *testing.T) {
	w := newWorld(t)
	c := newFixture(t, w, true)
	c.s.rebuilds, c.s.Threads = nil, 2
	stage := t.TempDir()
	var files []string
	for name, body := range c.family {
		put(t, filepath.Join(stage, name), body)
		files = append(files, fmt.Sprintf(`{"path":%q,"size":%d,"sha256":%q}`, name, len(body), sum([]byte(body))))
	}
	request := filepath.Join(t.TempDir(), "request.json")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
read -r req
printf '%%s\n' "$req" > %q
out=$(printf '%%s' "$req" | sed -n 's/.*"out":"\([^"]*\)".*/\1/p')
printf '{"hao":1,"worker":"cache-rebuild","build":"test"}\n' >&3
printf '{"plan":[{"id":"read-cache","unit":"bytes","weight":1},{"id":"verify","unit":"bytes","weight":1}]}\n' >&3
printf '{"at":"read-cache","done":0,"total":1}\n' >&3
cp %q/* "$out/"
printf '{"at":"read-cache","done":1}\n' >&3
printf '{"at":"verify","done":1,"total":1}\n' >&3
printf '{"result":{"files":[%s],"counts":{}}}\n' >&3
`, request, stage, strings.Join(files, ","))
	worker := filepath.Join(c.s.Cache, "inputs/worker_row")
	put(t, worker, script)
	if err := os.Chmod(worker, 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(c.s.Cache, "build/cache/worker_row.pin"), sum([]byte(script))+" store/worker\n")
	if err := c.run(); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(w.log, "\n"))
	}
	got := read(t, request)
	for _, want := range []string{`"operation":"rebuild"`, `"threads":2`, `"generator-sha256":"` + sum([]byte("asset-generator")), `"selection":"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the request lacks %s:\n%s", want, got)
		}
	}
	if read(t, filepath.Join(w.volume(filepath.Join(c.current, "os.dmg")), dyldDir, cachefix.Stem)) != string(c.main) || exists(filepath.Join(c.s.System, rootFile)) {
		t.Error("the worker's family is not installed, or its provider was not retired")
	}
}

func TestLoadArtifactAcceptsSymlinkedSystemAndRejectsEscape(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realSys := filepath.Join(base, "real-store", "mnt", "system")
	if err := os.MkdirAll(filepath.Join(realSys, "System/Library"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkStore := filepath.Join(base, "checkout", "store")
	if err := os.MkdirAll(filepath.Dir(linkStore), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real-store"), linkStore); err != nil {
		t.Fatal(err)
	}
	linkedSys := filepath.Join(linkStore, "mnt", "system")

	art := filepath.Join(base, "artifact")
	put(t, filepath.Join(art, cachefix.Stem), "cache")
	put(t, filepath.Join(art, "retired-roots.txt"), "/System/Library/Provider\n")
	put(t, filepath.Join(art, "build.json"), fmt.Sprintf(`{"system": %q, "revision": 1}`, linkedSys))
	// Provider path canonicalized through real-store matches symlinked system root.
	put(t, filepath.Join(art, "provider-provenance.json"), fmt.Sprintf(
		`{"schema": 1, "provider_sources": {"Provider": {"origin": "system", "path": %q, "install_path": "/System/Library/Provider", "sha256": %q}}}`,
		filepath.Join(realSys, "System/Library/Provider"), sum([]byte("p")),
	))
	if _, err := loadArtifact(art); err != nil {
		t.Fatalf("loadArtifact rejected canonical provider under symlinked system: %v", err)
	}

	// Provider outside both linked and canonical system roots is still refused.
	put(t, filepath.Join(art, "provider-provenance.json"), fmt.Sprintf(
		`{"schema": 1, "provider_sources": {"Provider": {"origin": "system", "path": %q, "install_path": "/System/Library/Provider", "sha256": %q}}}`,
		filepath.Join(base, "other", "System/Library/Provider"), sum([]byte("p")),
	))
	if _, err := loadArtifact(art); err == nil || !strings.Contains(err.Error(), "not under the artifact system") {
		t.Fatalf("expected escape refusal, got %v", err)
	}
}

func TestLoadPrespecializationRoleAndFallback(t *testing.T) {
	body := `{"cache_uuid": "` + strings.Repeat("AB", 16) + `", "overridden": [], "descriptor_slots_dropped": {}, "blocked": {"apple_entries": 0}, "files": {}}`

	// Canonical role filename (build-agnostic).
	d1 := t.TempDir()
	put(t, filepath.Join(d1, "prespecialization.json"), body)
	if got, err := loadPrespecialization(d1); err != nil || got.UUID == "" {
		t.Fatalf("canonical prespecialization.json failed: %v %+v", err, got)
	}

	// Unique legacy fallback filename (works for any build ID, not hardcoded to 26B131).
	d2 := t.TempDir()
	put(t, filepath.Join(d2, "prespecialization-99Z999.json"), body)
	if got, err := loadPrespecialization(d2); err != nil || got.UUID == "" {
		t.Fatalf("fallback prespecialization-99Z999.json failed: %v %+v", err, got)
	}

	// Ambiguous multiple legacy files must be rejected.
	put(t, filepath.Join(d2, "prespecialization-99Z998.json"), body)
	if _, err := loadPrespecialization(d2); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous error, got %v", err)
	}
}
