package assemble

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	diskimg "github.com/lythka/hao/disk/image"
)

// firstLayers is a build whose layers after group-volumes do nothing.
func firstLayers(t *testing.T) (*Build, *world) {
	t.Helper()
	b, w := worldBuild(t, fixtureConfig(t, t.TempDir()))
	b.layers = map[string]layerFunc{}
	for _, l := range Layers {
		b.layers[l.Name] = func(*assembler, context.Context, *work.Report) error { return nil }
	}
	for _, name := range []string{"layout", "golden-system", "group-volumes"} {
		b.layers[name] = layerFuncs[name]
	}
	b.Config = b.Config.with("hooks", []any{}).with("posts", []any{})
	w.config = b.Config
	return b, w
}

func index(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func TestLayoutSystemAndGroupInAWorldOfFolders(t *testing.T) {
	b, w := firstLayers(t)
	var system, uuids, setIDs string
	var env map[string]string
	b.layers["golden-finalize"] = func(a *assembler, _ context.Context, _ *work.Report) error {
		// as the layers after group-volumes find things
		system = a.mounts["system"]
		text, _ := os.ReadFile(filepath.Join(a.work, "uuids.env"))
		ids, _ := os.ReadFile(filepath.Join(a.work, "set-id.json"))
		uuids, setIDs, env = string(text), string(ids), a.environment
		for _, name := range []string{"System/Library/CoreServices/SystemVersion.plist", "usr/bin/login", "usr/share/firmlinks"} {
			if _, err := os.Stat(filepath.Join(system, name)); err != nil {
				t.Error(err)
			}
		}
		for _, anchor := range []string{"Library", "private", "pkg", "usr/local"} { // made, and empty: finalize makes them firmlinks
			if names, err := os.ReadDir(filepath.Join(system, anchor)); err != nil || len(names) != 0 {
				t.Errorf("anchor %s: %v %v", anchor, names, err)
			}
		}
		if link, _ := os.Readlink(filepath.Join(system, "etc")); link != "private/etc" {
			t.Errorf("etc -> %q", link)
		}
		link := filepath.Join(system, altPath)
		value := make([]byte, 128)
		n, err := unix.Lgetxattr(link, altName, value)
		if target, _ := os.Readlink(link); err != nil || string(value[:n]) != cryptexValue || target != cryptexLink {
			t.Errorf("the OS cryptex link: %q %q %v", target, value[:max(n, 0)], err)
		}
		if _, err := os.Stat(filepath.Join(a.work, "filesystem")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the source's mount point is still there: %v", err)
		}
		return nil
	}
	must(t, began(t, b))
	if uuids != "SYSU=SYSTEM-UUID\nDATU=DATA-UUID\nPBU=PREBOOT-UUID\nRCU=RECOVERY-UUID\nGRP=DATA-UUID\nNAME=Golden\n" {
		t.Errorf("uuids.env: %q", uuids)
	}
	uid, gid := os.Getuid(), os.Getgid()
	if want := string(setIDJSON([]setID{{"usr/bin/login", 0o4555, uint32(uid), uint32(gid)}})); setIDs != want {
		t.Errorf("set-id.json: %s", setIDs)
	}
	if env["GRP"] != "DATA-UUID" || env["SYSU"] != "SYSTEM-UUID" || env["RCU"] != "RECOVERY-UUID" {
		t.Errorf("environment: %v", env)
	}
	calls := joined(w.calls)
	wk := b.Config.Work
	order := []string{
		"hdiutil attach -imagekey",
		"diskutil partitionDisk /dev/disk70 GPT APFS Golden 100%",
		"diskutil unmount disk71s1",
		"diskutil apfs addVolume disk71 APFS Golden -role S -nomount",
		"diskutil apfs deleteVolume disk71s1",
		"diskutil mount -mountOptions nobrowse -mountPoint " + wk + "/mnt/system disk71s2",
		"hdiutil attach -readonly -nobrowse -owners on -mountpoint " + wk + "/filesystem /staged/golden-payload/filesystem.dmg",
		"ditto --rsrc --extattr --acl " + wk + "/filesystem/System " + wk + "/mnt/system/System",
		"hdiutil detach " + wk + "/filesystem",
		"diskutil apfs addVolume disk71 APFS Golden - Data -role D -nomount",
		"/staged/volgroup disk71 2 3",
		"diskutil mount -mountOptions nobrowse -mountPoint " + wk + "/mnt/data disk71s3",
		"diskutil apfs addVolume disk71 APFS Preboot -role B -nomount",
		"diskutil apfs addVolume disk71 APFS Recovery -role R -nomount",
		"diskutil apfs addVolume disk71 APFS VM -role V -nomount",
		"/sbin/mount_msdos -o nobrowse /dev/disk70s1 " + wk + "/mnt/esp",
		"diskutil unmount " + wk + "/mnt/esp",
		"hdiutil detach /dev/disk70",
	}
	at := -1
	for _, want := range order {
		i := index(calls[at+1:], want)
		if i < 0 {
			t.Fatalf("%q is missing, or not after the command before it:\n%s", want, strings.Join(calls, "\n"))
		}
		at += i + 1
	}
	record := readRecord(t, b.Config)
	if got := string(pyjson.Dumps(record.Get("volumes"), -1, false)); got != `{"system": "disk71s2", "data": "disk71s3", "preboot": "disk71s4", "recovery": "disk71s5", "vm": "disk71s6", "esp": "/dev/disk70s1"}` {
		t.Errorf("volumes: %s", got)
	}
	if record.Str("group_uuid") != "DATA-UUID" || record.Str("status") != "assembled" {
		t.Errorf("group %q status %q", record.Str("group_uuid"), record.Str("status"))
	}
}

// The checks around the one grouping change, each with what makes it fail.
func TestGroupingIsCheckedBeforeAndAfter(t *testing.T) {
	cases := map[string]struct {
		why    string
		change func(b *Build, w *world)
	}{
		"the group has another UUID than Data's": {`the volume group is "SYSTEM-UUID" and has to be Data's UUID "DATA-UUID"`, func(_ *Build, w *world) { w.groupAs = "SYSTEM-UUID" }},
		"the program says Data's UUID and made another group": {"group/volume readback differs", func(_ *Build, w *world) {
			w.groupAs, w.groupSays = "SYSTEM-UUID", "DATA-UUID"
		}},
		"the System is in a group already": {"pair must be ungrouped", func(_ *Build, w *world) {
			w.before = func(c Call) error {
				if has(c.Argv, "hdiutil", "detach") && len(w.volumes) == 1 {
					w.volumes[0].group = "EXISTING"
				}
				return nil
			}
		}},
		"the OS cryptex link is another file after it": {"altlink inode, target or bytes changed during grouping", func(_ *Build, w *world) {
			w.before = func(c Call) error {
				if c.Argv[0] == "/staged/volgroup" {
					link := filepath.Join(w.work(), "mnt/system", altPath)
					must(w.t, os.Rename(link, link+".old"))
					must(w.t, os.Symlink(cryptexLink, link))
					must(w.t, unix.Lsetxattr(link, altName, []byte(cryptexValue), 0))
				}
				return nil
			}
		}},
		"the program made no group": {"group/volume readback differs", func(_ *Build, w *world) { w.groupNothing, w.groupSays = true, "DATA-UUID" }},
		"the program failed": {"volgroup", func(_ *Build, w *world) {
			w.fail = func(argv []string) bool { return argv[0] == "/staged/volgroup" }
		}},
		"Data came mounted": {"Data must be unmounted during grouping", func(_ *Build, w *world) {
			w.before = func(c Call) error {
				if has(c.Argv, "diskutil", "info", "-plist", "disk71s3") {
					w.volumes[1].mount = "/Volumes/Golden - Data"
				}
				return nil
			}
		}},
		"Data has another role": {"incorrect APFS volume role", func(_ *Build, w *world) {
			w.before = func(c Call) error {
				if has(c.Argv, "diskutil", "apfs", "list", "-plist", "disk71") && len(w.volumes) == 2 {
					w.volumes[1].roles = []string{"VM"}
				}
				return nil
			}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b, w := firstLayers(t)
			tc.change(b, w)
			err := began(t, b)
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("got %v, want %q", err, tc.why)
			}
			calls := joined(w.calls)
			if i := index(calls, "diskutil mount -mountOptions nobrowse -mountPoint "+w.work()+"/mnt/data"); i >= 0 {
				t.Fatal("Data was mounted after a refused grouping")
			}
			if index(calls, "diskutil apfs addVolume disk71 APFS Preboot") >= 0 {
				t.Fatal("Preboot was made after a refused grouping")
			}
			if calls[len(calls)-1] != "hdiutil detach /dev/disk70" || readRecord(t, b.Config).Str("status") != "failed" {
				t.Fatalf("the end: %v", calls[len(calls)-3:])
			}
		})
	}
}

