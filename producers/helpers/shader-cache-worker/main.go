// shader-cache-worker: Standard C external worker helper that produces real
// macOS MetalOld HD 4000 shader cache packs (data.tar holding functions.{list,data}
// and libraries.{list,data} with magic 0x18273645, 56-byte records, and 64-byte
// aligned SHA-256-prefixed blobs).
//
// Supported operations:
//   - "harvest": packages a laptop collect.sh harvest tar into data.tar
//                (system accounts' com.apple.metal/metalfe + user's com.apple.metal
//                under Library/Application Support/PerUserSeed/metal/, verifying
//                .pcm module paths and .list/.data record integrity).
//   - "merge":   merges base data.tar with additional packs and/or cross-account
//                sharing without modifying any valid baseline record, emitting
//                data.tar, added-records.json, and verification.json.
package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lythka/hao/producers/helpers/workerlib"
)

const (
	workerName    = "shader-cache-worker"
	workerBuild   = "1"
	perUserSeed   = "Library/Application Support/PerUserSeed"
	metalDirName  = "com.apple.metal"
	metalFEDir    = "com.apple.metalfe"
)

var pcmPathRe = regexp.MustCompile(`/(?:private/)?var/folders/[\w.+-]+/[\w.+-]+/C/[\w./+-]*?com\.apple\.metalfe/[A-Z0-9]+`)

func main() {
	os.Exit(run())
}

func run() int {
	s := workerlib.Begin(workerName, workerBuild)
	if s == nil {
		return workerlib.ExitStop
	}

	op := s.ReqString("operation")
	harvestPath := s.ReqStringOr("harvest", "")
	uid := int(s.ReqIntOr("uid", 0))
	basePath := s.ReqStringOr("base", "")
	additions := s.ReqStringsOr("additions")
	shareAccounts := s.ReqBoolOr("share_accounts", false)
	dropDamaged := s.ReqBoolOr("drop_damaged", false)
	if !s.Check() {
		return workerlib.ExitStop
	}

	switch op {
	case "harvest":
		if harvestPath == "" {
			return s.Stop("bad-request", "field", "harvest", "problem", "required for harvest operation")
		}
	case "merge":
		if basePath == "" {
			return s.Stop("bad-request", "field", "base", "problem", "required for merge operation")
		}
	default:
		return s.Stop("bad-request", "field", "operation", "problem", "must be harvest or merge")
	}

	s.Plan(
		workerlib.Phase{ID: "read", Unit: "records", Total: -1, Weight: 0.6},
		workerlib.Phase{ID: "pack", Unit: "files", Total: -1, Weight: 0.4},
	)
	if !s.ProbeWritable() {
		return workerlib.ExitStop
	}

	if op == "harvest" {
		return runHarvest(s, harvestPath, uid, dropDamaged)
	}
	return runMerge(s, basePath, additions, shareAccounts, dropDamaged)
}

func metalRootIndex(rest string) int {
	for i, part := range strings.Split(rest, "/") {
		if part == metalDirName || part == metalFEDir {
			return i
		}
	}
	return -1
}

