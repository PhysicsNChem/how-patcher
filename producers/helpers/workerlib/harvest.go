package workerlib

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TarEntry is one in-memory entry to write to a deterministic PAX tar archive.
type TarEntry struct {
	Name  string
	Dir   bool
	Mode  int64
	UID   int
	GID   int
	Mtime time.Time
	Data  []byte
}

// WritePAXTar writes entries sorted by Name to dstPath in deterministic PAX
// format (no uname/gname, no atime/ctime, second-precision mtime).
func WritePAXTar(dstPath string, entries []TarEntry) error {
	sorted := append([]TarEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	for _, e := range sorted {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     e.Name,
			Mode:     e.Mode & 0o7777,
			Uid:      e.UID,
			Gid:      e.GID,
			Size:     int64(len(e.Data)),
			ModTime:  e.Mtime.UTC().Truncate(time.Second),
			Format:   tar.FormatPAX,
		}
		if e.Dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = f.Close()
			return err
		}
		if !e.Dir && len(e.Data) > 0 {
			if _, err := tw.Write(e.Data); err != nil {
				_ = tw.Close()
				_ = f.Close()
				return err
			}
		}
	}
	if err := tw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// FolderMeta holds directory metadata recorded in a harvest's diag/folders.txt.
type FolderMeta struct {
	Mode  int64
	UID   int
	GID   int
	Flags string
}

// HarvestMember is one non-diag member from a collect.sh laptop harvest tar.
type HarvestMember struct {
	Name  string
	Dir   bool
	File  bool
	Mode  int64
	UID   int
	GID   int
	Mtime time.Time
	Data  []byte
}

// Harvest holds the parsed contents and diag metadata of a Data-rooted laptop
// harvest tarball produced by release/seeds/collect.sh.
type Harvest struct {
	Path     string
	Members  []HarvestMember
	Names    map[string]bool
	MaxMtime time.Time
	CacheUID map[string]int
	Folders  map[string]FolderMeta
	Build    string
	System   string
	UID      int
}

// OpenHarvest loads a collect.sh harvest tar and resolves the target user UID
// (when wantUID <= 0, requires exactly one user account with uid >= 501).
func OpenHarvest(tarPath string, wantUID int) (*Harvest, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	h := &Harvest{
		Path:     tarPath,
		Names:    map[string]bool{},
		CacheUID: map[string]int{},
		Folders:  map[string]FolderMeta{},
	}
	diag := map[string]string{}

	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read harvest tar: %w", err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(hdr.Name, "./"), "/")
		if name == "" || name == "." {
			continue
		}
		var data []byte
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			data, err = io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
		}
		if strings.HasPrefix(name, "diag/") {
			diag[name] = string(data)
			continue
		}
		isDir := hdr.Typeflag == tar.TypeDir
		isFile := hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA
		m := HarvestMember{
			Name:  name,
			Dir:   isDir,
			File:  isFile,
			Mode:  hdr.Mode,
			UID:   hdr.Uid,
			GID:   hdr.Gid,
			Mtime: hdr.ModTime.UTC().Truncate(time.Second),
			Data:  data,
		}
		h.Members = append(h.Members, m)
		h.Names[name] = true
		if m.Mtime.After(h.MaxMtime) {
			h.MaxMtime = m.Mtime
		}
	}

	cacheDirs, ok := diag["diag/cache-dirs.tsv"]
	if !ok {
		return nil, fmt.Errorf("harvest has no diag/cache-dirs.tsv")
	}
	for _, line := range strings.Split(cacheDirs, "\n") {
		uStr, cPath, hasTab := strings.Cut(line, "\t")
		if !hasTab {
			continue
		}
		u, err := strconv.Atoi(strings.TrimSpace(uStr))
		if err != nil {
			continue
		}
		h.CacheUID[strings.TrimSuffix(strings.TrimSpace(cPath), "/")] = u
	}

	foldersTxt, ok := diag["diag/folders.txt"]
	if !ok {
		return nil, fmt.Errorf("harvest has no diag/folders.txt")
	}
	for _, line := range strings.Split(foldersTxt, "\n") {
		fields := strings.SplitN(line, " ", 5)
		if len(fields) != 5 {
			continue
		}
		mode, err1 := strconv.ParseInt(fields[0], 8, 64)
		uid, err2 := strconv.Atoi(fields[1])
		gid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		h.Folders[strings.TrimSuffix(fields[4], "/")] = FolderMeta{
			Mode:  mode,
			UID:   uid,
			GID:   gid,
			Flags: fields[3],
		}
	}

	systemTxt, ok := diag["diag/system.txt"]
	if !ok {
		return nil, fmt.Errorf("harvest has no diag/system.txt")
	}
	h.System = systemTxt
	for _, line := range strings.Split(systemTxt, "\n") {
		if strings.HasPrefix(line, "BuildVersion") {
			parts := strings.Fields(line)
			if len(parts) > 0 {
				h.Build = parts[len(parts)-1]
				break
			}
		}
	}
	if h.Build == "" {
		return nil, fmt.Errorf("no BuildVersion in diag/system.txt")
	}

	userSet := map[int]bool{}
	for _, u := range h.CacheUID {
		if u >= 501 {
			userSet[u] = true
		}
	}
	var users []int
	for u := range userSet {
		users = append(users, u)
	}
	sort.Ints(users)
	if wantUID <= 0 {
		if len(users) != 1 {
			return nil, fmt.Errorf("harvest has user accounts %v; specify uid", users)
		}
		h.UID = users[0]
	} else {
		if !userSet[wantUID] {
			return nil, fmt.Errorf("uid %d has no cache folder in harvest (%v)", wantUID, users)
		}
		h.UID = wantUID
	}
	return h, nil
}

