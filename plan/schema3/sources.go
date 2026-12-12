package schema3

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// TargetSourceResolver optionally extends SourceResolver so directory-backed
// "artifact:<row>" references without an explicit subpath can resolve against
// the install target path (e.g. <base>/<to>, <base>/replace/<to>, <base>/<basename(to)>).
type TargetSourceResolver interface {
	ResolveFor(from, to string) ([]byte, error)
}

// ResolvedDir describes an ancestor directory's permissions and ownership preserved from an archive.
type ResolvedDir struct {
	Path  string
	Mode  uint32
	Owner string
}

// ResolvedFile carries resolved file bytes plus optional archive-derived metadata.
type ResolvedFile struct {
	Data  []byte
	Mode  uint32
	Owner string
	Dirs  []ResolvedDir
}

// MetadataSourceResolver optionally extends SourceResolver so archive-backed sources
// (e.g. "artifact:<row>/<archive.tar>!<member>") preserve tar file and directory modes and ownership.
type MetadataSourceResolver interface {
	ResolveMetaFor(from, to string) (ResolvedFile, error)
}

// ArchiveSourceResolver optionally resolves "artifact:<row>/<archive>!<member>"
// references to the local on-disk archive path and member path (for ditto/cpio unpacks).
type ArchiveSourceResolver interface {
	ArchivePath(from string) (archivePath, member string, ok bool)
}

// SourceChecker optionally verifies that a schema: 3 "from" reference can be resolved
// without reading entire file contents into memory (used by build preflight).
type SourceChecker interface {
	CheckFor(from, to string) error
}

// DirSourceResolver optionally resolves a directory-backed schema: 3 "from" reference
// (for tree: true installs such as kext bundles) to a local on-disk directory path.
type DirSourceResolver interface {
	ResolveDir(from string) (string, error)
}

// KitSource resolves schema: 3 "from" URIs against staged kit directories,
// repository files, input artifact rows (including "archive.tar!member"),
// donors, and generated outputs.
type KitSource struct {
	// RepoRoot resolves "file:<rel>" references (confined via os.OpenRoot).
	RepoRoot string
	// Artifacts maps input row name (e.g. "hd4000_planes") to its local file or directory path.
	Artifacts map[string]string
	// Donors maps donor name (e.g. "tahoe", "kdk", "oclp") to its local root directory.
	Donors map[string]string
	// Generated maps generator/patch name to its local output directory.
	Generated map[string]string
	// Fallback is consulted if none of the structured roots match.
	Fallback SourceResolver

	tarMu    sync.Mutex
	tarCache map[string]*tarArchiveIndex
}

type tarEntryMeta struct {
	data []byte
	mode uint32
	uid  int
	gid  int
}

type tarArchiveIndex struct {
	files map[string]tarEntryMeta
	dirs  map[string]tarEntryMeta
}

// Resolve fetches raw bytes for a schema: 3 "from" reference.
func (k *KitSource) Resolve(from string) ([]byte, error) {
	return k.ResolveFor(from, "")
}

// ArchivePath returns the local on-disk path and member path for "artifact:<row>/<arch>!<member>".
func (k *KitSource) ArchivePath(from string) (string, string, bool) {
	scheme, rest, ok := strings.Cut(from, ":")
	if !ok || scheme != "artifact" {
		return "", "", false
	}
	row, sub, hasSub := strings.Cut(rest, "/")
	if !hasSub {
		return "", "", false
	}
	archRel, member, hasBang := strings.Cut(sub, "!")
	if !hasBang {
		return "", "", false
	}
	base, found := k.Artifacts[row]
	if !found {
		return "", "", false
	}
	clean := strings.TrimLeft(filepath.ToSlash(archRel), "/")
	if err := CheckRelPath(clean); err != nil {
		return "", "", false
	}
	return filepath.Join(base, filepath.FromSlash(clean)), member, true
}

