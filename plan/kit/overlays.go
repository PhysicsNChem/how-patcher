package kit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/disk/dmg"
	"github.com/lythka/hao/plan/kit/files"
	"github.com/lythka/hao/plan/schema3"
	"howett.net/plist"
)

func (m *maker) overlays() error {
	relative := filepath.Join(stepDir(m.plan.Steps[1].Stage, m.plan.Steps[1].Name, 1), "inputs", "golden_gate_userspace", "filesystem.dmg")
	dmgPath := filepath.Join(m.checked["golden_gate_userspace"], "filesystem.dmg")
	sum, haveSum := m.knownDigest(dmgPath)

	var dmgRoot *os.Root
	if !haveSum {
		var err error
		dmgRoot, err = os.OpenRoot(m.checked["golden_gate_userspace"])
		if err != nil {
			return err
		}
		defer dmgRoot.Close()
	}

	inventoryCached := haveSum && m.restoreCachedInventory(sum, m.at("copy-inventory.json"))

	var inv *inventoryData
	g, gctx := errgroup.WithContext(m.ctx)
	if !haveSum {
		g.Go(func() error {
			var derr error
			sum, derr = files.Digest(gctx, dmgRoot, "filesystem.dmg", m.rep)
			if derr == nil {
				m.recordKnown(dmgPath, map[string]string{"": sum})
			}
			return derr
		})
	}
	g.Go(func() error {
		return m.emitSchema3Plan(m.at("schema3-plan.json"))
	})
	g.Go(func() error {
		return dmg.Mounted(gctx, m.rep, m.temp, m.at(relative), func(root *os.Root) error {
			var version struct {
				Build string `plist:"ProductBuildVersion"`
			}
			b, err := root.ReadFile("System/Library/CoreServices/SystemVersion.plist")
			if err != nil {
				return err
			}
			if _, err := plist.Unmarshal(b, &version); err != nil {
				return err
			}
			if version.Build != m.a.Golden {
				return fmt.Errorf("the system image is build %s, expected %s", version.Build, m.a.Golden)
			}
			if inventoryCached {
				return nil
			}
			var ierr error
			inv, ierr = scanInventory(gctx, root)
			return ierr
		}, "-owners", "off")
	})
	if err := g.Wait(); err != nil {
		return err
	}
	if inventoryCached {
		return nil
	}
	outInv := m.at("copy-inventory.json")
	if err := writeInventory(outInv, sum, inv); err != nil {
		return err
	}
	m.saveCachedInventory(sum, outInv)
	return nil
}

func (m *maker) cachedInventoryPath(sum string) string {
	if m.Top == "" || len(sum) != 64 {
		return ""
	}
	return filepath.Join(m.Top, "store", "tmp", "copy-inventory-cache", sum+".json")
}

