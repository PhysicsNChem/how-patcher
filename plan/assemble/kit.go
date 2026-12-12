package assemble

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/disk/vol"
)

// The relocatable kit (release/kit.py): KIT/kit.json holds the assembler's configuration with two placeholders instead
// of absolute paths, and names no target. Render adds either the raw image LOCAL/target.img or the whole disk to erase.
const (
	Schema   = 1
	kitToken = "${KIT}"
	// localToken stands for a writable folder on a disk the assembly does not erase: its copies of the source, Python,
	// hooks and posts, and its work folder.
	localToken = "${LOCAL}"
)

// Kit is a staged kit, read and not yet rendered.
type Kit struct {
	Dir    string
	config *pyjson.Object
}

// ReadKit reads DIR/kit.json. A link in its place is not followed.
func ReadKit(dir string) (*Kit, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%s has no kit.json: %w", dir, err)
	}
	defer root.Close()
	f, err := vol.OpenPlain(root, "kit.json")
	if err != nil {
		return nil, fmt.Errorf("%s has no kit.json: %w", dir, err)
	}
	defer f.Close()
	data, err := vol.ReadAll(f, 64<<20)
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(data)
	if err != nil {
		return nil, fmt.Errorf("kit.json is not JSON: %w", err)
	}
	top, _ := v.(*pyjson.Object)
	if n, _ := top.Get("schema").(json.Number); top == nil || n.String() != "1" {
		return nil, fmt.Errorf("kit.json schema %s, this hao reads %d", pyjson.Dumps(top.Get("schema"), -1, false), Schema)
	}
	if top.Obj("config") == nil {
		return nil, errors.New("kit.json has no configuration")
	}
	return &Kit{Dir: dir, config: top.Obj("config")}, nil
}

// Rendering is where a kit is assembled and into what.
type Rendering struct {
	Local string // a writable folder outside the kit, on a disk the assembly does not erase
	// Disk is the whole disk to erase ("disk0"); empty: the raw image LOCAL/target.img.
	Disk        string
	ConfirmDisk string // the disk's name once more, as the person typed it
	Policy      engine.Policy
	// Identity is the disk as it was when the person confirmed it.
	Identity *engine.Identity
	// NoCryptexCache drops the kit's cryptex cache: an assembly nobody collects would only write the sealed images into
	// the kit.
	NoCryptexCache bool
	// Finish names the steps (FinishKinds) this Mac leaves to the target. Only for an image.
	Finish []string
}

// Render is the configuration for this kit assembling in r.Local (kit.py render).
func (k *Kit) Render(r Rendering) (*Config, error) {
	kit, local := trimDir(k.Dir), trimDir(r.Local)
	if local == kit || strings.HasPrefix(local, kit+"/") {
		return nil, fmt.Errorf("LOCAL %s is inside the kit %s; the kit is read-only to the assembly", local, kit)
	}
	config := mapStrings(k.config, false, func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, localToken, local), kitToken, kit)
	}).(*pyjson.Object)
	if r.NoCryptexCache {
		config.Del("cryptex_cache")
	}
	switch {
	case r.Disk != "":
		if r.ConfirmDisk == "" {
			return nil, errors.New("a disk target needs the disk's name again as its confirmation")
		}
		policy := r.Policy
		if policy == "" {
			policy = engine.Internal
		}
		if policy != engine.Internal && policy != engine.External {
			return nil, fmt.Errorf("disk policy %q: internal or external", policy)
		}
		config.Set("disk", r.Disk).Set("confirm_disk", r.ConfirmDisk).Set("disk_policy", string(policy))
		if r.Identity != nil {
			config.Set("disk_identity", identityJSON(*r.Identity))
		}
	case r.Identity != nil:
		return nil, errors.New("a disk identity needs a disk")
	default:
		config.Set("image", local+"/target.img")
	}
	if len(r.Finish) > 0 {
		if r.Disk != "" {
			return nil, errors.New("finish steps are for an image file: an assembly onto a disk finishes there")
		}
		config.Set("finish", toList(r.Finish))
	}
	rendered, err := newConfig(config)
	if err != nil {
		return nil, err
	}
	rendered.kitDir = k.Dir
	return rendered, nil
}

