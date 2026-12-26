package assemble

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/vol"
	"github.com/lythka/hao/plan/sys"
)

// The first three layers: the partition map and the System volume, the macOS 27 System copied into it while it is the only
// volume, then Data in one group with it and the other volumes (golden-image.py create, system, group_volumes;
// golden-pristine.sh system; golden-layout.py).

func init() {
	layerFuncs["layout"] = (*assembler).create
	layerFuncs["golden-system"] = (*assembler).system
	layerFuncs["group-volumes"] = (*assembler).groupVolumes
}

// create erases the target and leaves one APFS container with the System volume, mounted.
func (a *assembler) create(ctx context.Context, _ *work.Report) error {
	if err := a.target.prepare(ctx, a.cmd); err != nil {
		return err
	}
	if err := partition(ctx, a.cmd, a.target, a.config.Name); err != nil {
		return err
	}
	info, err := a.containerInfo(ctx)
	if err != nil {
		return err
	}
	a.container = info.Str("ContainerReference")
	if len(info.List("Volumes")) != 1 {
		return errors.New("new image must initially contain only its System volume")
	}
	placeholder := engine.AsDict(info.List("Volumes")[0]).Str("DeviceIdentifier")
	if err := a.cmd.run(ctx, "diskutil", "unmount", placeholder); err != nil {
		return err
	}
	// APFS rejects promoting an ordinary volume to System (-69599): the System volume is made with its role, and the
	// one partitionDisk made goes.
	if err := a.plainVolume(ctx, "system", a.config.Name, "S"); err != nil {
		return err
	}
	if err := a.cmd.run(ctx, "diskutil", "apfs", "deleteVolume", placeholder); err != nil {
		return err
	}
	return a.mount(ctx, "system")
}

// volumeState is one volume of the target's container.
type volumeState struct{ uuid, group, role string }

// topologyState is the target's container as every change to the System is bound to it.
type topologyState struct {
	container, system string
	volumes           map[string]volumeState
}

func (s topologyState) ungrouped() bool {
	for _, v := range s.volumes {
		if v.group != "" {
			return false
		}
	}
	return true
}

func (s topologyState) equal(o topologyState) bool {
	if s.container != o.container || s.system != o.system || len(s.volumes) != len(o.volumes) {
		return false
	}
	for k, v := range s.volumes {
		if o.volumes[k] != v {
			return false
		}
	}
	return true
}

// boundContainer binds a change to CONTAINER on the build's target, never the running system: for an image, the container
// and its one store are devices of that very file, attached writable exactly once; for a disk, the store is a partition
// of that physical whole disk and the running system has no store on it. It returns the container as diskutil lists it.
func (a *assembler) boundContainer(ctx context.Context, container string) (engine.Dict, error) {
	binding := a.target.binding()
	disk := ""
	if a.target.Kind() == "disk" {
		disk = strings.TrimPrefix(binding, "/dev/")
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", disk)
		if err != nil {
			return nil, err
		}
		if !info.Bool("WholeDisk") || info.Str("VirtualOrPhysical") == "Virtual" {
			return nil, errors.New("target disk must be a physical whole disk")
		}
	} else if st, err := os.Stat(binding); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("image must be a regular file")
	}
	running, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", "/")
	if err != nil {
		return nil, err
	}
	if container == running.Str("APFSContainerReference") {
		return nil, errors.New("refusing the maintenance container")
	}
	if disk != "" && engine.OnDisk(running.Str("DeviceIdentifier"), disk) {
		return nil, errors.New("refusing the disk of the running system")
	}
	list, err := a.cmd.plist(ctx, "diskutil", "apfs", "list", "-plist", container)
	if err != nil {
		return nil, err
	}
	if len(list.List("Containers")) != 1 {
		return nil, errors.New("ambiguous container")
	}
	listing := engine.AsDict(list.List("Containers")[0])
	stores := listing.List("PhysicalStores")
	if len(stores) != 1 {
		return nil, errors.New("expected one physical store")
	}
	store := engine.AsDict(stores[0]).Str("DeviceIdentifier")
	if disk == "" {
		info, err := a.cmd.plist(ctx, "hdiutil", "info", "-plist")
		if err != nil {
			return nil, err
		}
		attached := 0
		for _, i := range info.List("images") {
			if row := engine.AsDict(i); samePath(row.Str("image-path"), binding) {
				attached++
				if !row.Bool("writeable") {
					attached = 2
				}
			}
		}
		if attached != 1 {
			return nil, errors.New("image is not attached writable exactly once")
		}
		devices := engine.ImageDevices(info, binding)
		if !slices.Contains(devices, container) || !slices.Contains(devices, store) {
			return nil, errors.New("container/store do not belong to the explicit image")
		}
		return listing, nil
	}
	if !engine.OnDisk(store, disk) || store == disk {
		return nil, errors.New("container/store do not belong to the explicit disk")
	}
	if c := running.Str("APFSContainerReference"); c != "" { // the running System's own stores, when it is APFS
		own, err := a.cmd.plist(ctx, "diskutil", "apfs", "list", "-plist", c)
		if err != nil {
			return nil, err
		}
		for _, row := range own.List("Containers") {
			for _, s := range engine.AsDict(row).List("PhysicalStores") {
				if engine.OnDisk(engine.AsDict(s).Str("DeviceIdentifier"), disk) {
					return nil, errors.New("refusing the disk of the running system")
				}
			}
		}
	}
	return listing, nil
}

