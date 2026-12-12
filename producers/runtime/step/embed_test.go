package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
)

// The cases of hao-runtime's tests/tools/test_install.py that the image step has (it installs no root/ file and
// writes no replacement: the overlays do), on the same small synthetic System and payload: no Apple binaries.

func executable(cpu uint32, uuid string, body string) []byte {
	b := make([]byte, 32, 64)
	for i, v := range []uint32{0xfeedfacf, cpu, 0, 2, 1, 24, 0, 0} {
		binary.LittleEndian.PutUint32(b[4*i:], v)
	}
	b = binary.LittleEndian.AppendUint32(b, 0x1b)
	b = binary.LittleEndian.AppendUint32(b, 24)
	u, _ := hex.DecodeString(strings.Repeat(uuid, 32))
	return append(append(b, u...), body...)
}

// haoStub is a thin x86_64 executable that links libhao.dylib (a hao stub; with cli, hao's launcher), without a
// __TEXT,__hao_slice record.
func haoStub(uuid string, cli bool) []byte {
	lib := "/usr/lib/hao/libhao.dylib"
	name := lib + strings.Repeat("\x00", 8-len(lib)%8)
	var cmds []byte
	a32 := func(v ...uint32) {
		for _, x := range v {
			cmds = binary.LittleEndian.AppendUint32(cmds, x)
		}
	}
	a32(0x1b, 24)
	u, _ := hex.DecodeString(strings.Repeat(uuid, 32))
	cmds = append(cmds, u...)
	a32(0xc, uint32(24+len(name)), 24, 0, 0, 0)
	cmds = append(cmds, name...)
	n := uint32(2)
	if cli {
		a32(0x19, 152)
		cmds = append(cmds, append([]byte("__TEXT"), make([]byte, 10)...)...)
		cmds = append(cmds, make([]byte, 32)...)
		a32(5, 5, 1, 0)
		cmds = append(cmds, append([]byte("__hao_cli"), make([]byte, 7)...)...)
		cmds = append(cmds, append([]byte("__TEXT"), make([]byte, 10)...)...)
		cmds = binary.LittleEndian.AppendUint64(cmds, 0)
		cmds = binary.LittleEndian.AppendUint64(cmds, 1)
		a32(0, 0, 0, 0, 0, 0, 0, 0)
		n = 3
	}
	h := make([]byte, 0, 32)
	for _, v := range []uint32{0xfeedfacf, codesig.CPUX8664, 3, 2, n, uint32(len(cmds)), 0, 0} {
		h = binary.LittleEndian.AppendUint32(h, v)
	}
	return append(append(h, cmds...), "stub"...)
}

type fixture struct {
	t                     *testing.T
	base, system, payload string
	outside, victim       string
	guest, stub, result   []byte
	entry                 map[string]any
	manifest              map[string]any
	replace               map[string]any
	after                 func()
}

func put(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", base)
	f := &fixture{t: t, base: base, system: base + "/system", payload: base + "/payload", outside: base + "/outside"}
	for _, d := range []string{f.system + "/usr/bin", f.system + "/usr/lib/hao", f.payload + "/root/usr/lib/hao", f.payload + "/root/usr/libexec",
		f.payload + "/embed/stubs", f.outside} {
		os.MkdirAll(d, 0o755)
	}
	f.guest, f.stub = executable(codesig.CPUARM64, "2", "guest"), executable(codesig.CPUX8664, "5", "stub")
	f.result, _ = codesig.Combine(f.guest, f.stub, false)
	put(t, f.system+"/usr/bin/prog", f.guest)
	put(t, f.payload+"/root/usr/lib/hao/libhao.dylib", executable(codesig.CPUX8664, "1", "libhao"))
	put(t, f.payload+"/root/usr/libexec/hao", []byte("launcher"))
	put(t, f.payload+"/embed/stubs/prog.stub", f.stub)
	f.entry = map[string]any{"path": "usr/bin/prog", "stub": "stubs/prog.stub", "stub_sha256": work.SHA256(f.stub),
		"source_sha256": work.SHA256(f.guest), "result_sha256": work.SHA256(f.result)}
	f.manifest = map[string]any{"files": []any{f.entry}, "required": []any{"usr/bin/prog"}, "stub_sha256": work.SHA256(f.stub)}
	f.victim = f.outside + "/victim"
	put(t, f.victim, []byte("not the installer's to write"))
	return f
}