func trimDir(p string) string {
	if p = strings.TrimRight(p, "/"); p == "" {
		return "/"
	}
	return p
}

func toList(s []string) []any {
	a := make([]any, len(s))
	for i, x := range s {
		a[i] = x
	}
	return a
}

// identityJSON is tools/hao disks.identity()'s object.
func identityJSON(id engine.Identity) *pyjson.Object {
	parts := slices.Clone(id.Partitions)
	slices.Sort(parts)
	var bus any
	if id.Bus != "" {
		bus = id.Bus
	}
	return pyjson.New().Set("media", id.Media).Set("size", id.Size).Set("bus", bus).Set("path", id.Path).Set("partitions", toList(parts))
}

// ParseIdentity reads a disk identity as hao writes it for --disk-identity: exactly its five keys.
func ParseIdentity(data []byte) (*engine.Identity, error) {
	v, err := pyjson.Decode(data)
	o, _ := v.(*pyjson.Object)
	if err != nil || o == nil {
		return nil, errors.New("not a disk identity (bus, media, partitions, path, size)")
	}
	return identityOf(o)
}

func identityOf(o *pyjson.Object) (*engine.Identity, error) {
	keys := slices.Sorted(slices.Values(o.Keys()))
	if !slices.Equal(keys, []string{"bus", "media", "partitions", "path", "size"}) {
		return nil, errors.New("not a disk identity (bus, media, partitions, path, size)")
	}
	id := &engine.Identity{Media: o.Str("media"), Bus: o.Str("bus"), Path: o.Str("path")}
	if n, ok := o.Get("size").(json.Number); ok {
		id.Size, _ = n.Int64()
	} else if n, ok := o.Get("size").(int64); ok {
		id.Size = n
	}
	for _, p := range o.List("partitions") {
		s, ok := p.(string)
		if !ok {
			return nil, errors.New("not a disk identity: a partition is no text")
		}
		id.Partitions = append(id.Partitions, s)
	}
	slices.Sort(id.Partitions)
	return id, nil
}

// Hook is a recipe of the set's oclp-hook stage. Script is its src/kc-hook.sh (legacy kits); Folder is its staged
// directory for native Go steps.
type Hook struct {
	Name   string `json:"name"`
	Script string `json:"kc_hook"`
	Folder string `json:"folder,omitempty"`
}

// Post is a recipe of the post stage, run after the snapshot with the System read-only.
type Post struct {
	Name   string `json:"name"`
	Script string `json:"script"`
	Folder string `json:"folder"`
}

// Hardware is OCLP's hardware overlay: the kit's program that applies it, and the overlay.
type Hardware struct {
	Tool     string `json:"tool"`
	Artifact string `json:"artifact"`
}

// Overlays is the overlay plan, optional patches.haop pack, and the kit's program that installs a recipe's files from it.
type Overlays struct {
	Plan      string `json:"plan"`
	Files     string `json:"files"`
	Pack      string `json:"pack,omitempty"`
	Installer string `json:"installer"`
	Livepatch string `json:"livepatch"`
}

