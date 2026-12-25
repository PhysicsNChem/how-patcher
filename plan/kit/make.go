// Package kit stages the files from which hao assembles an installation.
package kit

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/disk/dmg"
	diskimg "github.com/lythka/hao/disk/image"
	planjobs "github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/kit/files"
	"github.com/lythka/hao/plan/place"
	"github.com/lythka/hao/plan/recipe"
)

// Config describes a signed assembly and the local tree of checked input rows.
// The destination's parent must exist. The destination is published once.
type Config struct {
	Top, Assembly, Out string
	Rows               *place.Tree
	InPlace            string            // the checked userspace row already on the installer drive
	Digests            map[string]string // release recipe digests, for MANIFEST.txt
	AOTWorker          string            // optional prebuilt aot-worker executable path
}
type assembly struct {
	Schema                       int
	Target, Name, OCLP, OpenCore string
	Golden                       string `json:"golden_build"`
	Donor                        string `json:"donor_build"`
	Set                          string `json:"patch_set"`
	Size                         int64  `json:"size_bytes"`
	Inputs                       map[string]string
	Skip                         []string `json:"skip_optional"`
	CacheHook                    string   `json:"cache_rebuild_hook"`
}
type target struct {
	Model    string
	Composed bool
	EFI      map[string]any `json:"efi_build"`
	Facts    struct {
		GPU      []string `json:"gpu"`
		Firmware string   `json:"firmware"`
	} `json:"facts"`
	HardwareProfile struct {
		CPU struct {
			Flags []string `json:"flags"`
			Leafs []string `json:"leafs"`
		} `json:"cpu"`
	} `json:"oclp_hardware_profile"`
}
type rowFlight struct {
	done chan struct{}
	path string
	err  error
}

type maker struct {
	Config
	ctx                              context.Context
	rep                              *work.Report
	temp, share, targetPath, setPath string
	a                                assembly
	target                           target
	tree                             *recipe.Tree
	plan                             *recipe.Plan
	buildsMu                         sync.Mutex
	builds                           map[string]string
	checkedMu                        sync.Mutex
	checked                          map[string]string
	clones                           map[string]string
	flights                          map[string]*rowFlight
	knownMu                          sync.Mutex
	known                            map[files.InodeKey]string
	schema3Artifacts                 map[string]string
	schema3Generated                 map[string]string
	hasSchema3Files                  bool
	aotWorkerSHA256                  string
	kdk, revision, psp               string
}

func read(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0644)
}
func plain(s string) bool { return s != "" && filepath.Base(s) == s && s != "." && s != ".." }