// ResolveFor fetches raw bytes for a schema: 3 "from" reference, using target path TO
// when a directory-backed artifact row has no explicit subpath.
func (k *KitSource) ResolveFor(from, to string) ([]byte, error) {
	rf, err := k.ResolveMetaFor(from, to)
	if err != nil {
		return nil, err
	}
	return rf.Data, nil
}

// ResolveMetaFor fetches raw bytes and any archive-derived mode/ownership metadata for a schema: 3
// "from" reference, using target path TO when resolving directory-backed or archive-backed rows.
func (k *KitSource) ResolveMetaFor(from, to string) (ResolvedFile, error) {
	scheme, rest, ok := strings.Cut(from, ":")
	if !ok || rest == "" {
		return ResolvedFile{}, fmt.Errorf("malformed source reference %q", from)
	}
	switch scheme {
	case "file":
		if k.RepoRoot == "" {
			break
		}
		data, err := readConfined(k.RepoRoot, rest)
		return ResolvedFile{Data: data}, err
	case "artifact":
		row, sub, hasSub := strings.Cut(rest, "/")
		base, found := k.Artifacts[row]
		if !found {
			break
		}
		if !hasSub {
			st, err := os.Stat(base)
			if err != nil {
				return ResolvedFile{}, err
			}
			if !st.IsDir() {
				data, err := os.ReadFile(base)
				return ResolvedFile{Data: data}, err
			}
			if to != "" {
				cleanTo := strings.TrimLeft(filepath.ToSlash(to), "/")
				for _, cand := range []string{cleanTo, "replace/" + cleanTo, "payload/" + cleanTo, path.Base(cleanTo)} {
					if data, rerr := readConfined(base, cand); rerr == nil {
						return ResolvedFile{Data: data}, nil
					}
				}
			}
			return ResolvedFile{}, fmt.Errorf("artifact %s (%s) is a directory and has no entry for %q", row, base, to)
		}
		if archRel, member, hasBang := strings.Cut(sub, "!"); hasBang {
			return k.readTarMemberCached(base, row, archRel, member, to)
		}
		data, err := readConfined(base, sub)
		return ResolvedFile{Data: data}, err
	case "donor", "tahoe", "oclp", "opencore", "apple":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Donors[key]; ok && hasSub {
			if data, err := readConfined(base, sub); err == nil {
				return ResolvedFile{Data: data}, nil
			}
		}
		if base, ok := k.Donors[scheme]; ok {
			if data, err := readConfined(base, rest); err == nil {
				return ResolvedFile{Data: data}, nil
			}
			// OCLP hardware artifacts place files under payload/<release>/<rel>.
			if scheme == "oclp" {
				if entries, err := os.ReadDir(filepath.Join(base, "payload")); err == nil {
					for _, e := range entries {
						if !e.IsDir() {
							continue
						}
						if data, rerr := readConfined(filepath.Join(base, "payload", e.Name()), rest); rerr == nil {
							return ResolvedFile{Data: data}, nil
						}
					}
				}
			}
		}
	case "generated":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Generated[key]; ok && hasSub {
			data, err := readConfined(base, sub)
			return ResolvedFile{Data: data}, err
		}
	}
	if k.Fallback != nil {
		if mr, ok := k.Fallback.(MetadataSourceResolver); ok {
			return mr.ResolveMetaFor(from, to)
		}
		data, err := k.Fallback.Resolve(from)
		return ResolvedFile{Data: data}, err
	}
	return ResolvedFile{}, fmt.Errorf("source %q could not be resolved", from)
}

