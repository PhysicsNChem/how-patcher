package assemble

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/plan/sys"
)

// Attempts of a volume unmount before it is forced: a Recovery's mds or fseventsd may hold a volume for a moment.
const unmountTries = 4

// unmountBackoff returns the pause after attempt TRY (1-based) fails. Fast early retries let transient mds/fseventsd
// holds clear in 250–750 ms instead of stalling several seconds at a flat interval.
func unmountBackoff(try int) time.Duration {
	switch try {
	case 1:
		return 250 * time.Millisecond
	case 2:
		return 500 * time.Millisecond
	case 3:
		return 1 * time.Second
	default:
		return 2 * time.Second
	}
}

// containerInfo is the APFS container on the target's store, as diskutil lists it now.
func (a *assembler) containerInfo(ctx context.Context) (engine.Dict, error) {
	list, err := a.cmd.plist(ctx, "diskutil", "apfs", "list", "-plist")
	if err != nil {
		return nil, err
	}
	store := storeOf(a.target)
	for _, c := range list.List("Containers") {
		row := engine.AsDict(c)
		for _, s := range row.List("PhysicalStores") {
			if engine.AsDict(s).Str("DeviceIdentifier") == store {
				return row, nil
			}
		}
	}
	return nil, fmt.Errorf("no APFS container on %s", store)
}

func volumeIDs(container engine.Dict) map[string]engine.Dict {
	out := map[string]engine.Dict{}
	for _, v := range container.List("Volumes") {
		row := engine.AsDict(v)
		out[row.Str("DeviceIdentifier")] = row
	}
	return out
}

// uuidOf is a volume's UUID in a container's list.
func uuidOf(row engine.Dict) string {
	if u := row.Str("APFSVolumeUUID"); u != "" {
		return u
	}
	return row.Str("VolumeUUID")
}

// addVolume adds one volume to the container and remembers the device and UUID it got: exactly one new volume, or it
// stops.
func (a *assembler) addVolume(ctx context.Context, key string, add func() error) error {
	info, err := a.containerInfo(ctx)
	if err != nil {
		return err
	}
	before := volumeIDs(info)
	if err := add(); err != nil {
		return err
	}
	if info, err = a.containerInfo(ctx); err != nil {
		return err
	}
	var added []engine.Dict
	for _, v := range info.List("Volumes") {
		if row := engine.AsDict(v); before[row.Str("DeviceIdentifier")] == nil {
			added = append(added, row)
		}
	}
	if len(added) != 1 {
		return fmt.Errorf("addVolume did not create exactly one %s volume", key)
	}
	a.setDevice(key, added[0].Str("DeviceIdentifier"))
	a.uuids[key] = uuidOf(added[0])
	return nil
}

func (a *assembler) plainVolume(ctx context.Context, key, name, role string) error {
	return a.addVolume(ctx, key, func() error {
		return a.cmd.run(ctx, "diskutil", "apfs", "addVolume", a.container, "APFS", name, "-role", role, "-nomount")
	})
}

func (a *assembler) mount(ctx context.Context, key string) error {
	destination := a.mounts[key]
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	var err error
	if key == "esp" {
		if a.modernDiskutil() {
			// macOS 27+ (Darwin 26+) mounts FAT through FSKit; msdosfs.kext is deprecated and refused.
			err = a.cmd.run(ctx, "diskutil", "mount", "-mountOptions", "nobrowse", "-mountPoint", destination, a.devices[key])
		} else {
			// macOS 26 Tahoe and earlier (builder VM, Recovery): direct FAT mount avoids FSKit activation timeout.
			err = a.cmd.run(ctx, "/sbin/mount_msdos", "-o", "nobrowse", a.devices[key], destination)
		}
	} else {
		err = a.cmd.run(ctx, "diskutil", "mount", "-mountOptions", "nobrowse", "-mountPoint", destination, a.devices[key])
	}
	if err != nil {
		return err
	}
	a.mounted = append(a.mounted, key)
	if key != "esp" { // FAT has no Unix ownership; diskutil returns -69860
		return a.cmd.run(ctx, "diskutil", "enableOwnership", destination)
	}
	return nil
}

func (a *assembler) mountSystemReadonly(ctx context.Context) error {
	if err := os.MkdirAll(a.mounts["system"], 0o755); err != nil {
		return err
	}
	if err := a.cmd.run(ctx, "mount", "-o", "nobrowse,rdonly", "-t", "apfs", "/dev/"+a.devices["system"], a.mounts["system"]); err != nil {
		return err
	}
	a.mounted = append(a.mounted, "system")
	return nil
}