func Make(ctx context.Context, rep *work.Report, c Config) (err error) {
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = context.Cause(ctx)
			return
		}
		if err != nil {
			err = &work.Stop{What: "The installation files could not be put together", Why: err.Error(), Left: "No finished kit was added", Do: []string{"Check the installation files and try again."}, Err: err}
		}
	}()
	if rep == nil {
		return errors.New("kit staging requires a running installer step")
	}
	m := &maker{Config: c, ctx: ctx, rep: rep, checked: map[string]string{}, clones: map[string]string{}, builds: map[string]string{}, flights: map[string]*rowFlight{}, known: map[files.InodeKey]string{}, schema3Artifacts: map[string]string{}, schema3Generated: map[string]string{}}
	runSpan := func(name string, fn func() error) func(context.Context, planjobs.Budget) error {
		return func(ctx context.Context, _ planjobs.Budget) error {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if m.rep != nil {
				return m.rep.Span("kit:"+name, fn)
			}
			return fn()
		}
	}
	tasks := []planjobs.Task{
		{
			ID: "kit:plan", Outputs: []string{"kit:plan"}, CPU: 1, Weight: 0.5,
			Run: runSpan("Planning", m.prepare),
		},
		{
			ID: "kit:donors", Inputs: []string{"kit:plan"}, Outputs: []string{"kit:donors"}, CPU: 2, Disk: planjobs.DiskMed, Weight: 3.0,
			Run: runSpan("Preparing inputs", m.donorInputs),
		},
		{
			ID: "kit:kdk", Inputs: []string{"kit:plan"}, Outputs: []string{"kit:kdk"}, CPU: 4, Disk: planjobs.DiskMed, Weight: 8.5,
			Run: runSpan("Expanding KDK", m.expandKDK),
		},
		{
			ID: "kit:recipes", Inputs: []string{"kit:plan"}, Outputs: []string{"kit:recipes"}, CPU: 4, Disk: planjobs.DiskHigh, Weight: 12.0,
			Run: runSpan("Staging recipes", m.stageRecipes),
		},
		{
			ID: "kit:opencore", Inputs: []string{"kit:plan"}, Outputs: []string{"kit:esp"}, CPU: 1, Disk: planjobs.DiskLow, Weight: 0.5,
			Run: runSpan("Making startup files", m.openCore),
		},
		{
			ID: "kit:manifest", Inputs: []string{"kit:donors", "kit:kdk", "kit:recipes"}, Outputs: []string{"kit:manifest"}, CPU: 1, Weight: 0.2,
			Run: runSpan("Writing recipe manifest", m.writeManifest),
		},
		{
			ID: "kit:overlays", Inputs: []string{"kit:donors", "kit:kdk", "kit:recipes"}, Outputs: []string{"kit:overlays"}, CPU: 4, Disk: planjobs.DiskHigh, Weight: 8.0,
			Run: runSpan("Making overlays", m.overlays),
		},
		{
			ID: "kit:config", Inputs: []string{"kit:manifest", "kit:esp", "kit:overlays"}, Outputs: []string{"kit:config"}, CPU: 1, Weight: 0.1,
			Run: runSpan("Writing the configuration", m.configuration),
		},
		{
			ID: "kit:record", Inputs: []string{"kit:config"}, Outputs: []string{"kit:recorded"}, CPU: 8, Disk: planjobs.DiskHigh, Weight: 22.0,
			Run: runSpan("Recording checksums", func() error {
				return files.RecordWithOptions(m.ctx, m.rep, m.share, files.RecordOptions{
					InPlace: m.InPlace,
					Clones:  m.clones,
					Known:   m.known,
				})
			}),
		},
	}
	return m.publishSchedule(tasks)
}

// Publish only after every scheduled task and the removal of all intermediate files.
func (m *maker) publishSchedule(tasks []planjobs.Task) (err error) {
	if _, err := os.Lstat(m.Out); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s already exists", m.Out)
	}
	parent := filepath.Dir(m.Out)
	if err := files.OthersCanChange(m.ctx, parent, true); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, ".stage-kit-")
	if err != nil {
		return err
	}
	if m.rep != nil {
		m.rep.UndoAt(work.UndoTemp, "removing kit staging files", func(context.Context) error { return place.RemovePrivate(dir) })
	}
	defer func() { err = errors.Join(err, place.RemovePrivate(dir)) }()
	m.share = filepath.Join(dir, "share")
	m.temp = filepath.Join(dir, "work")
	if err := os.Mkdir(m.temp, 0700); err != nil {
		return err
	}
	if m.rep != nil {
		m.rep.Phases(len(tasks))
	}
	if err := planjobs.Schedule(m.ctx, tasks, planjobs.Pool{CPU: max(4, runtime.GOMAXPROCS(0)), DiskIO: 4}); err != nil {
		return err
	}
	if err := place.RemovePrivate(m.temp); err != nil {
		return err
	}
	if err := context.Cause(m.ctx); err != nil {
		return err
	}
	return unix.RenamexNp(m.share, m.Out, unix.RENAME_EXCL)
}

