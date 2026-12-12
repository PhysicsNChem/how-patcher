// icon-cache-worker: Standard C external worker helper that produces real
// macOS IconServices v11 cache artifacts:
//   - "harvest": packages a laptop collect.sh harvest tar into icon-caches.tar
//                (Library/Caches/com.apple.iconservices.store/*.isdata + system
//                accounts' C/com.apple.iconservices/{store.index,__cache_info__})
//                plus user/store.index and user/__cache_info__, validating every
//                v11 index (header, record framing, strictly ascending bucket
//                chains) and __cache_info__ ProductBuildVersion.
//   - "patch":   reads an existing v11 store.index (or creates an empty macOS 27
//                172-byte index), appends real records and/or rehashes buckets
//                with strictly ascending chains, and writes store.index.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/producers/helpers/workerlib"
)

const (
	workerName  = "icon-cache-worker"
	workerBuild = "1"
	storePrefix = "Library/Caches/com.apple.iconservices.store"
)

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
	indexPath := s.ReqStringOr("index", "")
	buckets := uint32(s.ReqIntOr("buckets", 0))
	recSize := uint32(s.ReqIntOr("record_size", 0))
	rehashBuckets := uint32(s.ReqIntOr("rehash_buckets", 0))
	var addRecords []RecordSpec
	s.ReqJSON("records", &addRecords)
	if !s.Check() {
		return workerlib.ExitStop
	}

	switch op {
	case "harvest":
		if harvestPath == "" {
			return s.Stop("bad-request", "field", "harvest", "problem", "required for harvest operation")
		}
	case "patch":
		if indexPath == "" && buckets == 0 {
			return s.Stop("bad-request", "field", "index", "problem", "required unless buckets > 0")
		}
	default:
		return s.Stop("bad-request", "field", "operation", "problem", "must be harvest or patch")
	}

	s.Plan(
		workerlib.Phase{ID: "read", Unit: "records", Total: -1, Weight: 0.6},
		workerlib.Phase{ID: "pack", Unit: "files", Total: -1, Weight: 0.4},
	)
	if !s.ProbeWritable() {
		return workerlib.ExitStop
	}

	if op == "harvest" {
		return runHarvest(s, harvestPath, uid)
	}
	return runPatch(s, indexPath, buckets, recSize, rehashBuckets, addRecords)
}

func cacheInfoBuild(data []byte) (string, error) {
	val, _, err := coreplist.ReadPlist(data)
	if err != nil {
		return "", err
	}
	d, ok := val.(*coreplist.PlistDict)
	if !ok {
		return "", fmt.Errorf("__cache_info__ is not a plist dictionary")
	}
	v, ok := d.Get("ProductBuildVersion")
	if !ok {
		return "", fmt.Errorf("__cache_info__ missing ProductBuildVersion")
	}
	b, ok := v.(string)
	if !ok || b == "" {
		return "", fmt.Errorf("__cache_info__ ProductBuildVersion is not a string")
	}
	return b, nil
}