// Without the program nothing is begun: the refusal comes before the disk is touched.
func TestNoProgramToGroupTheVolumes(t *testing.T) {
	b, w := firstLayers(t)
	b.VolGroup = ""
	if err := began(t, b); err == nil || !strings.Contains(err.Error(), "no program that puts System and Data into one volume group") {
		t.Fatalf("%v", err)
	}
	if len(w.calls) != 0 {
		t.Errorf("ran %v", joined(w.calls))
	}
}

// Every change to the System is bound to the build's own target.
func TestTheSystemIsBoundToTheTarget(t *testing.T) {
	cases := map[string]struct {
		why    string
		change func(w *world)
	}{
		"the container is the running system's": {"refusing the maintenance container", func(w *world) {
			w.before = answerWith(w, "diskutil info -plist /", map[string]any{"DeviceIdentifier": "disk71s2", "APFSContainerReference": "disk71"})
		}},
		"the image is attached read-only": {"image is not attached writable exactly once", func(w *world) {
			w.before = answerWith(w, "hdiutil info -plist", map[string]any{"images": []any{map[string]any{"image-path": w.config.Image, "writeable": false,
				"system-entities": []any{map[string]any{"dev-entry": "/dev/disk70"}}}}})
		}},
		"the container belongs to another image": {"container/store do not belong to the explicit image", func(w *world) {
			w.before = answerWith(w, "hdiutil info -plist", map[string]any{"images": []any{map[string]any{"image-path": w.config.Image, "writeable": true,
				"system-entities": []any{map[string]any{"dev-entry": "/dev/disk70"}, map[string]any{"dev-entry": "/dev/disk70s2"}, map[string]any{"dev-entry": "/dev/disk88"}}}}})
		}},
		"the System's folder is no mount point": {"System must be its writable volume mount", func(w *world) {
			// diskutil then answers for the volume the folder is on: this Mac's own
			w.before = answerWith(w, "diskutil info -plist "+w.work()+"/mnt/system", map[string]any{"DeviceIdentifier": "disk3s5",
				"APFSContainerReference": "disk3", "MountPoint": "/System/Volumes/Data"})
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b, w := firstLayers(t)
			tc.change(w)
			err := began(t, b)
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("got %v, want %q", err, tc.why)
			}
			if index(joined(w.calls), "ditto") >= 0 {
				t.Fatal("something was copied")
			}
		})
	}
}