func (k *KitSource) readTarMemberCached(base, row, archRel, member, to string) (ResolvedFile, error) {
	cacheKey := base + "\x00" + archRel
	k.tarMu.Lock()
	if k.tarCache == nil {
		k.tarCache = map[string]*tarArchiveIndex{}
	}
	idx, ok := k.tarCache[cacheKey]
	k.tarMu.Unlock()
	if !ok {
		archBytes, err := readConfined(base, archRel)
		if err != nil {
			return ResolvedFile{}, fmt.Errorf("artifact %s archive %s: %w", row, archRel, err)
		}
		parsed, err := indexTarBytes(archBytes)
		if err != nil {
			return ResolvedFile{}, fmt.Errorf("artifact %s archive %s: %w", row, archRel, err)
		}
		k.tarMu.Lock()
		k.tarCache[cacheKey] = parsed
		idx = parsed
		k.tarMu.Unlock()
	}
	want := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(member, "/")), "/")
	entry, found := idx.files[want]
	if !found {
		return ResolvedFile{}, fmt.Errorf("tar member %q not found", member)
	}
	rf := ResolvedFile{
		Data: entry.data,
		Mode: entry.mode,
	}
	if entry.uid >= 0 && entry.gid >= 0 {
		rf.Owner = fmt.Sprintf("%d:%d", entry.uid, entry.gid)
	}
	// Preserve ancestor directory permissions and ownership from the tar when installing
	// to the same relative path recorded in the archive.
	cleanTo := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(filepath.ToSlash(to), "/")), "/")
	if to == "" || cleanTo == want {
		parts := strings.Split(path.Dir(want), "/")
		var prefix string
		for _, seg := range parts {
			if seg == "" || seg == "." {
				continue
			}
			if prefix == "" {
				prefix = seg
			} else {
				prefix += "/" + seg
			}
			if d, ok := idx.dirs[prefix]; ok {
				rd := ResolvedDir{Path: prefix, Mode: d.mode}
				if d.uid >= 0 && d.gid >= 0 {
					rd.Owner = fmt.Sprintf("%d:%d", d.uid, d.gid)
				}
				rf.Dirs = append(rf.Dirs, rd)
			}
		}
	}
	return rf, nil
}

func indexTarBytes(tarData []byte) (*tarArchiveIndex, error) {
	out := &tarArchiveIndex{
		files: map[string]tarEntryMeta{},
		dirs:  map[string]tarEntryMeta{},
	}
	tr := tar.NewReader(bytes.NewReader(tarData))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(hdr.Name, "./")), "/")
		if name == "" || name == "." {
			continue
		}
		mode := uint32(hdr.Mode) & 0o7777
		switch hdr.Typeflag {
		case tar.TypeDir:
			if mode == 0 {
				mode = 0o755
			}
			out.dirs[name] = tarEntryMeta{mode: mode, uid: hdr.Uid, gid: hdr.Gid}
		case tar.TypeReg, 0:
			if mode == 0 {
				mode = 0o644
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			out.files[name] = tarEntryMeta{data: b, mode: mode, uid: hdr.Uid, gid: hdr.Gid}
		}
	}
}

func readConfined(rootDir, rel string) ([]byte, error) {
	clean := strings.TrimLeft(filepath.ToSlash(rel), "/")
	if err := CheckRelPath(clean); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.ReadFile(clean)
}

func statConfined(rootDir, rel string) error {
	clean := strings.TrimLeft(filepath.ToSlash(rel), "/")
	if err := CheckRelPath(clean); err != nil {
		return err
	}
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer r.Close()
	st, err := r.Stat(clean)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%s is a directory, not a file", clean)
	}
	return nil
}