func samePath(a, b string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}

	a, b = resolve(a), resolve(b)

	if a == b {
		return true
	}

	ai, err := os.Stat(a)
	if err != nil {
		return false
	}

	bi, err := os.Stat(b)
	if err != nil {
		return false
	}

	return os.SameFile(ai, bi)
}

// topology reads the target's container through the mounted System: the System volume alone, or with DATA exactly the
// pair, with the roles System and Data, on the bound container, no snapshot mounted, and Data not mounted.
func (a *assembler) topology(ctx context.Context, data string) (topologyState, error) {
	var none topologyState
	mount := a.mounts["system"]
	real, err := filepath.EvalSymlinks(mount)
	if err != nil {
		return none, err
	}
	if real == "/" || real == "/System/Volumes/Data" {
		return none, errors.New("refusing the running root")
	}
	info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", mount)
	if err != nil {
		return none, err
	}
	system, container := info.Str("DeviceIdentifier"), info.Str("APFSContainerReference")
	//just return all fail conditions here
	if at := info.Str("MountPoint"); at == "" ||
		!samePath(at, mount) ||
		info.Bool("APFSSnapshot") ||
		system == "" ||
		container == "" {
		return none, fmt.Errorf(
			"System must be its writable volume mount: expected_mount=%q actual_mount=%q device=%q container=%q snapshot=%t",
			mount,
			at,
			system,
			container,
			info.Bool("APFSSnapshot"),
		)
	}
	listing, err := a.boundContainer(ctx, container)
	if err != nil {
		return none, err
	}
	wanted := map[string]string{system: "System"}
	if data != "" {
		wanted[data] = "Data"
	}
	volumes := volumeIDs(listing)
	if len(volumes) != len(wanted) {
		return none, errors.New("expected sole System, or only the explicit System/Data pair")
	}
	state := topologyState{container: container, system: system, volumes: map[string]volumeState{}}
	for _, device := range slices.Sorted(maps.Keys(wanted)) {
		role := wanted[device]
		listed, ok := volumes[device]
		if !ok {
			return none, errors.New("expected sole System, or only the explicit System/Data pair")
		}
		if roles := listed.List("Roles"); len(roles) != 1 || roles[0] != role {
			return none, errors.New("incorrect APFS volume role")
		}
		row, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", device)
		if err != nil {
			return none, err
		}
		if row.Str("APFSContainerReference") != container || row.Bool("APFSSnapshot") {
			return none, errors.New("volume identity changed")
		}
		if device == data && row.Str("MountPoint") != "" {
			return none, errors.New("Data must be unmounted during grouping")
		}
		state.volumes[device] = volumeState{uuid: strings.ToUpper(row.Str("VolumeUUID")), group: row.Str("APFSVolumeGroupID"), role: role}
	}
	return state, nil
}