// answerWith answers COMMAND with PLIST when a layer asks it.
func answerWith(w *world, command string, plist map[string]any) func(Call) error {
	seen := 0
	return func(c Call) error {
		if strings.Join(c.Argv, " ") != command {
			return nil
		}
		if seen++; seen < 2 && !strings.HasSuffix(command, "/mnt/system") { // the first one is the target's own question
			return nil
		}
		return answered(plistBytes(plist))
	}
}

// answered is how a test's own answer gets out of world.before.
type answered []byte

func (answered) Error() string { return "answered" }

func TestFirmlinkLinesAreChecked(t *testing.T) {
	for text, why := range map[string]string{
		"/../escape\tescape\n": "invalid firmlink source",
		"/a/../b\tb\n":         "invalid firmlink source",
		"relative\tb\n":        "invalid firmlink source",
		"/\troot\n":            "invalid firmlink source",
		"/Users\t/Users\n":     "invalid firmlink target",
		"/Users\t../Users\n":   "invalid firmlink target",
		"/Users\ta/../../b\n":  "invalid firmlink target",
		"/Users\t.\n":          "invalid firmlink target",
		"/Users\n":             "invalid firmlink line",
		"# a note\n\n/Users\tUsers\n/usr/local\tusr/local\n": "",
	} {
		dir := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(dir, "usr/share"), 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "usr/share/firmlinks"), []byte(text), 0o644))
		root, err := os.OpenRoot(dir)
		must(t, err)
		anchors, err := firmlinkPaths(root)
		root.Close()
		if why == "" {
			if err != nil || !reflect.DeepEqual(anchors, []string{"Users", "usr/local"}) {
				t.Errorf("%q: %v %v", text, anchors, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: got %v, want %q", text, err, why)
		}
	}
	if metadataFlags(0x900020, 0, true) != 0x100000 || metadataFlags(0x880000, 0x20, true) != 0x80020 || metadataFlags(0x900000, 0, false) != 0x900000 {
		t.Error("the firmlink bit is put off, and other flags and the target's compression kept")
	}
}