func (m *maker) resolve() error {
	if err := read(m.Assembly, &m.a); err != nil {
		return err
	}
	a := m.a
	if a.Name == "" || a.Schema != 1 || !plain(a.Golden) || !plain(a.Donor) || !plain(a.Target) || !plain(a.Set) || a.Size <= 0 {
		return errors.New("the assembly has an unknown schema, target, patch set, build or size")
	}
	tree, err := recipe.Open(m.Top)
	if err != nil {
		return err
	}
	m.tree = tree
	m.targetPath = tree.TargetPath(a.Target)
	m.setPath = tree.SetPath(a.Set)
	if err := read(m.targetPath, &m.target); err != nil {
		return err
	}
	locks := filepath.Join(m.Top, "release", "inputs")
	slices.Sort(m.a.Skip)
	m.a.Skip = slices.Compact(m.a.Skip)
	m.plan, err = tree.Plan(m.ctx, m.setPath, m.targetPath, a.Golden+"/"+a.Donor, recipe.PlanOptions{
		Locks: []string{
			filepath.Join(locks, "golden", a.Golden),
			filepath.Join(locks, a.Donor),
			filepath.Join(locks, "common"),
		},
		Skip: m.a.Skip, Count: m.count,
	})
	return err
}

func (m *maker) prepare() error {
	if m.Rows == nil {
		return errors.New("the input rows are missing")
	}
	if err := m.resolve(); err != nil {
		return err
	}
	a := m.a
	if m.target.Composed {
		return errors.New("the composed target needs a reviewed OpenCore configuration record")
	}
	if m.target.Model == "" || m.target.EFI == nil {
		return errors.New("the target does not define its model and startup files")
	}
	sets, err := m.tree.HardwareSets(m.targetPath)
	if err != nil {
		return err
	}
	if (len(sets) > 0) != (a.Inputs["hardware"] != "") {
		return errors.New("the hardware input differs from the target's selected patch sets")
	}
	for _, n := range []string{"native", "extensions", "boot", "driverkit", "recovery"} {
		if !plain(a.Inputs[n]) {
			return fmt.Errorf("missing donor row for %s", n)
		}
	}
	for _, f := range []string{"assembly-source", "assembly-inputs", "hooks", "post", "kdk", "pristine"} {
		if err := os.MkdirAll(m.at(f), 0755); err != nil {
			return err
		}
	}
	p := m.plan
	if err := os.WriteFile(m.at("optional.json"), p.Record(m.a.Skip), 0644); err != nil {
		return err
	}
	p.Steps = slices.DeleteFunc(p.Steps, func(s recipe.Step) bool { return s.Stage == "recovery" })
	if len(p.Steps) < 2 || !slices.Contains(p.Steps[0].Inputs, "darwin27_kernel") || !slices.Contains(p.Steps[1].Inputs, "golden_gate_userspace") {
		return errors.New("the set must start with the kernel and userspace payload steps")
	}
	post := false
	for _, s := range p.Steps {
		if !plain(s.Name) || s.Stage != "post" && (s.Stage != "oclp-hook" || post) {
			return fmt.Errorf("unexpected recipe or stage order at %s", s.Name)
		}
		post = s.Stage == "post"
		for _, r := range s.Inputs {
			if !plain(r) {
				return fmt.Errorf("invalid input row %q", r)
			}
		}
	}
	return os.WriteFile(m.at("patches.txt"), []byte(p.Text()), 0644)
}
func (m *maker) at(s ...string) string { return filepath.Join(m.share, filepath.Join(s...)) }
func (m *maker) count(n int64) {
	if m.rep != nil {
		m.rep.Add(n)
	}
}
func (m *maker) command(name string, args ...string) error {
	cmd := exec.CommandContext(m.ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(name), err, strings.TrimSpace(string(out)))
	}
	return nil
}
func (m *maker) copy(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return m.command("/usr/bin/ditto", src, dst)
}
func (m *maker) row(n string) (place.Row, error) {
	r, ok := m.Rows.Find(n)
	if !ok {
		return r, fmt.Errorf("no input row %s", n)
	}
	return r, nil
}
func (m *maker) take(n string) (string, error) {
	if !plain(n) {
		return "", fmt.Errorf("invalid input row %q", n)
	}
	m.checkedMu.Lock()
	if p, ok := m.checked[n]; ok {
		m.checkedMu.Unlock()
		return p, nil
	}
	if f, ok := m.flights[n]; ok {
		m.checkedMu.Unlock()
		<-f.done
		return f.path, f.err
	}
	f := &rowFlight{done: make(chan struct{})}
	m.flights[n] = f
	m.checkedMu.Unlock()

	r, err := m.row(n)
	var p string
	if err == nil {
		parent := filepath.Join(m.temp, "rows", n)
		if err = os.MkdirAll(parent, 0700); err == nil {
			p = filepath.Join(parent, filepath.Base(r.Path))
			err = recipe.StageRow(m.ctx, m.Top, r, p, m.count)
		}
	}
	m.checkedMu.Lock()
	delete(m.flights, n)
	if err == nil {
		m.checked[n] = p
	}
	f.path, f.err = p, err
	close(f.done)
	m.checkedMu.Unlock()
	return p, err
}