// system copies the macOS 27 System from the build's filesystem.dmg while the System volume is the only one, and gives the
// OS cryptex link its protected attribute.
func (a *assembler) system(ctx context.Context, rep *work.Report) error {
	state, err := a.topology(ctx, "")
	if err != nil {
		return err
	}
	if !state.ungrouped() {
		return errors.New("System must be ungrouped")
	}
	source := filepath.Join(a.work, "filesystem")
	return a.attachReadOnly(ctx, filepath.Join(a.config.Payload, "filesystem.dmg"), source, func(src *os.Root) error {
		if err := a.cmd.run(ctx, "diskutil", "enableOwnership", a.mounts["system"]); err != nil {
			return err
		}
		dst, err := a.root(ctx, "system")
		if err != nil {
			return err
		}
		if state, err = a.topology(ctx, ""); err != nil {
			return err
		}
		if !state.ungrouped() {
			return errors.New("System must be sole and ungrouped")
		}
		progress, err := a.copyProgress(rep, a.mounts["system"])
		if err != nil {
			return err
		}
		stop := progress.watch()
		found, err := a.copySystemTree(ctx, src, dst, source, a.mounts["system"])
		stop(err == nil)
		if err != nil {
			return err
		}
		// the check before the seal reads it
		if err := os.WriteFile(filepath.Join(a.work, "set-id.json"), setIDJSON(found), 0o644); err != nil {
			return err
		}
		return a.copyAltlink(ctx, src, dst)
	})
}

// attachReadOnly attaches IMAGE read only at the new folder MOUNT and enters it for USE. The image is let go afterwards,
// also after a stop, and its folder goes only when it is. On macOS 27+ (Darwin 26+) it uses diskutil image attach and
// diskutil eject; earlier releases keep hdiutil attach and detach.
func (a *assembler) attachReadOnly(ctx context.Context, image, mount string, use func(*os.Root) error) (err error) {
	if err := os.Mkdir(mount, 0o755); err != nil {
		return err
	}
	detachArgv := []string{"hdiutil", "detach", mount}
	if a.modernDiskutil() {
		out, aerr := a.cmd.call(ctx, Call{
			Argv:    []string{"diskutil", "image", "attach", "--readOnly", "--nobrowse", "--mountOptions", "owners", "--mountPoint", mount, image},
			Capture: true,
		})
		if aerr != nil {
			_ = os.Remove(mount)
			return aerr
		}
		target := attachedWholeDisk(out)
		if target == "" {
			target = mount
		}
		detachArgv = []string{"diskutil", "eject", target}
	} else if err := a.cmd.run(ctx, "hdiutil", "attach", "-readonly", "-nobrowse", "-owners", "on", "-mountpoint", mount, image); err != nil {
		_ = os.Remove(mount)
		return err
	}
	defer func() {
		_, derr := a.cmd.call(context.WithoutCancel(ctx), Call{Argv: detachArgv, Limit: unmountLimit})
		if derr == nil {
			if rerr := os.Remove(mount); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				derr = rerr
			}
		}
		if err == nil {
			err = derr
		}
	}()
	root, err := os.OpenRoot(mount)
	if err != nil {
		return err
	}
	defer root.Close()
	return use(root)
}

// attachedWholeDisk extracts the first whole-disk device path (/dev/diskN) from diskutil image attach output.
func attachedWholeDisk(out []byte) string {
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		tok := fields[0]
		if !strings.HasPrefix(tok, "/dev/") && strings.HasPrefix(tok, "disk") {
			tok = "/dev/" + tok
		}
		if wholeDevice.MatchString(tok) {
			return tok
		}
	}
	return ""
}