// realTools starts ditto, ls and chmod for real, on folders of the test, and answers everything about disks from the world.
type realTools struct{ *world }

func (r realTools) Run(ctx context.Context, c Call) ([]byte, error) {
	switch c.Argv[0] {
	case "ditto", "ls", "chmod":
		r.mu.Lock()
		r.calls = append(r.calls, recorded{Argv: c.Argv})
		if c.Argv[0] == "ditto" {
			r.systemCopied = true
		}
		r.mu.Unlock()
		return System{}.Run(ctx, c)
	}
	return r.world.Run(ctx, c)
}

// The System copy on a made-up tree in a folder, with the real ditto, ls and chmod, and everything an ordinary account can
// set: modes with set-ID bits, times, attributes, an access list, and the flags uchg and hidden. Owners other than this
// account's, system flags (restricted, schg), the firmlink bit and the real altlink attribute need root.
func TestTheSystemCopyKeepsWhatAnOrdinaryAccountCanSet(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/ditto"); err != nil {
		t.Skip("no ditto on this Mac")
	}
	old := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	mid := time.Date(2023, 8, 9, 10, 11, 12, 123456789, time.UTC)
	stamp := func(p string, born, modified time.Time) {
		for _, at := range []time.Time{born, modified} {
			ts := []unix.Timespec{unix.NsecToTimespec(at.UnixNano()), unix.NsecToTimespec(at.UnixNano())}
			must(t, unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, unix.AT_SYMLINK_NOFOLLOW))
		}
	}
	flag := func(p string, flags int) {
		fd, err := unix.Open(p, unix.O_EVTONLY|unix.O_SYMLINK, 0)
		must(t, err)
		defer unix.Close(fd)
		must(t, unix.Fchflags(fd, flags))
	}
	const uchg, hidden = 0x2, 0x8000
	source := func(dir string) {
		must(t, goldenSource(dir))
		j := func(name string) string { return filepath.Join(dir, name) }
		// a folder above an anchor: copied by this program, entry by entry
		must(t, os.Chmod(j("usr"), 0o750))
		must(t, unix.Lsetxattr(j("usr"), "hao.test.folder", []byte("above an anchor"), 0))
		must(t, exec.Command("/bin/chmod", "+a", "everyone deny delete", j("usr")).Run())
		// an anchor: everything but what makes it a firmlink
		must(t, os.Chmod(j("Library"), 0o775))
		must(t, unix.Lsetxattr(j("Library"), "hao.test.anchor", []byte("anchor"), 0))
		must(t, unix.Lsetxattr(j("Library"), "hao.test.big", bytes.Repeat([]byte("x"), 5000), 0))
		// a link at the top
		must(t, unix.Lsetxattr(j("etc"), "hao.test.link", []byte("on the link itself"), unix.XATTR_NOFOLLOW))
		// an ordinary subtree: ditto's
		must(t, os.WriteFile(j("System/Library/CoreServices/locked"), []byte("locked"), 0o600))
		must(t, unix.Lsetxattr(j("System/Library/CoreServices/locked"), "hao.test.file", []byte("file"), 0))
		must(t, os.Mkdir(j("System/Library/private"), 0o700))
		stamp(j("System/Library/CoreServices/locked"), old, mid)
		stamp(j("etc"), old, mid)
		stamp(j("Library"), old, mid)
		stamp(j("usr"), old, mid)
		flag(j("System/Library/CoreServices/locked"), uchg)
		flag(j("Library"), hidden)
		flag(j("usr"), hidden)
		flag(j("etc"), hidden)
	}
	list := func(dir string) []diskimg.Entry {
		var buf bytes.Buffer
		must(t, diskimg.ListVolume(context.Background(), dir, &buf, nil))
		entries, err := diskimg.ReadList(&buf)
		must(t, err)
		return entries
	}
	var wanted []diskimg.Entry
	b, w := worldBuild(t, fixtureConfig(t, t.TempDir()))
	w.before = func(c Call) error {
		if has(c.Argv, "hdiutil", "attach", "-readonly") {
			source(after(c.Argv, "-mountpoint"))
			return answered(nil)
		}
		if has(c.Argv, "hdiutil", "detach") && !strings.HasPrefix(c.Argv[2], "/dev/") {
			wanted = list(c.Argv[2])                                                    // the source as the copy saw it, before it is let go
			_ = exec.Command("/bin/chmod", "-N", filepath.Join(c.Argv[2], "usr")).Run() // its access list would keep the folder
		}
		return nil
	}
	b.Runner = realTools{w}
	a, _, err := b.prepare()
	must(t, err)
	must(t, os.MkdirAll(a.work, 0o755))
	a.cmd = &commands{runner: answering{b.Runner}, work: a.work, now: b.now, say: func(string) {}}
	system := a.mounts["system"]
	t.Cleanup(func() {
		_ = exec.Command("/bin/chmod", "-N", filepath.Join(system, "usr"), filepath.Join(a.work, "filesystem/usr")).Run()
		_ = emptied(system)
		_ = emptied(filepath.Join(a.work, "filesystem"))
	})
	err = inStep(t, func(ctx context.Context, rep *work.Report) error {
		if err := a.create(ctx, rep); err != nil {
			return err
		}
		return a.system(ctx, rep)
	})
	must(t, err)

	// com.apple.provenance is what this Mac adds to files a program makes; no part of the content
	compare := diskimg.Compare{Times: true, SkipXattrs: []string{"com.apple.provenance"}}
	got := compare.Differences(wanted, list(system))
	// What is left out, each for its reason: the top folder is the mount point, and its times are the copy's; a folder
	// ditto copies gets the time of its copy as creation time; a link ditto copies gets the time of its copy for both
	// (ditto sets no times on links). All three are ditto's, and the same with golden-layout.py.
	var real []string
	for _, d := range got {
		onlyBirth := strings.HasPrefix(d.What, "birth ") && !strings.Contains(d.What, ";")
		dittosLink := d.Path == altPath && strings.HasPrefix(d.What, "mtime ") && strings.Count(d.What, ";") == 1 && strings.Contains(d.What, "; birth ")
		if d.Path == "." || onlyBirth || dittosLink {
			continue
		}
		real = append(real, d.String())
	}
	if len(real) > 0 {
		t.Fatalf("the copy differs from its source:\n%s", strings.Join(real, "\n"))
	}
	// and what the comparison rests on is really there
	entries := map[string]diskimg.Entry{}
	for _, e := range list(system) {
		entries[e.Path] = e
	}
	usr, lib, etc, locked := entries["usr"], entries["Library"], entries["etc"], entries["System/Library/CoreServices/locked"]
	born := "1614834367.000000000"
	if usr.Mode != "0750" || usr.Flags != "8000" || usr.Xattrs["hao.test.folder"] == "" || usr.Birth != born || usr.Mtime != "1691575872.123456789" {
		t.Errorf("usr: %+v", usr)
	}
	if lib.Mode != "0775" || lib.Flags != "8000" || !strings.HasPrefix(lib.Xattrs["hao.test.big"], "sha256:") || lib.Birth != born {
		t.Errorf("Library: %+v", lib)
	}
	if etc.Type != "link" || etc.Link != "private/etc" || etc.Flags != "8000" || etc.Xattrs["hao.test.link"] == "" || etc.Birth != born {
		t.Errorf("etc: %+v", etc)
	}
	if locked.Mode != "0600" || locked.Flags != "2" || locked.Xattrs["hao.test.file"] == "" {
		t.Errorf("locked: %+v", locked)
	}
	if login := entries["usr/bin/login"]; login.Mode != "4555" {
		t.Errorf("login: %+v", login)
	}
	out, err := exec.Command("/bin/ls", "-lde", filepath.Join(system, "usr")).Output()
	must(t, err)
	if !strings.Contains(string(out), " 0: group:everyone deny delete") {
		t.Errorf("the access list of usr: %s", out)
	}
	ids, err := os.ReadFile(filepath.Join(a.work, "set-id.json"))
	must(t, err)
	if found, err := parseSetID(ids); err != nil || len(found) != 1 || found[0].path != "usr/bin/login" || found[0].mode != 0o4555 {
		t.Errorf("set-id.json: %s %v", ids, err)
	}
}