func checkPCMPath(memberName string, data []byte) error {
	_, afterPriv, ok := strings.Cut(memberName, "private/")
	if !ok {
		return fmt.Errorf("%s: missing private/ prefix", memberName)
	}
	want := "/" + path.Dir(afterPriv)
	matches := pcmPathRe.FindAll(data, -1)
	found := map[string]bool{}
	for _, m := range matches {
		p := strings.Replace(string(m), "/private/var/", "/var/", 1)
		found[p] = true
	}
	if len(found) != 1 || !found[want] {
		var keys []string
		for k := range found {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return fmt.Errorf("%s records module cache path %v, not %s", memberName, keys, want)
	}
	return nil
}

func runHarvest(s *workerlib.Session, harvestPath string, wantUID int, dropDamaged bool) int {
	s.Phase("read")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	h, err := workerlib.OpenHarvest(harvestPath, wantUID)
	if err != nil {
		return s.Stop("input-invalid", "path", harvestPath, "reason", err.Error())
	}
	s.SetTotal(int64(len(h.Members)))

	byName := map[string]workerlib.TarEntry{}
	var order []string
	add := func(e workerlib.TarEntry) {
		if _, exists := byName[e.Name]; exists {
			return
		}
		byName[e.Name] = e
		order = append(order, e.Name)
	}

	var sysFiles, userFiles, skippedMetalFE int64
	for _, m := range h.Members {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Add(1)
		_, uid, rest, ok, err := h.Account(m.Name)
		if err != nil {
			return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
		}
		if !ok || (!m.Dir && !m.File) {
			continue
		}
		mIdx := metalRootIndex(rest)
		if mIdx < 0 {
			continue
		}
		parts := strings.Split(rest, "/")
		if uid < 501 {
			if m.File && strings.HasSuffix(m.Name, ".pcm") {
				if err := checkPCMPath(m.Name, m.Data); err != nil {
					return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
				}
			}
			ancs, err := h.Ancestors(m.Name, "private/var/folders")
			if err != nil {
				return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
			}
			for _, a := range ancs {
				add(a)
			}
			add(workerlib.TarEntry{
				Name: m.Name, Dir: m.Dir, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime, Data: m.Data,
			})
			if m.File {
				sysFiles++
			}
		} else if uid == h.UID {
			if parts[mIdx] == metalFEDir {
				if m.File {
					skippedMetalFE++
				}
				continue
			}
			for i := 1; i < len(parts); i++ {
				add(workerlib.TarEntry{
					Name: perUserSeed + "/metal/" + strings.Join(parts[:i], "/"),
					Dir:  true, Mode: 0o755, UID: 0, GID: 0, Mtime: h.MaxMtime,
				})
			}
			mode := int64(0o644)
			if m.Dir {
				mode = 0o755
			}
			add(workerlib.TarEntry{
				Name: perUserSeed + "/metal/" + rest,
				Dir:  m.Dir, Mode: mode, UID: 0, GID: 0, Mtime: m.Mtime, Data: m.Data,
			})
			if m.File {
				userFiles++
			}
		}
	}

	if sysFiles == 0 && userFiles == 0 {
		return s.Stop("input-invalid", "path", harvestPath, "reason", "harvest has no Metal cache files")
	}

	// Verify (and optionally clean) every MetalOld .list/.data pair.
	var totalRecords, rejectedRecords int64
	for _, name := range order {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		if !strings.HasSuffix(name, ".list") {
			continue
		}
		base := path.Base(name)
		if !strings.HasPrefix(base, "functions") && !strings.HasPrefix(base, "libraries") {
			continue
		}
		dataName := strings.TrimSuffix(name, ".list") + ".data"
		dataEntry, ok := byName[dataName]
		if !ok {
			return s.Stop("input-invalid", "path", name, "reason", "missing matching .data file")
		}
		listEntry := byName[name]
		hdrHash, _, recs, rej, err := ReadFSCachePair(listEntry.Data, dataEntry.Data, true)
		if err != nil {
			return s.Stop("input-invalid", "path", name, "reason", err.Error())
		}
		totalRecords += int64(len(recs))
		rejectedRecords += int64(rej)
		if rej > 0 && dropDamaged {
			newList, newData, _ := WriteFSCachePair(hdrHash, recs)
			listEntry.Data = newList
			dataEntry.Data = newData
			byName[name] = listEntry
			byName[dataName] = dataEntry
		}
	}

	s.Phase("pack")
	s.SetTotal(1)
	if s.Stopping() {
		return s.Stop("stopped")
	}
	entries := make([]workerlib.TarEntry, 0, len(byName))
	for _, e := range byName {
		entries = append(entries, e)
	}
	s.Item("data.tar")
	outTar := filepath.Join(s.Out(), "data.tar")
	if err := workerlib.WritePAXTar(outTar, entries); err != nil {
		return s.StopIO(outTar, err)
	}
	s.Add(1)
	if err := s.File("data.tar"); err != nil {
		return s.StopIO(outTar, err)
	}
	s.Count("system-files", sysFiles)
	s.Count("user-files", userFiles)
	s.Count("user-metalfe-skipped", skippedMetalFE)
	s.Count("records", totalRecords)
	s.Count("rejected-records", rejectedRecords)
	return s.Done()
}

type recordID struct {
	tree string
	kind string
	key  [32]byte
}

type storedRecord struct {
	payload []byte
	hdrHash [32]byte
	parent  string // directory containing the .list/.data pair
}

type addedRow struct {
	Tree          string `json:"tree"`
	Cache         string `json:"cache"`
	Key           string `json:"key"`
	Source        string `json:"source"`
	PayloadSHA256 string `json:"payload_sha256"`
	Bytes         int    `json:"bytes"`
	Kind          string `json:"kind"`
}

func readTarMap(tarPath string) (map[string]workerlib.TarEntry, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]workerlib.TarEntry{}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", tarPath, err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(hdr.Name, "./"), "/")
		if name == "" || name == "." || strings.HasPrefix(path.Base(name), "._") {
			continue
		}
		var data []byte
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			data, err = io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
		} else if hdr.Typeflag != tar.TypeDir {
			continue
		}
		out[name] = workerlib.TarEntry{
			Name:  name,
			Dir:   hdr.Typeflag == tar.TypeDir,
			Mode:  hdr.Mode,
			UID:   hdr.Uid,
			GID:   hdr.Gid,
			Mtime: hdr.ModTime.UTC().Truncate(time.Second),
			Data:  data,
		}
	}
	return out, nil
}