func (m *maker) stage(n, dst string) error {
	r, err := m.row(n)
	if err != nil {
		return err
	}
	for {
		m.checkedMu.Lock()
		src, have := m.checked[n]
		flight := m.flights[n]
		if !have && flight == nil {
			f := &rowFlight{done: make(chan struct{})}
			m.flights[n] = f
			m.checkedMu.Unlock()

			var stagedPath string
			var serr error
			var sums map[string]string
			if n == "golden_gate_userspace" && m.InPlace != "" {
				real, rerr := filepath.EvalSymlinks(r.Path)
				at, aerr := filepath.EvalSymlinks(m.InPlace)
				if rerr != nil {
					serr = rerr
				} else if aerr != nil {
					serr = aerr
				} else if real != at {
					serr = errors.New("the userspace input is not the row written on the drive")
				} else if sums, serr = r.At(at).CheckWithSums(m.ctx, m.count); serr == nil {
					stagedPath = at
					serr = os.Symlink(at, dst)
				}
			} else {
				sums, serr = recipe.StageRowWithSums(m.ctx, m.Top, r, dst, m.count)
				if serr == nil {
					stagedPath = dst
				}
			}
			if serr == nil && len(sums) > 0 {
				m.recordKnown(stagedPath, sums)
			}
			m.checkedMu.Lock()
			delete(m.flights, n)
			if serr == nil {
				m.checked[n] = stagedPath
			}
			f.path, f.err = stagedPath, serr
			close(f.done)
			m.checkedMu.Unlock()
			return serr
		}
		m.checkedMu.Unlock()
		if !have {
			<-flight.done
			if flight.err != nil {
				return flight.err
			}
			continue
		}
		if n == "golden_gate_userspace" && m.InPlace != "" {
			return os.Symlink(src, dst)
		}
		if r.SHA256 != "-" && strings.HasPrefix(src, m.share+string(filepath.Separator)) {
			// Already staged and verified inside this run's private 0700 share folder: hard-link regular files
			// in-process (falling back to APFS clonefile) so shared multi-GB inputs share the exact same inode,
			// avoiding subprocess spawns and letting CheckKit hash each shared inode once.
			if err := linkOrCloneTree(src, dst); err != nil {
				return err
			}
			if relSrc, err1 := filepath.Rel(m.share, src); err1 == nil {
				if relDst, err2 := filepath.Rel(m.share, dst); err2 == nil {
					m.checkedMu.Lock()
					m.clones[filepath.ToSlash(relDst)] = filepath.ToSlash(relSrc)
					m.checkedMu.Unlock()
				}
			}
			return nil
		}
		if r.SHA256 != "-" {
			r = r.At(src)
		}
		sums, serr := recipe.StageRowWithSums(m.ctx, m.Top, r, dst, m.count)
		if serr == nil && len(sums) > 0 {
			m.recordKnown(dst, sums)
		}
		return serr
	}
}