// firmlinkPaths are the firmlink anchors usr/share/firmlinks of ROOT declares, without their first slash, each checked:
// an absolute path in the volume and a relative one in Data, neither with "..".
func firmlinkPaths(root *os.Root) ([]string, error) {
	f, err := vol.OpenPlain(root, "usr/share/firmlinks")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := vol.ReadAll(f, 1<<20)
	if err != nil {
		return nil, err
	}
	var anchors []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, errors.New("invalid firmlink line: " + line)
		}
		original, target := fields[0], fields[1]
		if !strings.HasPrefix(original, "/") || original == "/" || path.Clean(original) != original || slices.Contains(strings.Split(original, "/"), "..") {
			return nil, errors.New("invalid firmlink source: " + original)
		}
		if strings.HasPrefix(target, "/") || target == "." || path.Clean(target) != target || slices.Contains(strings.Split(target, "/"), "..") {
			return nil, errors.New("invalid firmlink target: " + target)
		}
		if rel := original[1:]; !slices.Contains(anchors, rel) {
			anchors = append(anchors, rel)
		}
	}
	return anchors, nil
}

// splitSystemDirs lists only the macOS System subtrees whose single-threaded ditto exceeds 50 s
// (PrivateFrameworks ~87 s, Assistant/FlowDelegatePlugins ~58 s). Expanding only these avoids
// thousands of tiny ditto spawns on smaller directories while eliminating long single-worker tails.
var splitSystemDirs = map[string]bool{
	"System/Library/PrivateFrameworks":             true,
	"System/Library/Assistant":                     true,
	"System/Library/Assistant/FlowDelegatePlugins": true,
}