// unmount unmounts WHAT (a mount point or a device), again after a pause while a process holds it, then forced: the
// callers mount the volume again themselves, so nothing is lost by forcing.
func (a *assembler) unmount(ctx context.Context, what string) error {
	for try := 1; try <= unmountTries; try++ {
		if err := a.cmd.run(ctx, "diskutil", "unmount", what); err == nil {
			return nil
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		a.cmd.say(fmt.Sprintf("unmount of %s refused (attempt %d of %d): the dissenter is in the line above", what, try, unmountTries))
		if err := a.build.pause(ctx, unmountBackoff(try)); err != nil {
			return err
		}
	}
	return a.cmd.run(ctx, "diskutil", "unmount", "force", what)
}

// unmountVolume unmounts KEY's volume (WHAT: its mount point or device) and forgets the mount. This program's own handle
// on the volume goes first: an open folder makes diskutil refuse, "dissented by" this program.
func (a *assembler) unmountVolume(ctx context.Context, key, what string) error {
	a.rootMu.Lock()
	if r := a.roots[key]; r != nil {
		r.Close()
		delete(a.roots, key)
	}
	a.rootMu.Unlock()
	if err := a.unmount(ctx, what); err != nil {
		return err
	}
	a.unmounted(key)
	return nil
}

// refreshMount mounts KEY where the assembler expects it: updatePreboot and bless may move or unmount this image's
// Preboot volume. The device's real mount point decides, never the folder that was used before.
func (a *assembler) refreshMount(ctx context.Context, key string) error {
	info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", a.devices[key])
	if err != nil {
		return err
	}
	actual := info.Str("MountPoint")
	if actual != "" && samePath(actual, a.mounts[key]) {
		if !slices.Contains(a.mounted, key) {
			a.mounted = append(a.mounted, key)
		}
		return nil
	}
	if actual != "" {
		if err := a.unmountVolume(ctx, key, a.devices[key]); err != nil {
			return err
		}
	}
	a.unmounted(key)
	return a.mount(ctx, key)
}

// The volumes' UUIDs in the environment of every recipe, and in WORK/uuids.env.
var uuidVariables = []struct{ key, variable string }{{"system", "SYSU"}, {"data", "DATU"}, {"preboot", "PBU"}, {"recovery", "RCU"}}

// adopt is what a resumed run does instead of layout and group-volumes: the failed run's disk, its container and volumes
// found again by their UUIDs (device numbers change across restarts), mounted as group-volumes leaves them (READONLY: the
// System read-only, as the posts mount it), and the environment the later steps read. Nothing is erased.
func (a *assembler) adopt(ctx context.Context, prior *Prior, readonly bool) error {
	return a.adoptFromDir(ctx, prior.Work, readonly)
}

// adoptFromDir attaches a.target, verifies its APFS volume UUIDs against DIR/{uuids.env,set-id.json}, mounts every
// volume, and copies the volume metadata into a.work (unless DIR is already a.work).
func (a *assembler) adoptFromDir(ctx context.Context, dir string, readonly bool) error {
	text, err := os.ReadFile(filepath.Join(dir, "uuids.env"))
	if err != nil {
		return fmt.Errorf("the failed run left no list of its volumes: %w", err)
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(text), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[k] = shellUnquote(v)
		}
	}
	setID, err := os.ReadFile(filepath.Join(dir, "set-id.json"))
	if err != nil {
		return fmt.Errorf("the failed run left no record of the System's set-ID files: %w", err)
	}
	if err := a.target.adopt(ctx, a.cmd); err != nil {
		return err
	}
	var info engine.Dict
	for try, wait := range []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second, 0} {
		info, err = a.containerInfo(ctx)
		if err == nil {
			break
		}
		if wait == 0 || try == 3 {
			return err
		}
		if perr := a.build.pause(ctx, wait); perr != nil {
			return perr
		}
	}
	clear(a.devices)
	a.deviceOrder = nil
	clear(a.uuids)
	a.container = info.Str("ContainerReference")
	volumes := volumeIDs(info)
	for _, v := range uuidVariables {
		uuid := values[v.variable]
		device := ""
		if found, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", uuid); err == nil { // an error: no volume with that UUID on this Mac
			device = found.Str("DeviceIdentifier")
		}
		if uuid == "" || volumes[device] == nil {
			return fmt.Errorf("%s volume %s is not in the container of %s: not the failed run's disk", v.key, uuid, a.target.whole())
		}
		a.setDevice(v.key, device)
		a.uuids[v.key] = uuid
		a.environment[v.variable] = uuid
	}
	for device, row := range volumes {
		if slices.Contains(row.List("Roles"), any("VM")) {
			a.setDevice("vm", device)
		}
	}
	a.setDevice("esp", espDevice(a.target))
	a.group = values["GRP"]
	a.environment["GRP"] = a.group
	for _, key := range volumeKeys {
		if key == "system" && readonly {
			err = a.mountSystemReadonly(ctx)
		} else {
			err = a.mount(ctx, key)
		}
		if err != nil {
			return err
		}
	}
	if !samePath(dir, a.work) {
		if err := os.WriteFile(filepath.Join(a.work, "uuids.env"), text, 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(a.work, "set-id.json"), setID, 0o644); err != nil {
			return err
		}
		if links, err := os.ReadFile(filepath.Join(dir, firmlinksFile)); err == nil { // the firmlinks it left to the target
			return os.WriteFile(filepath.Join(a.work, firmlinksFile), links, 0o644)
		}
	}
	return nil
}

