package main

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// odc cpio ("070707") entry as written by macOS ditto -c.
type cpioEntry struct {
	dev   uint64
	ino   uint64
	mode  uint64
	uid   uint64
	gid   uint64
	nlink uint64
	rdev  uint64
	mtime uint64
	name  string
	body  []byte
}

func parseCPIO(data []byte) ([]cpioEntry, error) {
	var out []cpioEntry
	i := 0
	for {
		if i+76 > len(data) {
			return nil, fmt.Errorf("truncated cpio header at byte %d", i)
		}
		h := data[i : i+76]
		if string(h[:6]) != "070707" {
			return nil, fmt.Errorf("not an odc cpio at byte %d", i)
		}
		oct := func(a, b int) (uint64, error) {
			return strconv.ParseUint(string(h[a:b]), 8, 64)
		}
		dev, err1 := oct(6, 12)
		ino, err2 := oct(12, 18)
		mode, err3 := oct(18, 24)
		uid, err4 := oct(24, 30)
		gid, err5 := oct(30, 36)
		nlink, err6 := oct(36, 42)
		rdev, err7 := oct(42, 48)
		mtime, err8 := oct(48, 59)
		namesize, err9 := oct(59, 65)
		size, err10 := oct(65, 76)
		for _, err := range []error{err1, err2, err3, err4, err5, err6, err7, err8, err9, err10} {
			if err != nil {
				return nil, fmt.Errorf("bad octal cpio field at byte %d: %w", i, err)
			}
		}
		if namesize == 0 || i+76+int(namesize)+int(size) > len(data) {
			return nil, fmt.Errorf("cpio entry out of bounds at byte %d", i)
		}
		name := string(data[i+76 : i+76+int(namesize)-1])
		body := make([]byte, size)
		copy(body, data[i+76+int(namesize):i+76+int(namesize)+int(size)])
		i += 76 + int(namesize) + int(size)
		if name == "TRAILER!!!" {
			return out, nil
		}
		out = append(out, cpioEntry{
			dev: dev, ino: ino, mode: mode, uid: uid, gid: gid,
			nlink: nlink, rdev: rdev, mtime: mtime, name: name, body: body,
		})
	}
}

func formatCPIOHeader(e cpioEntry) []byte {
	rawName := e.name + "\x00"
	return []byte(fmt.Sprintf("070707%06o%06o%06o%06o%06o%06o%06o%011o%06o%011o%s",
		e.dev, e.ino, e.mode, e.uid, e.gid, e.nlink, e.rdev, e.mtime, len(rawName), len(e.body), rawName))
}

type sortPart struct {
	name string
	ad   int // 0 for normal entry, 1 for AppleDouble ._NAME (placed after NAME and its subtree)
}

func cpioSortKey(name string) []sortPart {
	parts := strings.Split(name, "/")
	out := make([]sortPart, len(parts))
	for i, c := range parts {
		if strings.HasPrefix(c, "._") {
			out[i] = sortPart{name: c[2:], ad: 1}
		} else {
			out[i] = sortPart{name: c, ad: 0}
		}
	}
	return out
}

func lessCPIOPath(a, b string) bool {
	ka, kb := cpioSortKey(a), cpioSortKey(b)
	n := len(ka)
	if len(kb) < n {
		n = len(kb)
	}
	for i := 0; i < n; i++ {
		if ka[i].name != kb[i].name {
			return ka[i].name < kb[i].name
		}
		if ka[i].ad != kb[i].ad {
			return ka[i].ad < kb[i].ad
		}
	}
	return len(ka) < len(kb)
}

// normalizeCPIO rewrites archivePath (from ditto -c) so the same harvest
// produces identical bytes: sorted paths (with ._NAME immediately after NAME
// and its subtree), sequential inodes, dev=0, owner 0:0, harvest mtimes, and
// a 512-byte padded trailer.
func normalizeCPIO(archivePath, harvestPath string) error {
	harvestData, err := os.ReadFile(harvestPath)
	if err != nil {
		return err
	}
	harvestEntries, err := parseCPIO(harvestData)
	if err != nil {
		return fmt.Errorf("parse harvest cpio: %w", err)
	}
	times := make(map[string]uint64, len(harvestEntries))
	for _, e := range harvestEntries {
		times[e.name] = e.mtime
	}

	archData, err := os.ReadFile(archivePath)
	if err != nil {
		return err
	}
	entries, err := parseCPIO(archData)
	if err != nil {
		return fmt.Errorf("parse archive cpio: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool {
		return lessCPIOPath(entries[i].name, entries[j].name)
	})

	var out bytes.Buffer
	for ino, e := range entries {
		mtime, ok := times[e.name]
		if !ok {
			// AppleDouble ._NAME created by ditto inherits NAME's harvest mtime.
			slash := strings.LastIndexByte(e.name, '/')
			base := e.name
			head := ""
			if slash >= 0 {
				head = e.name[:slash]
				base = e.name[slash+1:]
			}
			if strings.HasPrefix(base, "._") {
				target := base[2:]
				if head != "" {
					target = head + "/" + target
				}
				mtime, ok = times[target]
			}
		}
		if !ok {
			return fmt.Errorf("%s is not in the harvest", e.name)
		}
		e.dev = 0
		e.ino = uint64(ino)
		e.uid = 0
		e.gid = 0
		e.mtime = mtime
		out.Write(formatCPIOHeader(e))
		out.Write(e.body)
	}
	out.Write(formatCPIOHeader(cpioEntry{
		ino: uint64(len(entries)), nlink: 1, name: "TRAILER!!!",
	}))
	if rem := out.Len() % 512; rem != 0 {
		out.Write(make([]byte, 512-rem))
	}
	return os.WriteFile(archivePath, out.Bytes(), 0o644)
}