// copySystemTree copies SRC to DST: ordinary subtrees whole, with ditto across up to 4 workers in largest-first order,
// expanding only firmlink ancestors and splitSystemDirs so no single worker stalls on a 60–90 s subtree.
// Set-ID modes are put back after each ditto. It returns the source's set-ID files, sorted.
func (a *assembler) copySystemTree(ctx context.Context, src, dst *os.Root, srcTop, dstTop string) ([]setID, error) {
	anchors, err := firmlinkPaths(src)
	if err != nil {
		return nil, err
	}
	type copyTask struct {
		rel     string
		isDir   bool
		entries int
	}
	var tasks []copyTask
	var metaAfter []string // post-order: deepest folders first, "" last
	var visit func(rel string) error
	visit = func(rel string) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		name := rel
		if name == "" {
			name = "."
		}
		info, err := src.Lstat(name)
		if err != nil {
			return err
		}
		above := rel == "" || slices.ContainsFunc(anchors, func(anchor string) bool { return strings.HasPrefix(anchor, rel+"/") })
		switch {
		case slices.Contains(anchors, rel):
			if !info.IsDir() {
				return errors.New("firmlink anchor is not a directory: " + rel)
			}
			if names, err := dirNames(src, name); err != nil || len(names) > 0 {
				return errors.Join(err, errors.New("firmlink anchor has source contents: "+rel))
			}
			if err := dst.MkdirAll(name, 0o755); err != nil {
				return err
			}
			return a.copyMetadata(ctx, src, dst, srcTop, dstTop, rel, true)
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := src.Readlink(name)
			if err != nil {
				return err
			}
			if err := dst.Symlink(target, name); err != nil {
				return err
			}
			return a.copyMetadata(ctx, src, dst, srcTop, dstTop, rel, false)
		case above || (info.IsDir() && splitSystemDirs[rel]):
			if !info.IsDir() {
				return errors.New("firmlink ancestor is not a directory: " + rel)
			}
			if err := dst.MkdirAll(name, 0o755); err != nil {
				return err
			}
			names, err := dirNames(src, name)
			if err != nil {
				return err
			}
			for _, child := range names {
				if err := visit(path.Join(rel, child)); err != nil {
					return err
				}
			}
			metaAfter = append(metaAfter, rel)
			return nil
		}
		n := 0
		if info.IsDir() {
			n = dirEntryCount(src, name)
		}
		tasks = append(tasks, copyTask{rel: rel, isDir: info.IsDir(), entries: n})
		return nil
	}
	if err := visit(""); err != nil {
		return nil, err
	}
	// Longest-processing-time heuristic: largest directories first (PrivateFrameworks, Extensions,
	// Frameworks, Assistant, Templates) so they overlap across workers from t=0 without tail stragglers.
	slices.SortStableFunc(tasks, func(a, b copyTask) int {
		if a.isDir != b.isDir {
			if a.isDir {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.entries, a.entries)
	})

	results := make([][]setID, len(tasks))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(runtime.GOMAXPROCS(0), 4))
	for i, task := range tasks {
		g.Go(func() error {
			if err := a.cmd.run(gctx, "ditto", "--rsrc", "--extattr", "--acl", filepath.Join(srcTop, task.rel), filepath.Join(dstTop, task.rel)); err != nil {
				return err
			}
			ids, err := restoreSetID(gctx, src, dst, task.rel)
			if err != nil {
				return err
			}
			results[i] = ids
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	// a folder's protections and times after everything in it
	for _, rel := range metaAfter {
		if err := a.copyMetadata(ctx, src, dst, srcTop, dstTop, rel, false); err != nil {
			return nil, err
		}
	}
	var found []setID
	for _, ids := range results {
		found = append(found, ids...)
	}
	slices.SortFunc(found, func(a, b setID) int { return strings.Compare(a.path, b.path) })
	return found, nil
}

func dirEntryCount(root *os.Root, name string) int {
	f, err := root.Open(name)
	if err != nil {
		return 0
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return 0
	}
	return len(names)
}

func dirNames(root *os.Root, name string) ([]string, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// copyProgress counts the System copy in bytes: ditto's lines of finished files, and the kit's list of the source's files
// with their sizes (hard links once). Without that list the copy has no total, and so no fraction.
// copyProgress counts the System copy by the space its volume uses, against the bytes the kit's inventory lists: no
// line per file from ditto, and nothing to look up for each one.
type copyProgress struct {
	rep         *work.Report
	volume      string
	base, total int64
}

var sha256Text = regexp.MustCompile(`^[0-9a-f]{64}$`)

// copyProgress reads the kit's inventory of the System image, when it has one, checked as golden-layout.py checks it, for
// a copy onto the volume mounted at VOLUME.
func (a *assembler) copyProgress(rep *work.Report, volume string) (*copyProgress, error) {
	c := a.config
	if c.CopyInventory == "" {
		return nil, nil
	}
	data, err := os.ReadFile(c.CopyInventory)
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(data)
	record, _ := v.(*pyjson.Object)
	bad := func(why string) (*copyProgress, error) { return nil, errors.New(why) }
	if n, _ := record.Get("format").(json.Number); err != nil || record == nil || n.String() != "1" {
		return bad("invalid copy inventory format")
	}
	if !sha256Text.MatchString(c.CopySHA256) || record.Str("image_sha256") != c.CopySHA256 {
		return bad("copy inventory image differs")
	}
	entries := record.Obj("entries")
	if entries == nil {
		return bad("missing copy inventory entries")
	}
	p := &copyProgress{rep: rep, volume: volume}
	sizes := map[int64]int64{}
	files := 0
	for name, v := range entries.All() {
		pair, _ := v.([]any)
		if name == "" || strings.HasPrefix(name, "/") || slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return s == "" || s == "." || s == ".." }) {
			return bad("invalid copy inventory path")
		}
		if len(pair) != 2 {
			return bad("invalid copy inventory entry")
		}
		var n [2]int64
		for i := range n {
			num, ok := pair[i].(json.Number)
			if n[i], err = num.Int64(); !ok || err != nil || n[i] < 0 {
				return bad("invalid copy inventory entry")
			}
		}
		if size, ok := sizes[n[0]]; ok && size != n[1] {
			return bad("conflicting copy inventory hardlink")
		}
		sizes[n[0]] = n[1]
		files++
	}
	for _, size := range sizes {
		p.total += size
	}
	listed, _ := record.Get("files").(json.Number)
	total, _ := record.Get("bytes").(json.Number)
	if listed.String() != fmt.Sprint(files) || total.String() != fmt.Sprint(p.total) {
		return bad("copy inventory totals differ")
	}
	rep.Phase("copying", p.total)
	return p, nil
}

// used is what the volume holds now, in bytes.
func (p *copyProgress) used() int64 {
	var st unix.Statfs_t
	if unix.Statfs(p.volume, &st) != nil {
		return 0
	}
	return int64(st.Blocks-st.Bfree) * int64(st.Bsize)
}

// watch reports the copy once a second until the function it gives is called with whether the copy succeeded.
func (p *copyProgress) watch() func(bool) {
	if p == nil {
		return func(bool) {}
	}
	p.base = p.used()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				p.rep.Set(min(max(p.used()-p.base, 0), p.total-1), p.total)
			}
		}
	}()
	return func(ok bool) {
		close(stop)
		<-done
		if ok {
			p.rep.Set(p.total, p.total)
		}
	}
}