// CheckFor verifies that a schema: 3 "from" reference resolves cleanly against k without
// reading full file contents into memory (for regular files). Tar archive members are verified
// against the tar index; CPIO archives are checked for archive presence on disk.
func (k *KitSource) CheckFor(from, to string) error {
	scheme, rest, ok := strings.Cut(from, ":")
	if !ok || rest == "" {
		return fmt.Errorf("malformed source reference %q", from)
	}
	switch scheme {
	case "file":
		if k.RepoRoot == "" {
			break
		}
		return statConfined(k.RepoRoot, rest)
	case "artifact":
		row, sub, hasSub := strings.Cut(rest, "/")
		base, found := k.Artifacts[row]
		if !found {
			break
		}
		if !hasSub {
			st, err := os.Stat(base)
			if err != nil {
				return err
			}
			if !st.IsDir() {
				return nil
			}
			if to != "" {
				cleanTo := strings.TrimLeft(filepath.ToSlash(to), "/")
				for _, cand := range []string{cleanTo, "replace/" + cleanTo, "payload/" + cleanTo, path.Base(cleanTo)} {
					if statConfined(base, cand) == nil {
						return nil
					}
				}
			}
			return fmt.Errorf("artifact %s (%s) is a directory and has no entry for %q", row, base, to)
		}
		if archRel, member, hasBang := strings.Cut(sub, "!"); hasBang {
			if strings.HasSuffix(archRel, ".cpio") {
				return statConfined(base, archRel)
			}
			_, err := k.readTarMemberCached(base, row, archRel, member, to)
			return err
		}
		return statConfined(base, sub)
	case "donor", "tahoe", "oclp", "opencore", "apple":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Donors[key]; ok && hasSub {
			if statConfined(base, sub) == nil {
				return nil
			}
		}
		if base, ok := k.Donors[scheme]; ok {
			if statConfined(base, rest) == nil {
				return nil
			}
			if scheme == "oclp" {
				if entries, err := os.ReadDir(filepath.Join(base, "payload")); err == nil {
					for _, e := range entries {
						if !e.IsDir() {
							continue
						}
						if statConfined(filepath.Join(base, "payload", e.Name()), rest) == nil {
							return nil
						}
					}
				}
			}
		}
	case "generated":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Generated[key]; ok && hasSub {
			return statConfined(base, sub)
		}
	}
	if k.Fallback != nil {
		if sc, ok := k.Fallback.(SourceChecker); ok {
			return sc.CheckFor(from, to)
		}
		_, err := k.Fallback.Resolve(from)
		return err
	}
	return fmt.Errorf("source %q could not be resolved", from)
}

func statDirConfined(rootDir, rel string) (string, error) {
	clean := strings.TrimLeft(filepath.ToSlash(rel), "/")
	if err := CheckRelPath(clean); err != nil {
		return "", err
	}
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer r.Close()
	st, err := r.Stat(clean)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", clean)
	}
	return filepath.Join(rootDir, filepath.FromSlash(clean)), nil
}

// ResolveDir resolves a directory-backed schema: 3 "from" reference (for tree: true installs)
// to a confined local directory path.
func (k *KitSource) ResolveDir(from string) (string, error) {
	scheme, rest, ok := strings.Cut(from, ":")
	if !ok || rest == "" {
		return "", fmt.Errorf("malformed source reference %q", from)
	}
	switch scheme {
	case "file":
		if k.RepoRoot != "" {
			return statDirConfined(k.RepoRoot, rest)
		}
	case "artifact":
		row, sub, hasSub := strings.Cut(rest, "/")
		if base, found := k.Artifacts[row]; found {
			if !hasSub {
				st, err := os.Stat(base)
				if err != nil {
					return "", err
				}
				if !st.IsDir() {
					return "", fmt.Errorf("artifact %s (%s) is not a directory", row, base)
				}
				return base, nil
			}
			return statDirConfined(base, sub)
		}
	case "donor", "tahoe", "oclp", "opencore", "apple":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Donors[key]; ok && hasSub {
			if dir, err := statDirConfined(base, sub); err == nil {
				return dir, nil
			}
		}
		if base, ok := k.Donors[scheme]; ok {
			if dir, err := statDirConfined(base, rest); err == nil {
				return dir, nil
			}
			if scheme == "oclp" {
				if entries, err := os.ReadDir(filepath.Join(base, "payload")); err == nil {
					for _, e := range entries {
						if !e.IsDir() {
							continue
						}
						if dir, rerr := statDirConfined(filepath.Join(base, "payload", e.Name()), rest); rerr == nil {
							return dir, nil
						}
					}
				}
			}
		}
	case "generated":
		key, sub, hasSub := strings.Cut(rest, "/")
		if base, ok := k.Generated[key]; ok && hasSub {
			return statDirConfined(base, sub)
		}
	}
	if k.Fallback != nil {
		if dr, ok := k.Fallback.(DirSourceResolver); ok {
			return dr.ResolveDir(from)
		}
	}
	return "", fmt.Errorf("directory source %q could not be resolved", from)
}