func runHarvest(s *workerlib.Session, harvestPath string, wantUID int) int {
	s.Phase("read")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	h, err := workerlib.OpenHarvest(harvestPath, wantUID)
	if err != nil {
		return s.Stop("input-invalid", "path", harvestPath, "reason", err.Error())
	}
	s.SetTotal(int64(len(h.Members)))

	seen := map[string]bool{}
	var tarEntries []workerlib.TarEntry
	userFiles := map[string][]byte{}
	var storeUnits, sysIndexCount, totalRecords int64

	addTar := func(e workerlib.TarEntry) {
		if seen[e.Name] {
			return
		}
		seen[e.Name] = true
		tarEntries = append(tarEntries, e)
	}

	for _, m := range h.Members {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Add(1)

		if m.Name == storePrefix || strings.HasPrefix(m.Name, storePrefix+"/") {
			if !m.Dir && !m.File {
				continue
			}
			ancs, err := h.Ancestors(m.Name, "Library/Caches")
			if err != nil {
				return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
			}
			for _, a := range ancs {
				addTar(a)
			}
			if m.File && strings.HasSuffix(m.Name, ".isdata") {
				storeUnits++
			}
			addTar(workerlib.TarEntry{
				Name: m.Name, Dir: m.Dir, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime, Data: m.Data,
			})
			continue
		}

		_, uid, rest, ok, err := h.Account(m.Name)
		if err != nil {
			return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
		}
		if !ok || (rest != "com.apple.iconservices" && !strings.HasPrefix(rest, "com.apple.iconservices/")) {
			continue
		}
		if uid == h.UID {
			if m.File && strings.Count(rest, "/") == 1 {
				_, base, _ := strings.Cut(rest, "/")
				userFiles[base] = m.Data
			}
		} else if uid < 501 && (m.Dir || m.File) {
			ancs, err := h.Ancestors(m.Name, "private/var/folders")
			if err != nil {
				return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
			}
			for _, a := range ancs {
				addTar(a)
			}
			addTar(workerlib.TarEntry{
				Name: m.Name, Dir: m.Dir, Mode: m.Mode, UID: m.UID, GID: m.GID, Mtime: m.Mtime, Data: m.Data,
			})
			if m.File && strings.HasSuffix(m.Name, "/store.index") {
				sum, err := ParseIndex(m.Data)
				if err != nil {
					return s.Stop("input-invalid", "path", m.Name, "reason", err.Error())
				}
				sysIndexCount++
				totalRecords += int64(sum.Records)
			}
			if m.File && strings.HasSuffix(m.Name, "/__cache_info__") {
				b, err := cacheInfoBuild(m.Data)
				if err != nil || b != h.Build {
					return s.Stop("input-invalid", "path", m.Name, "reason", fmt.Sprintf("__cache_info__ build %q != harvest %q", b, h.Build))
				}
			}
		}
	}

	if storeUnits == 0 {
		return s.Stop("input-invalid", "path", harvestPath, "reason", "harvest has no .isdata icon store units")
	}
	for _, req := range []string{"store.index", "__cache_info__"} {
		if _, ok := userFiles[req]; !ok {
			return s.Stop("input-invalid", "path", harvestPath, "reason", fmt.Sprintf("uid %d missing com.apple.iconservices/%s", h.UID, req))
		}
	}
	userSum, err := ParseIndex(userFiles["store.index"])
	if err != nil {
		return s.Stop("input-invalid", "path", "user/store.index", "reason", err.Error())
	}
	totalRecords += int64(userSum.Records)
	userBuild, err := cacheInfoBuild(userFiles["__cache_info__"])
	if err != nil || userBuild != h.Build {
		return s.Stop("input-invalid", "path", "user/__cache_info__", "reason", fmt.Sprintf("__cache_info__ build %q != harvest %q", userBuild, h.Build))
	}

	userNames := make([]string, 0, len(userFiles))
	for name := range userFiles {
		userNames = append(userNames, name)
	}
	sort.Strings(userNames)

	s.Phase("pack")
	s.SetTotal(int64(1 + len(userNames)))
	if s.Stopping() {
		return s.Stop("stopped")
	}

	s.Item("icon-caches.tar")
	outTar := filepath.Join(s.Out(), "icon-caches.tar")
	if err := workerlib.WritePAXTar(outTar, tarEntries); err != nil {
		return s.StopIO(outTar, err)
	}
	s.Add(1)
	if err := s.File("icon-caches.tar"); err != nil {
		return s.StopIO(outTar, err)
	}

	userDir := filepath.Join(s.Out(), "user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		return s.StopIO(userDir, err)
	}
	for _, name := range userNames {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		rel := "user/" + name
		s.Item(rel)
		dst := filepath.Join(userDir, name)
		if err := os.WriteFile(dst, userFiles[name], 0o644); err != nil {
			return s.StopIO(dst, err)
		}
		s.Add(1)
		if err := s.File(rel); err != nil {
			return s.StopIO(dst, err)
		}
	}

	s.Count("store-units", storeUnits)
	s.Count("system-indexes", sysIndexCount)
	s.Count("user-records", int64(userSum.Records))
	s.Count("record-size", int64(userSum.RecordSize))
	s.Count("records", totalRecords)
	return s.Done()
}

func runPatch(s *workerlib.Session, indexPath string, buckets, recSize, rehashBuckets uint32, addRecords []RecordSpec) int {
	s.Phase("read")
	if s.Stopping() {
		return s.Stop("stopped")
	}
	var w *IndexWriter
	var err error
	if indexPath != "" {
		raw, rerr := os.ReadFile(indexPath)
		if rerr != nil {
			return s.Stop("input-invalid", "path", indexPath, "reason", rerr.Error())
		}
		w, err = OpenIndexWriter(raw)
	} else {
		w, err = NewEmptyIndex(buckets, recSize)
	}
	if err != nil {
		return s.Stop("input-invalid", "path", indexPath, "reason", err.Error())
	}

	s.SetTotal(int64(len(addRecords)))
	for _, rec := range addRecords {
		if s.Stopping() {
			return s.Stop("stopped")
		}
		s.Item(rec.IconDigest)
		if _, err := w.Add(rec); err != nil {
			return s.Stop("bad-request", "field", "records", "problem", err.Error())
		}
		s.Add(1)
	}
	if rehashBuckets > 0 {
		if err := w.Rehash(rehashBuckets); err != nil {
			return s.Stop("bad-request", "field", "rehash_buckets", "problem", err.Error())
		}
	}

	s.Phase("pack")
	s.SetTotal(1)
	if s.Stopping() {
		return s.Stop("stopped")
	}
	outBytes, sum, err := w.Bytes()
	if err != nil {
		return s.Stop("fault", "reason", err.Error())
	}
	s.Item("store.index")
	dst := filepath.Join(s.Out(), "store.index")
	if err := os.WriteFile(dst, outBytes, 0o644); err != nil {
		return s.StopIO(dst, err)
	}
	s.Add(1)
	if err := s.File("store.index"); err != nil {
		return s.StopIO(dst, err)
	}
	s.Count("records", int64(sum.Records))
	s.Count("buckets", int64(sum.Buckets))
	s.Count("record-size", int64(sum.RecordSize))
	return s.Done()
}