// recordKnown stores verified regular-file SHA-256 digests keyed by kernel inode (dev, ino, size, mtime)
// so kit:Recording checksums and kit:Making overlays never re-hash the same private inode twice in one run.
func (m *maker) recordKnown(base string, sums map[string]string) {
	if len(sums) == 0 {
		return
	}
	entries := make(map[files.InodeKey]string, len(sums))
	for rel, sum := range sums {
		if sum == "" {
			continue
		}
		p := base
		if rel != "" {
			p = filepath.Join(base, filepath.FromSlash(rel))
		}
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Ino == 0 {
			continue
		}
		entries[files.InodeKey{Dev: st.Dev, Ino: st.Ino, Size: info.Size(), Mtime: info.ModTime().UnixNano()}] = sum
	}
	if len(entries) == 0 {
		return
	}
	m.knownMu.Lock()
	for k, v := range entries {
		m.known[k] = v
	}
	m.knownMu.Unlock()
}

func (m *maker) knownDigest(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return "", false
	}
	m.knownMu.Lock()
	sum, found := m.known[files.InodeKey{Dev: st.Dev, Ino: st.Ino, Size: info.Size(), Mtime: info.ModTime().UnixNano()}]
	m.knownMu.Unlock()
	return sum, found && sum != ""
}

func (m *maker) donorInputs() error {
	type donorJob struct{ role, row string }
	var jobs []donorJob
	for role, n := range m.a.Inputs {
		if !slices.Contains([]string{"native", "extensions", "boot", "driverkit", "recovery", "hardware"}, role) {
			return fmt.Errorf("unknown donor %q", role)
		}
		jobs = append(jobs, donorJob{role, n})
	}
	g, _ := errgroup.WithContext(m.ctx)
	g.SetLimit(min(runtime.GOMAXPROCS(0), 4))
	for _, j := range jobs {
		g.Go(func() error {
			return m.stage(j.row, m.at("assembly-inputs", j.role))
		})
	}
	g.Go(func() error {
		if err := m.stage("fl", m.at("pristine", "fl")); err != nil {
			return err
		}
		if err := os.Chmod(m.at("pristine", "fl"), 0755); err != nil {
			return err
		}
		if _, err := m.row("volgroup"); err == nil {
			if err := m.stage("volgroup", m.at("pristine", "volgroup")); err != nil {
				return err
			}
			if err := os.Chmod(m.at("pristine", "volgroup"), 0755); err != nil {
				return err
			}
		}
		oclp, err := m.take(producer.EFIOCLPSource)
		if err != nil {
			return err
		}
		return m.readOCLPMeta(oclp)
	})
	return g.Wait()
}

// buildKey parses a build string like 25G342 into a comparable (major, minor) pair.
func buildKey(build string) [2]int {
	var key [2]int
	for i, part := range regexp.MustCompile(`\d+`).FindAllString(build, -1) {
		if i < 2 {
			key[i], _ = strconv.Atoi(part)
		}
	}
	return key
}