// shellQuote is Python's shlex.quote, and shellUnquote reads it back.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '_' || r == '@' || r == '%' || r == '+' || r == '=' || r == ':' || r == ',' || r == '.' || r == '/' || r == '-' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func shellUnquote(s string) string {
	var out strings.Builder
	quote := rune(0)
	for _, r := range s {
		switch {
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case r == quote:
			quote = 0
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// root is the volume KEY, opened for this program's own reads and writes. It is opened once after the volume was checked:
// the device has the UUID the volume got when it was made and is mounted where the assembler mounted it, and what was
// opened is on that device. No path is ever joined to the mount point and used.
func (a *assembler) root(ctx context.Context, key string) (*os.Root, error) {
	a.rootMu.Lock()
	if r := a.roots[key]; r != nil {
		a.rootMu.Unlock()
		return r, nil
	}
	mounted := slices.Contains(a.mounted, key)
	device := a.devices[key]
	mountPath := a.mounts[key]
	uuid := a.uuids[key]
	a.rootMu.Unlock()
	if !mounted {
		return nil, fmt.Errorf("the %s volume is not mounted", key)
	}
	if key != "esp" { // the ESP is the target's first partition; a FAT volume has no UUID diskutil keeps
		// what is mounted at the mount point is asked, not what the device says about itself
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", mountPath)
		if err != nil {
			return nil, err
		}
		if uuid == "" || !strings.EqualFold(info.Str("VolumeUUID"), uuid) || info.Str("DeviceIdentifier") != device {
			return nil, fmt.Errorf("%s is not the %s volume this build made: %s with UUID %q is mounted there, not %s with %q",
				mountPath, key, info.Str("DeviceIdentifier"), info.Str("VolumeUUID"), device, uuid)
		}
		if at := info.Str("MountPoint"); at == "" || !samePath(at, mountPath) {
			return nil, fmt.Errorf("the %s volume is mounted at %q, not where this build mounted it", key, at)
		}
	}
	r, err := a.build.enter(mountPath, strings.TrimPrefix(device, "/dev/"))
	if err != nil {
		return nil, err
	}
	a.rootMu.Lock()
	if existing := a.roots[key]; existing != nil {
		a.rootMu.Unlock()
		r.Close()
		return existing, nil
	}
	a.roots[key] = r
	a.rootMu.Unlock()
	return r, nil
}

// enterVolume opens MOUNT, and asks what was opened which device it is on: another volume can take a path at any time.
func enterVolume(mount, device string) (*os.Root, error) {
	r, err := os.OpenRoot(mount)
	if err != nil {
		return nil, err
	}
	top, err := r.Open(".")
	if err != nil {
		r.Close()
		return nil, err
	}
	defer top.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(top.Fd()), &fs); err != nil {
		r.Close()
		return nil, err
	}
	from, on := unix.ByteSliceToString(fs.Mntfromname[:]), unix.ByteSliceToString(fs.Mntonname[:])
	if from != "/dev/"+device || !samePath(on, mount) {
		r.Close()
		return nil, fmt.Errorf("%s is mounted at %s, where this build mounted %s", from, on, device)
	}
	return r, nil
}