// overlays copies the payload's root/ files into the System, as the overlays do before the step.
func (f *fixture) overlays() {
	filepath.Walk(f.payload+"/root", func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			rel, _ := filepath.Rel(f.payload+"/root", p)
			data, _ := os.ReadFile(p)
			dst := filepath.Join(f.system, rel)
			if st, err := os.Lstat(dst); err == nil && !st.Mode().IsRegular() {
				return nil
			}
			if os.MkdirAll(filepath.Dir(dst), 0o755) == nil {
				os.WriteFile(dst, data, 0o644)
			}
		}
		return nil
	})
}

func (f *fixture) writeManifests() {
	f.t.Helper()
	m, _ := json.Marshal(f.manifest)
	put(f.t, f.payload+"/embed/manifest.json", m)
	if f.replace != nil {
		r, _ := json.Marshal(f.replace)
		put(f.t, f.payload+"/replace/manifest.json", r)
	}
	files := map[string]string{}
	filepath.Walk(f.payload, func(p string, info os.FileInfo, err error) error {
		rel, _ := filepath.Rel(f.payload, p)
		if err == nil && info.Mode().IsRegular() && rel != "payload-manifest.json" {
			data, _ := os.ReadFile(p)
			files[rel] = work.SHA256(data)
		}
		return nil
	})
	pm, _ := json.Marshal(map[string]any{"files": files, "version": "v", "os_build": "26B131"})
	put(f.t, f.payload+"/payload-manifest.json", pm)
}