// answering lets a test's own answer (world.before) through as the command's output.
type answering struct{ Runner }

func (r answering) Run(ctx context.Context, c Call) ([]byte, error) {
	out, err := r.Runner.Run(ctx, c)
	var own answered
	if errors.As(err, &own) {
		return own, nil
	}
	return out, err
}

// ditto from a volume mounted nosuid drops the set-ID bits: they are put back, and the pre-seal check knows them.
func TestSetIDModesArePutBackAndChecked(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for name, mode := range map[string]os.FileMode{"usr/bin/login": 0o4555, "usr/bin/sudo": 0o4511, "usr/bin/newgrp": 0o2555, "usr/bin/ls": 0o755, "sbin/ping": 0o4555} {
		for _, dir := range []string{src, dst} {
			p := filepath.Join(dir, name)
			must(t, os.MkdirAll(filepath.Dir(p), 0o755))
			must(t, os.WriteFile(p, []byte(name), 0o755))
		}
		must(t, unix.Chmod(filepath.Join(src, name), uint32(mode))) // the copy has none of the bits, as after a nosuid ditto
	}
	must(t, os.Symlink("login", filepath.Join(src, "usr/bin/link")))
	from, err := os.OpenRoot(src)
	must(t, err)
	to, err := os.OpenRoot(dst)
	must(t, err)
	var found []setID
	for _, rel := range []string{"sbin", "usr"} {
		ids, err := restoreSetID(context.Background(), from, to, rel)
		must(t, err)
		found = append(found, ids...)
	}
	modes := map[string]uint32{}
	for _, f := range found {
		modes[f.path] = f.mode
	}
	if !reflect.DeepEqual(modes, map[string]uint32{"usr/bin/login": 0o4555, "usr/bin/sudo": 0o4511, "usr/bin/newgrp": 0o2555, "sbin/ping": 0o4555}) {
		t.Fatalf("found: %v", modes)
	}
	for name, mode := range modes {
		var st unix.Stat_t
		must(t, unix.Lstat(filepath.Join(dst, name), &st))
		if uint32(st.Mode)&0o7777 != mode {
			t.Errorf("%s is %04o", name, st.Mode&0o7777)
		}
	}
	back, err := parseSetID(setIDJSON(found))
	must(t, err)
	if bad := checkSetID(back, to); len(bad) != 0 {
		t.Fatalf("after the copy: %v", bad)
	}
	// a recipe's replacement lost the mode; one a recipe removed is no problem; a link in its place is none either
	must(t, unix.Chmod(filepath.Join(dst, "usr/bin/login"), 0o555))
	must(t, os.Remove(filepath.Join(dst, "usr/bin/sudo")))
	uid, gid := os.Getuid(), os.Getgid()
	bad := checkSetID(back, to)
	if len(bad) != 1 || !strings.HasPrefix(bad[0], "/usr/bin/login is 0555 ") || !strings.Contains(bad[0], ", not 4555 ") {
		t.Fatalf("problems: %v", bad)
	}
	if bad := checkSetID([]setID{{"sbin/ping", 0o4555, uint32(uid + 1), uint32(gid)}}, to); len(bad) != 1 {
		t.Fatalf("another owner: %v", bad)
	}
	// a set-ID file that became a link in the copy stops the copy
	must(t, os.Remove(filepath.Join(dst, "sbin/ping")))
	must(t, os.Symlink("/bin/sh", filepath.Join(dst, "sbin/ping")))
	if _, err := restoreSetID(context.Background(), from, to, "sbin"); err == nil || !strings.Contains(err.Error(), "became a symlink") {
		t.Fatalf("got %v", err)
	}
}

// prevent case sensitive bug from occuring as APFS is case-insensitive
func TestSamePathCaseInsensitiveFilesystem(t *testing.T) {
	dir := t.TempDir()

	a := filepath.Join(dir, "GoLandProjects")
	b := filepath.Join(dir, "GolandProjects")

	if err := os.Mkdir(a, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(b); err != nil {
		t.Skip("temporary filesystem is case-sensitive")
	}

	if !samePath(a, b) {
		t.Fatalf("same filesystem directory considered different: %q and %q", a, b)
	}
}