// Config is golden-image.py's configuration, rendered for one run. Its JSON is the same file.
type Config struct {
	kitDir string // the directory checked when building from ReadKit.Render
	raw    *pyjson.Object

	Work           string            `json:"work"`
	Image          string            `json:"image"`
	Disk           string            `json:"disk"`
	ConfirmDisk    string            `json:"confirm_disk"`
	DiskPolicy     string            `json:"disk_policy"`
	SizeBytes      int64             `json:"size_bytes"`
	Name           string            `json:"name"`
	Python         string            `json:"python"`
	LayoutHelper   string            `json:"layout_helper"`
	PristineScript string            `json:"pristine_script"`
	KDKPreparer    string            `json:"kdk_preparer"`
	Payload        string            `json:"payload"`
	Kernel         string            `json:"kernel"`
	KDK            string            `json:"kdk"`
	FL             string            `json:"fl"`
	VolGroup       string            `json:"volgroup,omitempty"`
	DonorTool      string            `json:"donor_tool"`
	Donors         map[string]string `json:"donors"`
	ESP            string            `json:"esp"`
	Hardware       *Hardware         `json:"hardware"`
	Hooks          []Hook            `json:"hooks"`
	Posts          []Post            `json:"posts"`
	Environment    map[string]string `json:"environment"`
	Overlays       *Overlays         `json:"overlays"`
	Schema3        *Schema3Config    `json:"schema3,omitempty"`
	CryptexCache    string            `json:"cryptex_cache"`
	CacheFamily     string            `json:"cache_family"`
	CacheHook       string            `json:"cache_rebuild_hook"`
	AOTWorkerPath   string            `json:"aot_worker,omitempty"`
	AOTWorkerSHA256 string            `json:"aot_worker_sha256,omitempty"`
	AOTCPU          string            `json:"aot_cpu,omitempty"`
	Declared        string            `json:"declared"`
	CopyInventory  string            `json:"copy_inventory"`
	CopySHA256     string            `json:"copy_image_sha256"`
	Finish         []string          `json:"finish"`

	Identity   *engine.Identity `json:"-"`
	donorOrder []string
}

// ParseConfig reads a rendered configuration (LOCAL/config.json), Python's or this program's.
func ParseConfig(data []byte) (*Config, error) {
	v, err := pyjson.Decode(data)
	o, _ := v.(*pyjson.Object)
	if err != nil || o == nil {
		return nil, errors.New("the configuration is not a JSON object")
	}
	return newConfig(o)
}

func newConfig(raw *pyjson.Object) (*Config, error) {
	c := &Config{raw: raw}
	if err := json.Unmarshal(pyjson.Dumps(raw, -1, false), c); err != nil {
		return nil, fmt.Errorf("the kit's configuration cannot be read: %w", err)
	}
	c.raw = raw
	if c.Work == "" || c.Name == "" {
		return nil, errors.New("the kit's configuration names no work folder or no volume name")
	}
	if id := raw.Obj("disk_identity"); id != nil {
		var err error
		if c.Identity, err = identityOf(id); err != nil {
			return nil, err
		}
	}
	if d := raw.Obj("donors"); d != nil {
		c.donorOrder = d.Keys()
	}
	return c, nil
}

// JSON is the configuration as kit.py writes LOCAL/config.json.
func (c *Config) JSON() []byte { return append(pyjson.Dumps(c.raw, 2, false), '\n') }

// with is the configuration with KEY set to VALUE.
func (c *Config) with(key string, value any) *Config {
	raw := pyjson.Clone(c.raw).(*pyjson.Object)
	raw.Set(key, value)
	n, err := newConfig(raw)
	if err != nil {
		panic("a fault in hao: " + err.Error())
	}
	n.kitDir = c.kitDir
	return n
}

// WriteConfig writes the configuration to the new file PATH, never through a file or link that is there: root reads it.
func (c *Config) WriteConfig(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(c.JSON())
	return errors.Join(err, f.Close())
}

// sources are the folders and files the build reads or writes outside the target: none may be on a disk it erases.
func (c *Config) sources() []string {
	paths := []string{c.Work, c.Python, c.Payload, c.Kernel, c.KDK, c.FL, c.ESP, c.DonorTool, c.AOTWorkerPath}
	for _, k := range c.donorOrder {
		paths = append(paths, c.Donors[k])
	}
	if c.Hardware != nil {
		paths = append(paths, c.Hardware.Artifact)
	}
	if c.Schema3 != nil {
		paths = append(paths, c.Schema3.Plan, c.Schema3.PatchesDir, c.Schema3.RepoRoot, c.Schema3.StockDir)
		for _, p := range c.Schema3.Artifacts {
			paths = append(paths, p)
		}
		for _, p := range c.Schema3.Generated {
			paths = append(paths, p)
		}
	}
	var out []string
	for _, p := range paths {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// openNew makes the new file PATH, never through a file or link that is there.
func openNew(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
}