// restoreCachedInventory reuses a previously scanned copy-inventory.json for the exact filesystem.dmg SHA-256,
// avoiding a 517k-entry walk of the mounted DMG on repeat builds.
func (m *maker) restoreCachedInventory(sum, dst string) bool {
	src := m.cachedInventoryPath(sum)
	if src == "" {
		return false
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		return false
	}
	var hdr struct {
		Format int    `json:"format"`
		Hash   string `json:"image_sha256"`
		Files  int    `json:"files"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil || hdr.Format != 1 || hdr.Hash != sum || hdr.Files <= 0 {
		return false
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		return false
	}
	return true
}

func (m *maker) saveCachedInventory(sum, src string) {
	dst := m.cachedInventoryPath(sum)
	if dst == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".inv-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
	}
}

// emitSchema3Plan discovers categorized patches/{system,kernel,...}/*.patch.json under m.Top,
// selects the patches active for this kit's steps, and writes a digest-verified schema3-plan.json.
func (m *maker) emitSchema3Plan(dst string) error {
	patchesRoot := filepath.Join(m.Top, "patches")
	all, err := schema3.DiscoverDirs(patchesRoot, filepath.Join(m.Top, "store", "patches"))
	if err != nil || len(all) == 0 {
		return err
	}
	var ids []string
	availableRows := map[string]bool{}
	for _, s := range m.plan.Steps {
		ids = append(ids, s.Name)
		for _, r := range s.Inputs {
			availableRows[r] = true
		}
	}
	subset, err := schema3.SelectByIDs(all, ids)
	if err != nil {
		return err
	}
	if len(subset) == 0 {
		return nil
	}
	var exp, dev []string
	for _, p := range subset {
		switch p.Status {
		case delta.StatusExperimental:
			exp = append(exp, p.ID)
		case delta.StatusDev:
			dev = append(dev, p.ID)
		}
	}
	cpuFlags := append(append([]string(nil), m.target.HardwareProfile.CPU.Flags...), m.target.HardwareProfile.CPU.Leafs...)
	env := schema3.TargetEnv{
		OS:       m.a.Golden,
		Donor:    m.a.Donor,
		CPU:      "x86_64",
		CPUFlags: cpuFlags,
		Firmware: m.target.Facts.Firmware,
	}
	if len(m.target.Facts.GPU) > 0 {
		env.GPU = m.target.Facts.GPU[0]
	}
	opts := schema3.SelectOptions{
		EnableExperimental:  exp,
		IncludeDev:          dev,
		CheckWriteConflicts: true,
	}
	if len(availableRows) > 0 {
		opts.AvailableRows = availableRows
	}
	if len(producer.Default().All()) > 0 {
		opts.HasProducer = func(lateOp string) bool {
			return schema3.DefaultLateOpRegistered(producer.Default(), lateOp)
		}
	}
	plan, err := schema3.Plan(subset, env, opts)
	if err != nil {
		return err
	}
	if err := schema3.WritePlanFile(dst, plan); err != nil {
		return err
	}
	return m.stageSchema3Sources(plan)
}

// stageSchema3Sources stages every artifact:<row> and file:<rel> referenced by plan.Selected
// into the kit so assemble can resolve them via schema3.KitSource without reading outside the kit.
func (m *maker) stageSchema3Sources(plan *schema3.PlanResult) error {
	if plan == nil {
		return nil
	}
	if m.schema3Artifacts == nil {
		m.schema3Artifacts = map[string]string{}
	}
	if m.schema3Generated == nil {
		m.schema3Generated = map[string]string{}
	}
	for _, entry := range plan.Selected {
		id := entry.Patch.ID
		if producer.Default().NeedsStage(id) || producer.Default().HasHook(id) || producer.Default().HasPost(id) ||
			entry.Patch.IsDSCOnly() || entry.Patch.IsHardwareLayer() {
			// Native Go steps, OCLP hardware-layer patches, and DSC-only patches do not stage via schema3-artifacts.
			continue
		}
		for _, ins := range entry.Patch.Install {
			scheme, rest, ok := strings.Cut(ins.From, ":")
			if !ok || rest == "" {
				continue
			}
			switch scheme {
			case "artifact":
				row, _, _ := strings.Cut(rest, "/")
				if row == "" || m.schema3Artifacts[row] != "" {
					continue
				}
				if m.Rows != nil {
					if err := os.MkdirAll(m.at("schema3-artifacts"), 0o755); err != nil {
						return err
					}
					rel := filepath.Join("schema3-artifacts", row)
					if err := m.stage(row, m.at(rel)); err != nil {
						return fmt.Errorf("schema3 %s: stage artifact %s: %w", entry.Patch.ID, row, err)
					}
					m.schema3Artifacts[row] = filepath.ToSlash(rel)
				}
			case "file":
				clean := strings.TrimLeft(filepath.ToSlash(rest), "/")
				src := filepath.Join(m.Top, filepath.FromSlash(clean))
				if exists(src) {
					dst := m.at("schema3-files", filepath.FromSlash(clean))
					if !exists(dst) {
						if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
							return err
						}
						if err := m.copy(src, dst); err != nil {
							return fmt.Errorf("schema3 %s: stage file %s: %w", entry.Patch.ID, clean, err)
						}
					}
					m.hasSchema3Files = true
				}
			case "generated":
				key, _, _ := strings.Cut(rest, "/")
				if key != "" && m.builds[key] != "" {
					if rel, err := filepath.Rel(m.share, m.builds[key]); err == nil && !strings.HasPrefix(rel, "..") {
						m.schema3Generated[key] = filepath.ToSlash(rel)
					}
				}
			}
		}
		for _, lo := range entry.Patch.Late {
			if lo.Op != schema3.LateRecoveryDevSSH {
				continue
			}
			if m.Rows != nil {
				for _, row := range entry.Patch.Inputs {
					if row == "" || m.schema3Artifacts[row] != "" {
						continue
					}
					if err := os.MkdirAll(m.at("schema3-artifacts"), 0o755); err != nil {
						return err
					}
					rel := filepath.Join("schema3-artifacts", row)
					if err := m.stage(row, m.at(rel)); err != nil {
						return fmt.Errorf("schema3 %s: stage late artifact %s: %w", entry.Patch.ID, row, err)
					}
					m.schema3Artifacts[row] = filepath.ToSlash(rel)
				}
				for _, optRow := range []string{"ssdinstall", "ssdpush_agent_x86_64"} {
					if m.schema3Artifacts[optRow] != "" {
						continue
					}
					if _, ok := m.Rows.Find(optRow); !ok {
						continue
					}
					if err := os.MkdirAll(m.at("schema3-artifacts"), 0o755); err != nil {
						return err
					}
					rel := filepath.Join("schema3-artifacts", optRow)
					if err := m.stage(optRow, m.at(rel)); err != nil {
						return fmt.Errorf("schema3 %s: stage optional late artifact %s: %w", entry.Patch.ID, optRow, err)
					}
					m.schema3Artifacts[optRow] = filepath.ToSlash(rel)
				}
			}
			for _, rel := range []string{
				"patches/recovery/files/rec-dev-ssh/sshd_config",
				"patches/recovery/files/rec-dev-ssh/local.hao.dev-ssh.plist",
				"patches/recovery/files/rec-reinstall/startup-internal",
				"patches/recovery/files/rec-startup-guard/internal-esp",
			} {
				src := filepath.Join(m.Top, filepath.FromSlash(rel))
				if !exists(src) {
					continue
				}
				dst := m.at("schema3-files", filepath.FromSlash(rel))
				if !exists(dst) {
					if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
						return err
					}
					if err := m.copy(src, dst); err != nil {
						return fmt.Errorf("schema3 %s: stage late file %s: %w", entry.Patch.ID, rel, err)
					}
				}
				m.hasSchema3Files = true
			}
		}
	}
	return nil
}

type invRecord struct {
	path  string
	group int64
	size  int64
}

type inventoryData struct {
	records []invRecord
	unread  []string
	total   int64
}

// Inventory counts hardlinked files once. Groups are identifiers internal to
// this file. Assigning them in path order makes the census repeatable.
func inventory(ctx context.Context, root *os.Root, sum, out string) error {
	data, err := scanInventory(ctx, root)
	if err != nil {
		return err
	}
	return writeInventory(out, sum, data)
}

type invItem struct {
	rel    string
	isDir  bool
	unread bool
	dev    int32
	ino    uint64
	size   int64
	child  *invNode
}

type invNode struct {
	items []invItem
}

func scanInventory(ctx context.Context, root *os.Root) (*inventoryData, error) {
	top, err := root.Open(".")
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return &inventoryData{unread: []string{"."}}, nil
		}
		return nil, err
	}

	walkCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var firstErr error
	var errOnce sync.Once
	fail := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = err
			cancel(err)
		})
	}
	workers := min(runtime.GOMAXPROCS(0), 8)
	sem := make(chan struct{}, max(workers-1, 0))
	var wg sync.WaitGroup

	var walk func(dir *os.File, relDir string) (*invNode, error)
	walk = func(dir *os.File, relDir string) (*invNode, error) {
		defer dir.Close()
		if err := context.Cause(walkCtx); err != nil {
			return nil, err
		}
		names, err := dir.Readdirnames(-1)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return &invNode{items: []invItem{{rel: relDir, isDir: true, unread: true}}}, nil
			}
			return nil, err
		}
		slices.Sort(names)
		dirFd := int(dir.Fd())
		node := &invNode{items: make([]invItem, len(names))}
		type pendingDir struct {
			idx int
			sub string
			rel string
		}
		var subdirs []pendingDir
		for i, name := range names {
			if err := context.Cause(walkCtx); err != nil {
				return nil, err
			}
			rel := name
			if relDir != "." {
				rel = relDir + "/" + name
			}
			var st unix.Stat_t
			if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
					node.items[i] = invItem{rel: rel, unread: true}
					continue
				}
				return nil, &os.PathError{Op: "fstatat", Path: rel, Err: err}
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				node.items[i] = invItem{rel: rel, isDir: true}
				subdirs = append(subdirs, pendingDir{idx: i, sub: name, rel: rel})
				continue
			}
			var size int64
			if st.Mode&unix.S_IFMT == unix.S_IFREG {
				size = st.Size
			}
			node.items[i] = invItem{rel: rel, dev: st.Dev, ino: st.Ino, size: size}
		}
		for _, sd := range subdirs {
			if err := context.Cause(walkCtx); err != nil {
				return nil, err
			}
			fd, err := unix.Openat(dirFd, sd.sub, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
					node.items[sd.idx].unread = true
					continue
				}
				return nil, &os.PathError{Op: "openat", Path: sd.rel, Err: err}
			}
			child := os.NewFile(uintptr(fd), sd.sub)
			select {
			case sem <- struct{}{}:
				wg.Add(1)
				go func(idx int, f *os.File, r string) {
					defer wg.Done()
					defer func() { <-sem }()
					cn, err := walk(f, r)
					if err != nil {
						fail(err)
						return
					}
					node.items[idx].child = cn
				}(sd.idx, child, sd.rel)
			default:
				cn, err := walk(child, sd.rel)
				if err != nil {
					return nil, err
				}
				node.items[sd.idx].child = cn
			}
		}
		return node, nil
	}

	rootNode, err := walk(top, ".")
	if err != nil {
		fail(err)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}

	type inode struct {
		device int32
		number uint64
	}
	groups := map[inode]int{}
	out := &inventoryData{unread: []string{}}
	var emit func(n *invNode)
	emit = func(n *invNode) {
		if n == nil {
			return
		}
		for _, it := range n.items {
			if it.unread {
				out.unread = append(out.unread, it.rel)
				continue
			}
			if it.isDir {
				emit(it.child)
				continue
			}
			key := inode{it.dev, it.ino}
			group, ok := groups[key]
			if !ok {
				group = len(groups)
				groups[key] = group
				out.total += it.size
			}
			out.records = append(out.records, invRecord{path: it.rel, group: int64(group), size: it.size})
		}
	}
	emit(rootNode)
	slices.Sort(out.unread)
	slices.SortFunc(out.records, func(a, b invRecord) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

// writeInventory stream-writes copy-inventory.json in the exact 2-space indented format of json.MarshalIndent
// without materializing a 500k-entry map and monolithic output buffer in memory.
func writeInventory(out, sum string, data *inventoryData) error {
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 256*1024)
	var werr error
	writeStr := func(s string) {
		if werr == nil {
			_, werr = w.WriteString(s)
		}
	}
	writeBytes := func(b []byte) {
		if werr == nil {
			_, werr = w.Write(b)
		}
	}
	writeJSONStr := func(s string) {
		if werr != nil {
			return
		}
		b, err := json.Marshal(s)
		if err != nil {
			werr = err
			return
		}
		_, werr = w.Write(b)
	}
	var numBuf [32]byte
	writeInt := func(n int64) {
		writeBytes(strconv.AppendInt(numBuf[:0], n, 10))
	}

	writeStr("{\n  \"bytes\": ")
	writeInt(data.total)
	if len(data.records) == 0 {
		writeStr(",\n  \"entries\": {},\n  \"files\": 0,\n  \"format\": 1,\n  \"image_sha256\": ")
	} else {
		writeStr(",\n  \"entries\": {\n")
		for i, r := range data.records {
			if i > 0 {
				writeStr(",\n")
			}
			writeStr("    ")
			writeJSONStr(r.path)
			writeStr(": [\n      ")
			writeInt(r.group)
			writeStr(",\n      ")
			writeInt(r.size)
			writeStr("\n    ]")
		}
		writeStr("\n  },\n  \"files\": ")
		writeInt(int64(len(data.records)))
		writeStr(",\n  \"format\": 1,\n  \"image_sha256\": ")
	}
	writeJSONStr(sum)
	if len(data.unread) == 0 {
		writeStr(",\n  \"unread\": []\n}\n")
	} else {
		writeStr(",\n  \"unread\": [\n")
		for i, u := range data.unread {
			if i > 0 {
				writeStr(",\n")
			}
			writeStr("    ")
			writeJSONStr(u)
		}
		writeStr("\n  ]\n}\n")
	}
	if werr != nil {
		f.Close()
		return werr
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