func (m *maker) expandKDK() error {
	r, err := m.row("kdk")
	if err != nil {
		return err
	}
	v := regexp.MustCompile(`^Kernel_Debug_Kit_([\d.]+)_build_(\w+)\.dmg$`).FindStringSubmatch(filepath.Base(r.Path))
	// The KDK for a donor build may not exist yet (e.g. no KDK for 26.7.5): port forward from the
	// latest KDK at or below the donor build (25G342 serves 25G450), never from a newer one.
	if len(v) != 3 || buildKey(v[2])[0] > buildKey(m.a.Donor)[0] ||
		buildKey(v[2])[0] == buildKey(m.a.Donor)[0] && buildKey(v[2])[1] > buildKey(m.a.Donor)[1] {
		return fmt.Errorf("unknown Kernel Debug Kit for %s", m.a.Donor)
	}
	m.kdk = "KDK_" + v[1] + "_" + v[2] + ".kdk"
	outDir := m.at("kdk", m.kdk)

	cacheRoot := kdkCacheRoot(m.Top, r.SHA256)
	if cacheRoot != "" {
		entryDir := filepath.Join(cacheRoot, "kdk-"+r.SHA256)
		if _, err := os.Stat(filepath.Join(entryDir, ".ready")); err == nil {
			if err := cloneTreeAPFS(filepath.Join(entryDir, "tree"), outDir); err == nil {
				m.rep.Log(work.Info, "the Kernel Debug Kit's kernel extensions are unpacked (cached)")
				return nil
			}
			_ = os.RemoveAll(outDir)
		}
	}
	if err := os.MkdirAll(filepath.Dir(outDir), 0o755); err != nil {
		return err
	}
	partDir, err := os.MkdirTemp(filepath.Dir(outDir), ".kdk-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(partDir)
	treeDir := filepath.Join(partDir, "kdk")
	if err := dmg.MountedChecked(m.ctx, m.rep, m.temp, r.Path, r.SHA256, func(root *os.Root) error {
		_, rerr := producer.Default().Run(m.ctx, producer.OpDonorKDKExpand, producer.Request{
			Report:   m.rep,
			Views:    map[string]artifact.View{"dmg": artifact.WrapRoot("dmg", root)},
			StageDir: treeDir,
		})
		return rerr
	}); err != nil {
		return err
	}
	if err := os.Rename(treeDir, outDir); err != nil {
		return err
	}
	if cacheRoot != "" {
		saveKDKCache(cacheRoot, r.SHA256, outDir)
	}
	return nil
}

// linkOrCloneTree duplicates a read-only verified file or directory tree inside m.share by hard-linking regular files
// (so identical shared inputs keep the same inode across recipes) with APFS clonefile fallback.
func linkOrCloneTree(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if !st.IsDir() {
		if st.Mode().IsRegular() {
			if err := os.Link(src, dst); err == nil {
				return nil
			}
			return unix.Clonefile(src, dst, 0)
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(src)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		}
		return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			if err := os.Link(p, target); err == nil {
				return nil
			}
			return unix.Clonefile(p, target, 0)
		default:
			return unix.Clonefile(p, target, unix.CLONE_NOFOLLOW)
		}
	})
}

func kdkCacheRoot(top, sha string) string {
	if top == "" || len(sha) != 64 {
		return ""
	}
	tmp := filepath.Join(top, "store", "tmp")
	st, err := os.Stat(tmp)
	if err != nil || !st.IsDir() {
		return ""
	}
	return filepath.Join(tmp, "kdk-cache")
}

// cloneTreeAPFS clones directory SRC to new directory DST using APFS clonefile (0 extra blocks).
func cloneTreeAPFS(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}

func saveKDKCache(cacheRoot, sha, srcTree string) {
	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		return
	}
	finalDir := filepath.Join(cacheRoot, "kdk-"+sha)
	if _, err := os.Stat(filepath.Join(finalDir, ".ready")); err == nil {
		return
	}
	tmpDir, err := os.MkdirTemp(cacheRoot, ".kdk-tmp-")
	if err != nil {
		return
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := unix.Clonefile(srcTree, filepath.Join(tmpDir, "tree"), unix.CLONE_NOFOLLOW); err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".ready"), []byte(sha+"\n"), 0o644); err != nil {
		return
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return
	}
	ok = true
	pruneKDKCache(cacheRoot, filepath.Base(finalDir), 2)
}