func pairKind(rel string) (tree, kind, parent string, ok bool) {
	if !strings.HasSuffix(rel, ".list") {
		return "", "", "", false
	}
	base := path.Base(rel)
	switch {
	case strings.HasPrefix(base, "functions"):
		kind = "functions"
	case strings.HasPrefix(base, "libraries"):
		kind = "libraries"
	default:
		return "", "", "", false
	}
	idx := strings.Index(rel, "/"+metalDirName+"/")
	if idx < 0 {
		return "", "", "", false
	}
	return rel[:idx], kind, path.Dir(rel), true
}

func inventoryTar(files map[string]workerlib.TarEntry, dropDamaged bool) (map[recordID]storedRecord, int, error) {
	var names []string
	for name := range files {
		if _, _, _, ok := pairKind(name); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	inv := map[recordID]storedRecord{}
	totalRejected := 0
	for _, listName := range names {
		tree, kind, parent, _ := pairKind(listName)
		dataName := strings.TrimSuffix(listName, ".list") + ".data"
		dataEntry, ok := files[dataName]
		if !ok {
			return nil, 0, fmt.Errorf("%s: missing matching .data", listName)
		}
		listEntry := files[listName]
		hdrHash, _, recs, rej, err := ReadFSCachePair(listEntry.Data, dataEntry.Data, true)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", listName, err)
		}
		totalRejected += rej
		if rej > 0 {
			if !dropDamaged {
				return nil, totalRejected, fmt.Errorf("%s: %d corrupt cache records", listName, rej)
			}
			newList, newData, _ := WriteFSCachePair(hdrHash, recs)
			listEntry.Data = newList
			dataEntry.Data = newData
			files[listName] = listEntry
			files[dataName] = dataEntry
		}
		for _, r := range recs {
			id := recordID{tree: tree, kind: kind, key: r.Key}
			if _, exists := inv[id]; !exists {
				inv[id] = storedRecord{payload: r.Payload, hdrHash: hdrHash, parent: parent}
			}
		}
	}
	return inv, totalRejected, nil
}

func processIdentity(tree string) string {
	parts := strings.Split(tree, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "PerUserSeed" && parts[i+1] == "metal" && i+2 < len(parts) {
			return strings.Join(parts[i+2:], "/")
		}
	}
	if len(parts) > 6 && parts[0] == "private" && parts[1] == "var" && parts[2] == "folders" && parts[5] == "C" {
		return strings.Join(parts[6:], "/")
	}
	return ""
}

func appendToTar(dst map[string]workerlib.TarEntry, parent, kind string, hdrHash [32]byte, extra []CacheRecord) error {
	if len(extra) == 0 {
		return nil
	}
	// Ensure parent directories exist inheriting UID/GID from nearest ancestor.
	var inheritUID, inheritGID int
	var inheritMtime time.Time
	for q := parent; q != "." && q != ""; q = path.Dir(q) {
		if e, ok := dst[q]; ok {
			inheritUID, inheritGID, inheritMtime = e.UID, e.GID, e.Mtime
			break
		}
	}
	parts := strings.Split(parent, "/")
	for i := 1; i <= len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		if _, ok := dst[dir]; !ok {
			dst[dir] = workerlib.TarEntry{
				Name: dir, Dir: true, Mode: 0o755, UID: inheritUID, GID: inheritGID, Mtime: inheritMtime,
			}
		}
	}

	// MetalOld enumerates NAME.list, NAME1.list, NAME2.list, ... Keep different
	// header hashes in separate pairs so every generation remains valid.
	targetList := path.Join(parent, kind+".list")
	var prior []CacheRecord
	for idx := 0; ; idx++ {
		if idx > 0 {
			targetList = path.Join(parent, fmt.Sprintf("%s%d.list", kind, idx))
		}
		existing, exists := dst[targetList]
		if !exists {
			break
		}
		existingData := dst[strings.TrimSuffix(targetList, ".list")+".data"]
		prevHdr, _, prevRecs, _, err := ReadFSCachePair(existing.Data, existingData.Data, true)
		if err != nil {
			return fmt.Errorf("read existing %s: %w", targetList, err)
		}
		if prevHdr == hdrHash {
			prior = prevRecs
			break
		}
	}
	combined := append(append([]CacheRecord(nil), prior...), extra...)
	listBytes, dataBytes, _ := WriteFSCachePair(hdrHash, combined)
	targetData := strings.TrimSuffix(targetList, ".list") + ".data"
	setFile := func(name string, b []byte) {
		e, ok := dst[name]
		if !ok {
			e = workerlib.TarEntry{Name: name, Mode: 0o644, UID: inheritUID, GID: inheritGID, Mtime: inheritMtime}
		}
		e.Dir = false
		e.Data = b
		dst[name] = e
	}
	setFile(targetList, listBytes)
	setFile(targetData, dataBytes)
	return nil
}