func applyTestPlan(system, stage string, plan *producer.RuntimeEmbedPlan) error {
	if plan == nil {
		return nil
	}
	for _, rel := range plan.EnsureDirs {
		if err := os.MkdirAll(filepath.Join(system, filepath.FromSlash(rel)), 0o755); err != nil {
			return err
		}
	}
	for _, rel := range plan.Removals {
		_ = os.Remove(filepath.Join(system, filepath.FromSlash(rel)))
	}
	for _, f := range plan.Installs {
		data, err := os.ReadFile(filepath.Join(stage, filepath.FromSlash(f.Path)))
		if err != nil {
			return err
		}
		dst := filepath.Join(system, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, os.FileMode(f.Mode)); err != nil {
			return err
		}
	}
	for _, rel := range plan.Rewrites {
		data, err := os.ReadFile(filepath.Join(stage, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		// Rewrite in place to preserve inode/hardlinks just like disk/image.ApplyRuntimeEmbedPlan.
		dst := filepath.Join(system, filepath.FromSlash(rel))
		fh, err := os.OpenFile(dst, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, werr := fh.WriteAt(data, 0)
		terr := fh.Truncate(int64(len(data)))
		cerr := fh.Close()
		if werr != nil {
			return werr
		}
		if terr != nil {
			return terr
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}

func (f *fixture) run() (Embedded, error) {
	f.t.Helper()
	f.writeManifests()
	if f.after != nil {
		f.after()
	}
	stage := f.t.TempDir()
	out, plan, err := StageEmbed(context.Background(), nil, f.system, f.payload, stage)
	if err != nil {
		return out, err
	}
	if aerr := applyTestPlan(f.system, stage, plan); aerr != nil {
		return out, aerr
	}
	if plan != nil && plan.StopErr != nil {
		return out, plan.StopErr
	}
	return out, nil
}

func (f *fixture) refused(needle string) {
	f.t.Helper()
	_, err := f.run()
	if err == nil || !strings.Contains(err.Error(), needle) {
		f.t.Errorf("got %v, want a refusal with %q", err, needle)
	}
	if b, _ := os.ReadFile(f.victim); string(b) != "not the installer's to write" {
		f.t.Error("a file outside the System was written")
	}
}

// untouched: a refusal before the first write: no record, the program as it was.
func (f *fixture) untouched() {
	f.t.Helper()
	if _, err := os.Lstat(f.system + "/usr/lib/hao/install.json"); err == nil {
		f.t.Error("a record was written")
	}
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, f.guest) {
		f.t.Error("the program was changed")
	}
}

func (f *fixture) record() map[string]any {
	f.t.Helper()
	b, err := os.ReadFile(f.system + "/usr/lib/hao/install.json")
	if err != nil {
		f.t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(b, &r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestPlainStep(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, f.result) {
		t.Error("the program has not its launcher")
	}
	r := f.record()
	if r["installed_files"] != 2.0 || r["embedded"] != 1.0 || len(r["errors"].([]any)) != 0 || r["payload"].(map[string]any)["os_build"] != "26B131" {
		t.Error(string(out.Record))
	}
	if !strings.HasPrefix(out.Line, "hao: 2 runtime files from the overlays; embedded 1 executables;") {
		t.Error(out.Line)
	}
	// again: the program counts as embedded already
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if r := f.record(); r["already_embedded"] != 1.0 || r["embedded"] != 1.0 {
		t.Error(r)
	}
}

func TestRootFilesStagedAndSymlinksRefused(t *testing.T) {
	f := newFixture(t)
	// Pure StageEmbed stages missing root/ files cleanly.
	if _, err := f.run(); err != nil {
		t.Fatalf("StageEmbed with missing root files failed: %v", err)
	}
	if b, _ := os.ReadFile(f.system + "/usr/libexec/hao"); string(b) != "launcher" {
		t.Fatalf("staged root file = %q, want launcher", b)
	}
	// Outdated root file is replaced via staging.
	os.WriteFile(f.system+"/usr/libexec/hao", []byte("another"), 0o644)
	if _, err := f.run(); err != nil {
		t.Fatalf("StageEmbed replacing outdated root file failed: %v", err)
	}
	if b, _ := os.ReadFile(f.system + "/usr/libexec/hao"); string(b) != "launcher" {
		t.Fatalf("replaced root file = %q, want launcher", b)
	}
	// Symlink escape at a root/ target is refused.
	os.Remove(f.system + "/usr/libexec/hao")
	os.Symlink(f.victim, f.system+"/usr/libexec/hao")
	f.refused("usr/libexec/hao is a symbolic link")
}

func TestManifestNamesAreRelative(t *testing.T) {
	for _, c := range []struct {
		key  string
		name any
	}{{"path", "/abs/prog"}, {"path", "../outside/prog"}, {"path", "usr/bin/../../../outside/prog"}, {"path", "usr//bin/prog"},
		{"path", "./usr/bin/prog"}, {"path", `usr\bin\prog`}, {"path", ""}, {"path", 7}, {"stub", "/abs/prog.stub"},
		{"stub", "../embed/stubs/prog.stub"}, {"stub", "stubs/../../../outside/victim"}} {
		f := newFixture(t)
		f.overlays()
		e := map[string]any{}
		for k, v := range f.entry {
			e[k] = v
		}
		e[c.key] = c.name
		f.manifest["files"] = []any{e}
		f.refused("install refused: embed/manifest.json")
		f.untouched()
	}
	for _, name := range []string{"/abs/victim", "../outside/victim"} {
		f := newFixture(t)
		f.overlays()
		f.entry["bound"] = []any{map[string]any{"slot": 1, "file": name, "sha256": strings.Repeat("0", 64)}}
		f.refused("install refused: embed/manifest.json")
		f.untouched()
	}
	for _, c := range [][2]string{{"path", "/abs/victim"}, {"path", "../outside/victim"}, {"file", "/abs/new"}, {"file", "../../outside/new"}} {
		f := newFixture(t)
		f.overlays()
		put(t, f.payload+"/replace/new", []byte("replacement"))
		good := map[string]any{"path": "usr/bin/prog", "file": "new", "source_sha256": work.SHA256(f.guest), "result_sha256": work.SHA256([]byte("replacement"))}
		good[c[0]] = c[1]
		f.replace = map[string]any{"files": []any{good}}
		f.refused("install refused: replace/manifest.json")
		f.untouched()
	}
	f := newFixture(t)
	f.overlays()
	f.manifest["files"] = []any{map[string]any{"stub": "stubs/prog.stub"}}
	f.refused("embed/manifest.json: malformed")
	f.untouched()
}

func TestPayloadIsWhatItsManifestLists(t *testing.T) {
	for _, c := range []struct {
		needle string
		after  func(f *fixture)
	}{
		{"root/usr/lib/hao/extra is a symbolic link", func(f *fixture) { os.Symlink(f.victim, f.payload+"/root/usr/lib/hao/extra") }},
		{"payload root/System/Library/LaunchDaemons/evil.plist is not in payload-manifest.json", func(f *fixture) {
			put(f.t, f.payload+"/root/System/Library/LaunchDaemons/evil.plist", []byte("<plist/>"))
		}},
		{"payload root/usr/libexec/evil is not in payload-manifest.json", func(f *fixture) { put(f.t, f.payload+"/root/usr/libexec/evil", []byte("x")) }},
		{"payload embed/stubs/extra.stub is not in payload-manifest.json", func(f *fixture) { put(f.t, f.payload+"/embed/stubs/extra.stub", []byte("x")) }},
		{"payload root/usr/libexec/hao does not match its sha256", func(f *fixture) { put(f.t, f.payload+"/root/usr/libexec/hao", []byte("changed")) }},
		{"payload embed/stubs/prog.stub does not match its sha256", func(f *fixture) { put(f.t, f.payload+"/embed/stubs/prog.stub", []byte("changed")) }},
		{"payload root/usr/libexec/hao is listed in payload-manifest.json but missing", func(f *fixture) { os.Remove(f.payload + "/root/usr/libexec/hao") }},
		{"set-ID or sticky", func(f *fixture) { os.Chmod(f.payload+"/root/usr/libexec/hao", 0o4755|os.ModeSetuid) }},
		{"set-ID or sticky", func(f *fixture) { os.Chmod(f.payload+"/root/usr/libexec/hao", 0o755|os.ModeSetgid) }},
		{"set-ID or sticky", func(f *fixture) { os.Chmod(f.payload+"/root/usr/libexec/hao", 0o755|os.ModeSticky) }},
		{"payload-manifest.json: missing or malformed", func(f *fixture) { os.Remove(f.payload + "/payload-manifest.json") }},
		{"stubs is a symbolic link", func(f *fixture) {
			os.Rename(f.payload+"/embed/stubs", f.outside+"/stubs")
			os.Symlink(f.outside+"/stubs", f.payload+"/embed/stubs")
		}},
	} {
		f := newFixture(t)
		f.overlays()
		f.after = func() { c.after(f) }
		f.refused(c.needle)
		f.untouched()
	}
	// a listed AOT cache may be missing: it is made after the first boot
	f := newFixture(t)
	cache := f.payload + "/root/usr/lib/hao/aot/" + strings.Repeat("a", 32) + ".aot"
	put(t, cache, []byte("cache"))
	f.overlays()
	os.Remove(f.system + "/usr/lib/hao/aot/" + strings.Repeat("a", 32) + ".aot")
	f.after = func() { os.Remove(cache) }
	if _, err := f.run(); err != nil {
		t.Error(err)
	}
}

func TestSharedFolderIsRefused(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	os.Chmod(f.system+"/usr/lib/hao", 0o775)
	f.refused("usr/lib/hao: hao: writable by group or others")
	os.Chmod(f.system+"/usr/lib/hao", 0o755)
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", f.system+"/usr/lib/hao").CombinedOutput(); err != nil {
		t.Skipf("chmod: %v: %s", err, out)
	}
	f.refused("an ACL grants write")
}

func aotHeader(guest string, gen string, flipAt int, cpu uint64, version, size uint32) []byte {
	h := make([]byte, size)
	copy(h, "HAOAOT2\x00")
	binary.LittleEndian.PutUint32(h[8:], version)
	binary.LittleEndian.PutUint32(h[12:], size)
	g, _ := hex.DecodeString(guest)
	copy(h[16:], g)
	u, _ := hex.DecodeString(strings.Repeat(gen, 32))
	copy(h[32:], u)
	if flipAt >= 0 {
		h[32+flipAt] ^= 1
	}
	binary.LittleEndian.PutUint32(h[96:], 1)
	if size >= 144 {
		binary.LittleEndian.PutUint64(h[136:], cpu)
	}
	return h
}

func names(t *testing.T, dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestAOTCaches(t *testing.T) {
	f := newFixture(t)
	// (flipped generator byte or -1, CPU profile, header version, header size); the first three are kept
	cases := []struct {
		flip          int
		cpu           uint64
		version, size uint32
	}{{-1, 0, 10, 144}, {-1, 3, 10, 144}, {-1, 0x1F, 10, 144}, {15, 0, 10, 144}, {0, 0, 10, 144}, {-1, 0x80, 10, 144},
		{-1, 0x20, 10, 144}, {-1, 0, 7, 136}, {-1, 0, 8, 144}, {-1, 0, 9, 144}}
	var all []string
	for i, c := range cases {
		guest := strings.Repeat("0", 30) + hex.EncodeToString([]byte{byte(i + 10)})
		all = append(all, guest+".aot")
		put(t, f.payload+"/root/usr/lib/hao/aot/"+guest+".aot", aotHeader(guest, "1", c.flip, c.cpu, c.version, c.size))
	}
	f.overlays()
	aot := f.system + "/usr/lib/hao/aot"
	put(t, aot+"/"+strings.Repeat("2", 32)+".swmd", []byte("HAOSWMD\x00"))
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if got := names(t, aot); strings.Join(got, " ") != strings.Join(all[:3], " ") {
		t.Error("kept", got)
	}
	rec := f.record()["aot_caches"].(map[string]any)
	if rec["caches"] != 3.0 || len(rec["removed_stale"].([]any)) != 7 || rec["libhao_uuid"] != strings.Repeat("1", 32) {
		t.Error(rec)
	}
}

func region(uuid, magic string, version uint32) []byte {
	b := append([]byte(magic), 0, 0, 0, 0, 32, 0, 0, 0)
	binary.LittleEndian.PutUint32(b[8:], version)
	u, _ := hex.DecodeString(uuid)
	return append(append(b, u...), "region bytes"...)
}

func TestAOTFoldersAreNotAdopted(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	aot, db := f.system+"/usr/lib/hao/aot", f.system+"/private/var/db/hao"
	os.MkdirAll(aot, 0o755)
	os.MkdirAll(db, 0o755)
	other := f.outside + "/cache"
	os.WriteFile(other, []byte("x"), 0o600)
	os.Link(other, aot+"/"+strings.Repeat("b", 32)+".aot")
	put(t, db+"/c.aot", []byte("y"))
	put(t, db+"/auto-aot.done", []byte("libhao 0"))
	good, second := strings.Repeat("a", 32), "4e5f74ce6ea734a2bbbca6e97fe78550"
	put(t, aot+"/"+good+".region", region(good, "HAOREGF\x00", 1))
	put(t, db+"/"+second+".region", region(second, "HAOREGF\x00", 1))
	put(t, db+"/"+strings.Repeat("b", 32)+".region", region(strings.Repeat("c", 32), "HAOREGF\x00", 1)) // names another cache
	put(t, db+"/"+strings.Repeat("d", 32)+".region", region(strings.Repeat("d", 32), "HAOREGX\x00", 1))
	put(t, db+"/"+strings.Repeat("e", 32)+".region", region(strings.Repeat("e", 32), "HAOREGF\x00", 2))
	put(t, db+"/"+strings.Repeat("F", 32)+".region", region(strings.Repeat("F", 32), "HAOREGF\x00", 1)) // not the runtime's lower-case name
	put(t, db+"/"+strings.Repeat("1", 32)+".region", region(strings.Repeat("1", 32), "HAOREGF\x00", 1))
	os.Chmod(db+"/"+strings.Repeat("1", 32)+".region", 0o664) // writable by the group
	put(t, db+"/"+strings.Repeat("2", 32)+".region", region(strings.Repeat("2", 32), "HAOREGF\x00", 1))
	os.Link(db+"/"+strings.Repeat("2", 32)+".region", f.outside+"/linked.region") // a second link
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, aot); len(got) != 1 || got[0] != good+".region" {
		t.Error(got)
	}
	if got := names(t, db); len(got) != 1 || got[0] != second+".region" {
		t.Error(got)
	}
	if st, _ := os.Stat(other); st.Mode().Perm() != 0o600 {
		t.Error("a file elsewhere was changed through its link")
	}
	if !strings.Contains(out.Line, "private/var/db/hao (1 region files kept)") {
		t.Error(out.Line)
	}
	// a link above an AOT folder is an error
	f = newFixture(t)
	f.overlays()
	os.MkdirAll(f.outside+"/db", 0o755)
	os.MkdirAll(f.system+"/private/var", 0o755)
	os.Symlink(f.outside+"/db", f.system+"/private/var/db")
	f.refused("private/var/db is a symbolic link")
	if got := names(t, f.outside+"/db"); len(got) != 0 {
		t.Error(got)
	}
}

func TestNameCollisions(t *testing.T) {
	for _, n := range [][]string{{"usr/lib/hao/A", "usr/lib/hao/a"}, {"usr/lib/café", "usr/lib/café"}, {"usr/lib/hao/x", "usr/lib/hao/X/y"}} {
		if checkNames(n) == nil {
			t.Error("accepted", n)
		}
	}
	if err := checkNames([]string{"usr/lib/hao/a", "usr/lib/hao/b/c"}); err != nil {
		t.Error(err)
	}
}

// TestRelativeRule: the verdicts of hao_release.relative (tests/tools/test_install.py test_rule_is_the_release_tool_s).
func TestRelativeRule(t *testing.T) {
	good := []any{"usr/bin/prog", "a", "a/b.c", "a b/c", ".hidden/x", "a/..b", "...", " ", "é/ü"}
	bad := []any{"/a", "//a", "a/", "a//b", "./a", "a/./b", "a/.", ".", "..", "../a", "a/..", "a/../b", `a\b`, "a\x00b", "", 7, nil, []any{"a"}}
	for _, n := range good {
		if _, err := relative(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	for _, n := range bad {
		if _, err := relative(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestLegacyStubs(t *testing.T) {
	f := newFixture(t)
	arm := executable(codesig.CPUARM64, "3", "old")
	legacy, _ := codesig.Combine(arm, haoStub("6", false), false)
	launcher := append(haoStub("7", true), make([]byte, 8192)...)
	put(t, f.payload+"/root/usr/libexec/hao", launcher)
	two, _ := codesig.Build([]codesig.Slice{{CPU: codesig.CPUARM64, Data: arm}, {CPU: codesig.CPUX8664, Sub: 3, Data: haoStub("6", false)},
		{CPU: codesig.CPUX8664, Sub: 8, Data: executable(codesig.CPUX8664, "8", "plain")}})
	dl, _ := codesig.Combine(arm, executable(codesig.CPUX8664, "9", "/usr/lib/hao/libhao.dylib"), false)
	cli, _ := codesig.Combine(arm, haoStub("7", true), false)
	cases := map[string][]byte{"usr/bin/old": legacy, "usr/bin/two": two, "usr/bin/dlopen": dl, "usr/bin/cli": cli}
	for name, data := range cases {
		put(t, f.system+"/"+name, data)
	}
	put(t, f.system+"/usr/bin/closed", make([]byte, 8192))
	os.Chmod(f.system+"/usr/bin/closed", 0)
	f.overlays()
	out, err := f.run()
	if err == nil || !strings.Contains(err.Error(), "usr/bin/old (a hao stub without a __hao_slice record") {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		got := f.record()["legacy_stubs"].([]any)
		if len(got) != 5 {
			t.Error(got)
		}
	}
	if strings.Contains(strings.Join(out.Errors, "\n"), "usr/libexec/hao (") {
		t.Error("the payload's own launcher was taken for a stub")
	}
	if f.record()["embedded"] != 1.0 {
		t.Error("the listed program was not embedded")
	}
	if b, _ := os.ReadFile(f.system + "/usr/bin/old"); !bytes.Equal(b, legacy) {
		t.Error("a file that is not listed was changed")
	}
}

func TestLegacyStubRestubbed(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	old, _ := codesig.Combine(f.guest, haoStub("6", false), false)
	put(t, f.system+"/usr/bin/prog", old)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, f.result) {
		t.Error("not restubbed")
	}
	if r := f.record(); len(r["restubbed"].([]any)) != 1 || len(r["kept_native"].([]any)) != 0 || len(r["legacy_stubs"].([]any)) != 0 {
		t.Error(r)
	}
	other, _ := codesig.Combine(executable(codesig.CPUARM64, "3", "old"), haoStub("6", false), false)
	put(t, f.system+"/usr/bin/prog", other)
	f.refused("usr/bin/prog (a hao stub without a __hao_slice record")
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, other) {
		t.Error("a stub of another program was replaced")
	}
	// the payload's own stub must name the arm slice when it is a hao stub
	f = newFixture(t)
	f.overlays()
	f.stub = haoStub("6", false)
	put(t, f.payload+"/embed/stubs/prog.stub", f.stub)
	merged, _ := codesig.Combine(f.guest, f.stub, false)
	f.entry["stub_sha256"], f.entry["result_sha256"] = work.SHA256(f.stub), work.SHA256(merged)
	f.refused("usr/bin/prog (the payload's stub is a hao stub without a __hao_slice record")
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, f.guest) {
		t.Error("embedded a stub bound to nothing")
	}
}

func TestLinksAreNotFollowed(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	os.Symlink(f.victim, f.system+"/usr/lib/hao/install.json")
	f.refused("install.json is a symbolic link")
	if b, _ := os.ReadFile(f.system + "/usr/bin/prog"); !bytes.Equal(b, f.guest) {
		t.Error("the program was changed before the record's path was checked")
	}

	f = newFixture(t)
	f.overlays()
	put(t, f.outside+"/bin/prog", f.guest)
	os.RemoveAll(f.system + "/usr/bin")
	os.Symlink(f.outside+"/bin", f.system+"/usr/bin")
	f.refused("usr/bin is a symbolic link")
	if b, _ := os.ReadFile(f.outside + "/bin/prog"); !bytes.Equal(b, f.guest) {
		t.Error("a program outside the System was changed")
	}

	f = newFixture(t)
	f.overlays()
	put(t, f.outside+"/prog", f.guest)
	os.Remove(f.system + "/usr/bin/prog")
	os.Symlink(f.outside+"/prog", f.system+"/usr/bin/prog")
	f.refused("usr/bin/prog (required, not embedded)")
	if b, _ := os.ReadFile(f.outside + "/prog"); !bytes.Equal(b, f.guest) {
		t.Error("a link in place of a program was followed")
	}
	if m := f.record()["missing"].([]any); len(m) != 1 || m[0] != "usr/bin/prog" {
		t.Error(m)
	}

	f = newFixture(t)
	f.overlays()
	put(t, f.payload+"/replace/new", []byte("replacement"))
	os.Symlink(f.victim, f.system+"/usr/bin/tool")
	f.replace = map[string]any{"files": []any{map[string]any{"path": "usr/bin/tool", "file": "new",
		"source_sha256": work.SHA256([]byte("not the installer's to write")), "result_sha256": work.SHA256([]byte("replacement"))}}}
	f.refused("usr/bin/tool is a symbolic link")
}

// TestReplacementsComeFromTheOverlays: the step writes no replacement; it records the ones in place and refuses what
// hao-install.py refuses.
func TestReplacementsComeFromTheOverlays(t *testing.T) {
	f := newFixture(t)
	f.overlays()
	fresh := []byte("replacement")
	put(t, f.payload+"/replace/new", fresh)
	put(t, f.system+"/usr/bin/tool", fresh)
	f.replace = map[string]any{"files": []any{map[string]any{"path": "usr/bin/tool", "file": "new", "source_sha256": work.SHA256([]byte("old tool")), "result_sha256": work.SHA256(fresh)}}}
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if r := f.record()["replaced"].([]any); len(r) != 1 {
		t.Error(r)
	}
	put(t, f.system+"/usr/bin/tool", []byte("old tool"))
	os.Link(f.system+"/usr/bin/tool", f.outside+"/tool")
	f.refused("usr/bin/tool (has another hard link; not replaced)")
	put(t, f.system+"/usr/bin/tool", []byte("something else"))
	f.refused("usr/bin/tool (source hash differs; fix not applicable)")
	if b, _ := os.ReadFile(f.outside + "/tool"); string(b) != "something else" && string(b) != "old tool" {
		t.Error(string(b))
	}
}

func TestStageEmbedReplacesFile(t *testing.T) {
	f := newFixture(t)
	fresh := []byte("fixed tool")
	put(t, f.payload+"/replace/new", fresh)
	put(t, f.system+"/usr/bin/tool", []byte("old tool"))
	f.replace = map[string]any{"files": []any{map[string]any{"path": "usr/bin/tool", "file": "new", "source_sha256": work.SHA256([]byte("old tool")), "result_sha256": work.SHA256(fresh)}}}
	f.writeManifests()
	stage := t.TempDir()
	out, plan, err := StageEmbed(context.Background(), nil, f.system, f.payload, stage)
	if err != nil || plan.StopErr != nil {
		t.Fatalf("StageEmbed: err=%v stop=%v errors=%v", err, plan.StopErr, out.Errors)
	}
	if got, _ := os.ReadFile(filepath.Join(stage, "usr/bin/tool")); string(got) != string(fresh) {
		t.Fatalf("staged replaced file = %q, want %q", got, fresh)
	}
}

func TestContainsASCIIFold(t *testing.T) {
	cases := []struct {
		data []byte
		want bool
	}{
		{nil, false},
		{[]byte("libha"), false},
		{[]byte("libhao"), true},
		{[]byte("LIBHAO"), true},
		{[]byte("xxx/LibHao.dylib"), true},
		{[]byte("\xff\xfe\x00lIbHaO"), true},
		{[]byte("\xff\xfe\x00libha0"), false},
	}
	for _, tc := range cases {
		if got := containsASCIIFold(tc.data, "libhao"); got != tc.want {
			t.Errorf("containsASCIIFold(%q) = %v, want %v", tc.data, got, tc.want)
		}
	}
}

// TestRealStep runs the step on a real System folder and payload when the environment names them (HAO_STEP_SYSTEM,
// HAO_STEP_PAYLOAD), and writes what it said to HAO_STEP_OUT.
func TestRealStep(t *testing.T) {
	system, payload := os.Getenv("HAO_STEP_SYSTEM"), os.Getenv("HAO_STEP_PAYLOAD")
	if system == "" {
		t.Skip("HAO_STEP_SYSTEM is not set")
	}
	out, plan, err := StageEmbed(context.Background(), nil, system, payload, t.TempDir())
	if err == nil && plan != nil && plan.StopErr != nil {
		err = plan.StopErr
	}
	text := out.Line + "\n"
	for _, e := range out.Errors[:min(len(out.Errors), 20)] {
		text += "hao: error: " + e + "\n"
	}
	if err != nil {
		text += "error: " + err.Error() + "\n"
	}
	t.Log(text)
	if p := os.Getenv("HAO_STEP_OUT"); p != "" {
		os.WriteFile(p, []byte(text), 0o644)
	}
	if err != nil && os.Getenv("HAO_STEP_MAY_FAIL") == "" {
		t.Fatal(err)
	}
}