func pruneKDKCache(cacheRoot, keepName string, keep int) {
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var dirs []item
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "kdk-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, item{e.Name(), info.ModTime()})
	}
	if len(dirs) <= keep {
		return
	}
	slices.SortFunc(dirs, func(a, b item) int {
		if a.name == keepName {
			return -1
		}
		if b.name == keepName {
			return 1
		}
		return cmp.Compare(b.mod.UnixNano(), a.mod.UnixNano())
	})
	for _, d := range dirs[keep:] {
		_ = os.RemoveAll(filepath.Join(cacheRoot, d.name))
	}
}

func (m *maker) readOCLPMeta(oclp string) error {
	f, err := os.Open(oclp)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	first := true
	var constants []byte
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if first {
			first = false
			m.revision = header.PAXRecords["comment"]
			if m.a.OCLP == "" || !strings.HasPrefix(m.revision, m.a.OCLP) {
				return fmt.Errorf("the OCLP archive is for %q, expected %q", m.revision, m.a.OCLP)
			}
		}
		if strings.TrimPrefix(header.Name, "./") == "opencore_legacy_patcher/constants.py" {
			constants, err = io.ReadAll(io.LimitReader(tr, 4<<20))
			if err != nil {
				return err
			}
			break
		}
	}
	if len(constants) == 0 {
		return errors.New("the OCLP archive has no constants.py")
	}
	version := regexp.MustCompile(`patcher_support_pkg_version:\s*str\s*=\s*"([^"]+)"`).FindSubmatch(constants)
	if len(version) != 2 {
		return errors.New("the OCLP archive has no support package version")
	}
	m.psp = string(version[1])
	return nil
}
func (m *maker) openCore() error {
	record, err := m.take(producer.EFIRowName)
	if err != nil {
		return err
	}
	r, _ := m.row(producer.EFIRowName)
	base, ok := m.target.EFI["base"].(string)
	if !ok {
		base = producer.EFIBaseOCLP
	}
	name := m.target.Model
	if base == producer.EFIBaseTested {
		name = m.a.Target
	}
	settings, _ := m.target.EFI["settings"].(map[string]any)
	views := map[string]artifact.View{}
	var closers []func() error
	defer func() {
		for _, fn := range closers {
			_ = fn()
		}
	}()
	recView, err := diskimg.OpenReadOnlyView("record", filepath.Dir(record))
	if err != nil {
		return err
	}
	views["record"] = recView
	closers = append(closers, recView.Close)
	c := producer.EFIMakeSettings{
		RecordFile: filepath.Base(record),
		RecordPin:  artifact.Pin{SHA256: r.SHA256},
		Base:       base,
		Name:       name,
		Settings:   settings,
		Archives:   map[string]producer.EFIArchive{},
	}
	for id, n := range efiArchiveRows(m.a.OpenCore) {
		r, err := m.row(n)
		if err != nil {
			return err
		}
		av, err := diskimg.OpenReadOnlyView("archive:"+id, filepath.Dir(r.Path))
		if err != nil {
			return err
		}
		views["archive:"+id] = av
		closers = append(closers, av.Close)
		c.Archives[id] = producer.EFIArchive{File: filepath.Base(r.Path), Pin: artifact.Pin{SHA256: r.SHA256}}
	}
	var metadata struct {
		Builder struct {
			Revision string `json:"oclp_revision"`
		}
		Archives map[string]struct{ SHA256 string }
	}
	if err := read(record, &metadata); err != nil {
		return err
	}
	if metadata.Builder.Revision != m.a.OCLP || metadata.Archives[producer.EFIOpenCore].SHA256 != c.Archives[producer.EFIOpenCore].Pin.SHA256 {
		return errors.New("the OpenCore record names another OCLP revision or OpenCore release")
	}
	_, err = producer.Default().Run(m.ctx, producer.OpEFIMake, producer.Request{
		Report:   m.rep,
		Views:    views,
		StageDir: m.at("assembly-source", "esp"),
		Settings: c,
	})
	return err
}