// The link every macOS System has to its OS cryptex, and the attribute that makes it one.
const altPath = "System/Cryptexes/OS"

// altName is a variable for the tests: only root can set this attribute.
var altName = "com.apple.fs.altlink"

// altlinkState is the cryptex link as it is: grouping must not change it.
type altlinkState struct {
	inode, device uint64
	target, value string
}

func altlink(root *os.Root) (altlinkState, error) {
	n, err := vol.At(root, altPath)
	if err != nil {
		return altlinkState{}, err
	}
	defer n.Close()
	st, err := n.Lstat()
	if err != nil {
		return altlinkState{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return altlinkState{}, errors.New("OS cryptex path must be a symlink")
	}
	target, err := root.Readlink(altPath)
	if err != nil {
		return altlinkState{}, err
	}
	value, err := n.Xattr(altName)
	if err != nil {
		return altlinkState{}, err
	}
	return altlinkState{inode: st.Ino, device: uint64(st.Dev), target: target, value: hex.EncodeToString(value)}, nil
}

// copyAltlink gives the System's OS cryptex link the target and the attribute the source's has. An attribute that is there
// is never replaced: it has to be the same. The container is read before and after and must not have changed.
func (a *assembler) copyAltlink(ctx context.Context, src, dst *os.Root) error {
	from, err := vol.At(src, altPath)
	if err != nil {
		return err
	}
	defer from.Close()
	target, err := src.Readlink(altPath)
	if err != nil {
		return err
	}
	value, err := from.Xattr(altName)
	if err != nil {
		return fmt.Errorf("the source's OS cryptex link has no %s: %w", altName, err)
	}
	state, err := a.topology(ctx, "")
	if err != nil {
		return err
	}
	if !state.ungrouped() {
		return errors.New("System must be sole and ungrouped")
	}
	if err := dst.MkdirAll(path.Dir(altPath), 0o755); err != nil {
		return err
	}
	if _, err := dst.Lstat(altPath); errors.Is(err, fs.ErrNotExist) {
		if err := dst.Symlink(target, altPath); err != nil {
			return err
		}
	}
	if got, err := dst.Readlink(altPath); err != nil || got != target {
		return errors.New("existing OS link differs")
	}
	to, err := vol.At(dst, altPath)
	if err != nil {
		return err
	}
	defer to.Close()
	current, err := to.Xattr(altName)
	switch {
	case errors.Is(err, unix.ENOATTR): // only this: a read that was refused is never taken for a missing attribute
		if err := to.Setxattr(altName, value, true); err != nil {
			return fmt.Errorf("the OS cryptex link's %s could not be set: %w", altName, err)
		}
	case err != nil:
		return err
	case string(current) != string(value):
		return errors.New("existing OS altlink differs")
	}
	if err := copyLinkMeta(src, dst, dst.Name(), altPath); err != nil {
		return err
	}
	now, err := altlink(dst)
	if err != nil {
		return err
	}
	if now.target != target || now.value != hex.EncodeToString(value) {
		return errors.New("altlink readback differs")
	}
	again, err := a.topology(ctx, "")
	if err != nil {
		return err
	}
	if !again.equal(state) {
		return errors.New("System topology changed during seed")
	}
	return nil
}

var volumeDevice = regexp.MustCompile(`^(disk[0-9]+)s([0-9]+)$`)

// groupData makes the Data volume and puts it into one group with System, with every check of golden-layout.py group around
// the one change: before it exactly the pair with the roles System and Data, in no group, Data unmounted; after it the
// same pair with the same UUIDs, both in the group whose UUID is Data's, and the OS cryptex link unchanged (inode, target,
// bytes). diskutil has no working way to do it: addVolume -groupWith fails as root too (-69624).
func (a *assembler) groupData(ctx context.Context) error {
	alone, err := a.topology(ctx, "")
	if err != nil {
		return err
	}
	if !alone.ungrouped() {
		return errors.New("pair must be ungrouped")
	}
	if err := a.plainVolume(ctx, "data", a.config.Name+" - Data", "D"); err != nil {
		return err
	}
	data := a.devices["data"]
	before, err := a.topology(ctx, data)
	if err != nil {
		return err
	}
	if !before.ungrouped() {
		return errors.New("pair must be ungrouped")
	}
	if before.container != alone.container || before.system != alone.system || before.volumes[before.system] != alone.volumes[alone.system] {
		return errors.New("the System volume is another one than before Data was made")
	}
	dst, err := a.root(ctx, "system")
	if err != nil {
		return err
	}
	original, err := altlink(dst)
	if err != nil {
		return err
	}
	argv := []string{a.build.VolGroup, before.container}
	for _, device := range []string{before.system, data} {
		m := volumeDevice.FindStringSubmatch(device)
		if m == nil || m[1] != before.container {
			return errors.New("volume index outside explicit container")
		}
		argv = append(argv, m[2])
	}
	expected := before.volumes[data].uuid
	said, err := a.cmd.call(ctx, Call{Argv: argv, Env: map[string]string{"PATH": toolPath, "LC_ALL": "C"}, Capture: true})
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(string(said)); expected == "" || !strings.EqualFold(got, expected) {
		return fmt.Errorf("the volume group is %q and has to be Data's UUID %q", got, expected)
	}
	after, err := a.topology(ctx, data)
	if err != nil {
		return err
	}
	for k, v := range before.volumes {
		v.group = expected
		before.volumes[k] = v
	}
	if !upperGroups(after).equal(before) {
		return fmt.Errorf("group/volume readback differs: System is in %q, Data in %q, not in %q",
			after.volumes[before.system].group, after.volumes[data].group, expected)
	}
	now, err := altlink(dst)
	if err != nil {
		return err
	}
	if now != original {
		return errors.New("altlink inode, target or bytes changed during grouping")
	}
	a.group = expected
	return nil
}

func upperGroups(s topologyState) topologyState {
	out := topologyState{container: s.container, system: s.system, volumes: map[string]volumeState{}}
	for k, v := range s.volumes {
		v.group = strings.ToUpper(v.group)
		out.volumes[k] = v
	}
	return out
}

// groupVolumes makes Data in a group with System, then Preboot, Recovery and VM, mounts them and the ESP, and writes the
// volumes' UUIDs where the recipes read them.
func (a *assembler) groupVolumes(ctx context.Context, _ *work.Report) error {
	if err := a.groupData(ctx); err != nil {
		return err
	}
	if err := a.mount(ctx, "data"); err != nil {
		return err
	}
	for _, v := range []struct{ key, name, role string }{{"preboot", "Preboot", "B"}, {"recovery", "Recovery", "R"}, {"vm", "VM", "V"}} {
		if err := a.plainVolume(ctx, v.key, v.name, v.role); err != nil {
			return err
		}
	}
	for _, key := range []string{"preboot", "recovery"} {
		if err := a.mount(ctx, key); err != nil {
			return err
		}
	}
	a.setDevice("esp", espDevice(a.target))
	if err := a.mount(ctx, "esp"); err != nil {
		return err
	}
	text := ""
	for _, v := range uuidVariables {
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", a.devices[v.key])
		if err != nil {
			return err
		}
		uuid := info.Str("VolumeUUID")
		if uuid == "" || (a.uuids[v.key] != "" && !strings.EqualFold(uuid, a.uuids[v.key])) {
			return fmt.Errorf("the %s volume's UUID is %q now and was %q when it was made", v.key, uuid, a.uuids[v.key])
		}
		a.uuids[v.key] = uuid
		a.environment[v.variable] = uuid
		text += v.variable + "=" + shellQuote(uuid) + "\n"
	}
	a.environment["GRP"] = a.group
	text += "GRP=" + shellQuote(a.group) + "\nNAME=" + shellQuote(a.config.Name) + "\n"
	return os.WriteFile(filepath.Join(a.work, "uuids.env"), []byte(text), 0o644)
}