func runMerge(s *workerlib.Session, basePath string, additions []string, shareAccounts, dropDamaged bool) int {
	s.Phase("read")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	dst, err := readTarMap(basePath)
	if err != nil {
		return s.Stop("input-invalid", "path", basePath, "reason", err.Error())
	}
	baseline, baseDropped, err := inventoryTar(dst, dropDamaged)
	if err != nil {
		return s.Stop("input-invalid", "path", basePath, "reason", err.Error())
	}
	known := make(map[recordID]bool, len(baseline))
	for id := range baseline {
		known[id] = true
	}

	s.SetTotal(int64(len(baseline) + len(additions)))
	s.Add(int64(len(baseline)))

	var added []addedRow
	type pairBucket struct {
		tree    string
		kind    string
		hdrHash [32]byte
		parent  string
	}
	for _, addPath := range additions {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Item(filepath.Base(addPath))
		srcFiles, err := readTarMap(addPath)
		if err != nil {
			return s.Stop("input-invalid", "path", addPath, "reason", err.Error())
		}
		for name, entry := range srcFiles {
			if entry.Dir {
				if _, exists := dst[name]; !exists {
					dst[name] = entry
				}
			}
		}
		cands, _, err := inventoryTar(srcFiles, dropDamaged)
		if err != nil {
			return s.Stop("input-invalid", "path", addPath, "reason", err.Error())
		}
		var candKeys []recordID
		for id := range cands {
			candKeys = append(candKeys, id)
		}
		sort.Slice(candKeys, func(i, j int) bool {
			if candKeys[i].tree != candKeys[j].tree {
				return candKeys[i].tree < candKeys[j].tree
			}
			if candKeys[i].kind != candKeys[j].kind {
				return candKeys[i].kind < candKeys[j].kind
			}
			return string(candKeys[i].key[:]) < string(candKeys[j].key[:])
		})
		byBucket := map[pairBucket][]CacheRecord{}
		var buckets []pairBucket
		for _, id := range candKeys {
			if known[id] {
				continue
			}
			known[id] = true
			sr := cands[id]
			b := pairBucket{tree: id.tree, kind: id.kind, hdrHash: sr.hdrHash, parent: sr.parent}
			if _, ok := byBucket[b]; !ok {
				buckets = append(buckets, b)
			}
			byBucket[b] = append(byBucket[b], CacheRecord{Key: id.key, Payload: sr.payload})
			sum := sha256.Sum256(sr.payload)
			added = append(added, addedRow{
				Tree:          id.tree,
				Cache:         id.kind,
				Key:           hex.EncodeToString(id.key[:]),
				Source:        filepath.Base(addPath),
				PayloadSHA256: hex.EncodeToString(sum[:]),
				Bytes:         len(sr.payload),
				Kind:          PayloadKind(sr.payload),
			})
		}
		for _, b := range buckets {
			if err := appendToTar(dst, b.parent, b.kind, b.hdrHash, byBucket[b]); err != nil {
				return s.Stop("fault", "reason", err.Error())
			}
		}
		s.Add(1)
	}

	if shareAccounts {
		cur, _, err := inventoryTar(dst, false)
		if err != nil {
			return s.Stop("fault", "reason", err.Error())
		}
		treesByProc := map[string]map[string]bool{}
		headers := map[[2]string][32]byte{}
		for id, sr := range cur {
			if proc := processIdentity(id.tree); proc != "" {
				if treesByProc[proc] == nil {
					treesByProc[proc] = map[string]bool{}
				}
				treesByProc[proc][id.tree] = true
			}
			headers[[2]string{id.tree, id.kind}] = sr.hdrHash
		}
		var curKeys []recordID
		for id := range cur {
			curKeys = append(curKeys, id)
		}
		sort.Slice(curKeys, func(i, j int) bool {
			if curKeys[i].tree != curKeys[j].tree {
				return curKeys[i].tree < curKeys[j].tree
			}
			if curKeys[i].kind != curKeys[j].kind {
				return curKeys[i].kind < curKeys[j].kind
			}
			return string(curKeys[i].key[:]) < string(curKeys[j].key[:])
		})
		byBucket := map[pairBucket][]CacheRecord{}
		var buckets []pairBucket
		for _, id := range curKeys {
			proc := processIdentity(id.tree)
			members := treesByProc[proc]
			if len(members) < 2 {
				continue
			}
			sr := cur[id]
			var targets []string
			for t := range members {
				if t != id.tree {
					targets = append(targets, t)
				}
			}
			sort.Strings(targets)
			for _, target := range targets {
				tid := recordID{tree: target, kind: id.kind, key: id.key}
				if known[tid] {
					continue
				}
				known[tid] = true
				sub := "0_0"
				if id.kind == "libraries" {
					sub = "31001"
				}
				hdr := sr.hdrHash
				if th, ok := headers[[2]string{target, id.kind}]; ok {
					hdr = th
				}
				b := pairBucket{tree: target, kind: id.kind, hdrHash: hdr, parent: path.Join(target, metalDirName, sub)}
				if _, ok := byBucket[b]; !ok {
					buckets = append(buckets, b)
				}
				byBucket[b] = append(byBucket[b], CacheRecord{Key: id.key, Payload: sr.payload})
				sum := sha256.Sum256(sr.payload)
				added = append(added, addedRow{
					Tree:          target,
					Cache:         id.kind,
					Key:           hex.EncodeToString(id.key[:]),
					Source:        "shared-account:" + id.tree,
					PayloadSHA256: hex.EncodeToString(sum[:]),
					Bytes:         len(sr.payload),
					Kind:          PayloadKind(sr.payload),
				})
			}
		}
		for _, b := range buckets {
			if err := appendToTar(dst, b.parent, b.kind, b.hdrHash, byBucket[b]); err != nil {
				return s.Stop("fault", "reason", err.Error())
			}
		}
	}

	// Verify every baseline record survived unchanged.
	finalInv, _, err := inventoryTar(dst, false)
	if err != nil {
		return s.Stop("fault", "reason", err.Error())
	}
	for id, baseRec := range baseline {
		got, ok := finalInv[id]
		if !ok || string(got.payload) != string(baseRec.payload) {
			return s.Stop("fault", "reason", fmt.Sprintf("merge altered baseline record %s/%s", id.tree, id.kind))
		}
	}

	s.Phase("pack")
	s.SetTotal(3)
	if s.Stopping() {
		return s.Stop("stopped")
	}

	entries := make([]workerlib.TarEntry, 0, len(dst))
	for _, e := range dst {
		entries = append(entries, e)
	}
	s.Item("data.tar")
	outTar := filepath.Join(s.Out(), "data.tar")
	if err := workerlib.WritePAXTar(outTar, entries); err != nil {
		return s.StopIO(outTar, err)
	}
	s.Add(1)

	if added == nil {
		added = []addedRow{}
	}
	s.Item("added-records.json")
	addedBytes, _ := json.MarshalIndent(added, "", "  ")
	addedBytes = append(addedBytes, '\n')
	addedPath := filepath.Join(s.Out(), "added-records.json")
	if err := os.WriteFile(addedPath, addedBytes, 0o644); err != nil {
		return s.StopIO(addedPath, err)
	}
	s.Add(1)

	s.Item("verification.json")
	ver := map[string]any{
		"baseline_records": len(baseline),
		"records":          len(finalInv),
		"added_records":    len(finalInv) - len(baseline),
		"baseline_changed": 0,
		"rejected":         0,
		"baseline_dropped": baseDropped,
	}
	verBytes, _ := json.MarshalIndent(ver, "", "  ")
	verBytes = append(verBytes, '\n')
	verPath := filepath.Join(s.Out(), "verification.json")
	if err := os.WriteFile(verPath, verBytes, 0o644); err != nil {
		return s.StopIO(verPath, err)
	}
	s.Add(1)

	for _, rel := range []string{"data.tar", "added-records.json", "verification.json"} {
		if err := s.File(rel); err != nil {
			return s.StopIO(filepath.Join(s.Out(), rel), err)
		}
	}
	s.Count("baseline-records", int64(len(baseline)))
	s.Count("records", int64(len(finalInv)))
	s.Count("added-records", int64(len(finalInv)-len(baseline)))
	s.Count("rejected-records", int64(baseDropped))
	return s.Done()
}