// Account returns (cacheFolder, uid, relBelowC, true) for a member under
// private/var/folders/<x>/<y>/C/... or ok=false otherwise.
func (h *Harvest) Account(name string) (cacheDir string, uid int, rest string, ok bool, err error) {
	parts := strings.Split(name, "/")
	if len(parts) < 6 || parts[0] != "private" || parts[1] != "var" || parts[2] != "folders" || parts[5] != "C" {
		return "", 0, "", false, nil
	}
	c := strings.Join(parts[:6], "/")
	u, found := h.CacheUID[c]
	if !found {
		return "", 0, "", false, fmt.Errorf("%s is in no account listed in diag/cache-dirs.tsv", name)
	}
	return c, u, strings.Join(parts[6:], "/"), true, nil
}

// Ancestors returns directory entries for path's ancestors strictly below stop,
// outermost first, using metadata from diag/folders.txt.
func (h *Harvest) Ancestors(memberPath, stop string) ([]TarEntry, error) {
	var rev []TarEntry
	q := path.Dir(memberPath)
	prefix := stop + "/"
	for q != "" && q != "." && q != stop && strings.HasPrefix(q, prefix) {
		if h.Names[q] {
			q = path.Dir(q)
			continue
		}
		meta, ok := h.Folders[q]
		if !ok {
			return nil, fmt.Errorf("no metadata for ancestor folder %s in diag/folders.txt", q)
		}
		rev = append(rev, TarEntry{
			Name:  q,
			Dir:   true,
			Mode:  meta.Mode,
			UID:   meta.UID,
			GID:   meta.GID,
			Mtime: h.MaxMtime,
		})
		q = path.Dir(q)
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

// Accounts returns sorted short names of user accounts (uid >= 501) recorded in
// diag/system.txt under "## accounts".
func (h *Harvest) Accounts() []string {
	_, after, ok := strings.Cut(h.System, "## accounts")
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(after, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		uid, err := strconv.Atoi(f[1])
		if err == nil && uid >= 501 {
			seen[f[0]] = true
		}
	}
	var out []string
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ContainsUTF16LE reports whether haystack contains needle encoded as UTF-16LE.
func ContainsUTF16LE(haystack []byte, needle string) bool {
	if needle == "" {
		return false
	}
	var buf bytes.Buffer
	buf.Grow(len(needle) * 2)
	for _, r := range needle {
		buf.WriteByte(byte(r))
		buf.WriteByte(byte(r >> 8))
	}
	return bytes.Contains(haystack, buf.Bytes())
}
