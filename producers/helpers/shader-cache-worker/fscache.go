package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// MetalOld (OCLP Metal 3802 shim) file-system shader cache binary format:
//
//   .list = u32 magic 0x18273645 | 32-byte header hash | u64 count |
//           records of 56 bytes: u64 size | u64 offset | 32-byte key | u64 flags
//   .data = blobs at 64-byte aligned offsets, each SHA-256(payload) || payload;
//           file length zero-padded to a 4096-byte multiple.
const (
	fsCacheMagic  uint32 = 0x18273645
	listHeaderLen        = 44
	listRecordLen        = 56
	dataAlign            = 64
	dataPageAlign        = 4096
)

// CacheRecord is one verified entry from a MetalOld .list/.data pair.
type CacheRecord struct {
	Key     [32]byte
	Payload []byte
	Flags   uint64
}

// ReadFSCachePair parses and verifies one MetalOld .list/.data pair.
// MetalOld updates the header's u64 count lazily, so every 56-byte record the
// file length allows is read and verified by blob SHA-256.
func ReadFSCachePair(listBytes, dataBytes []byte, verify bool) (hdrHash [32]byte, counted uint64, records []CacheRecord, rejected int, err error) {
	if len(listBytes) < listHeaderLen || binary.LittleEndian.Uint32(listBytes[:4]) != fsCacheMagic {
		return hdrHash, 0, nil, 0, fmt.Errorf("not a MetalOld cache list (bad magic or truncated header)")
	}
	copy(hdrHash[:], listBytes[4:36])
	counted = binary.LittleEndian.Uint64(listBytes[36:44])

	for off := listHeaderLen; off+listRecordLen <= len(listBytes); off += listRecordLen {
		size := binary.LittleEndian.Uint64(listBytes[off : off+8])
		dataOff := binary.LittleEndian.Uint64(listBytes[off+8 : off+16])
		var key [32]byte
		copy(key[:], listBytes[off+16:off+48])
		flags := binary.LittleEndian.Uint64(listBytes[off+48 : off+56])

		if dataOff > uint64(len(dataBytes)) || size > uint64(len(dataBytes))-dataOff || size < 32 {
			if verify {
				rejected++
				continue
			}
			return hdrHash, counted, nil, rejected, fmt.Errorf("record offset %d size %d out of bounds (%d)", dataOff, size, len(dataBytes))
		}
		blob := dataBytes[dataOff : dataOff+size]
		if verify {
			sum := sha256.Sum256(blob[32:])
			if !bytes.Equal(sum[:], blob[:32]) || flags != 0 {
				rejected++
				continue
			}
		}
		payload := make([]byte, len(blob)-32)
		copy(payload, blob[32:])
		records = append(records, CacheRecord{Key: key, Payload: payload, Flags: flags})
	}
	return hdrHash, counted, records, rejected, nil
}

// WriteFSCachePair serializes records (deduplicating keys in order) into a real
// MetalOld .list/.data pair with 64-byte aligned SHA-256-prefixed blobs and
// 4096-byte page-padded .data.
func WriteFSCachePair(hdrHash [32]byte, records []CacheRecord) (listBytes, dataBytes []byte, written int) {
	seen := make(map[[32]byte]bool, len(records))
	type rawRec struct {
		size  uint64
		off   uint64
		key   [32]byte
		flags uint64
	}
	var recs []rawRec
	var blob bytes.Buffer

	for _, r := range records {
		if seen[r.Key] {
			continue
		}
		seen[r.Key] = true
		cur := blob.Len()
		aligned := (cur + dataAlign - 1) &^ (dataAlign - 1)
		if aligned > cur {
			blob.Write(make([]byte, aligned-cur))
		}
		off := uint64(blob.Len())
		sum := sha256.Sum256(r.Payload)
		blob.Write(sum[:])
		blob.Write(r.Payload)
		recs = append(recs, rawRec{
			size:  uint64(32 + len(r.Payload)),
			off:   off,
			key:   r.Key,
			flags: 0,
		})
	}
	if rem := blob.Len() % dataPageAlign; rem != 0 {
		blob.Write(make([]byte, dataPageAlign-rem))
	}

	listBuf := make([]byte, listHeaderLen+len(recs)*listRecordLen)
	binary.LittleEndian.PutUint32(listBuf[0:4], fsCacheMagic)
	copy(listBuf[4:36], hdrHash[:])
	binary.LittleEndian.PutUint64(listBuf[36:44], uint64(len(recs)))
	for i, r := range recs {
		o := listHeaderLen + i*listRecordLen
		binary.LittleEndian.PutUint64(listBuf[o:o+8], r.size)
		binary.LittleEndian.PutUint64(listBuf[o+8:o+16], r.off)
		copy(listBuf[o+16:o+48], r.key[:])
		binary.LittleEndian.PutUint64(listBuf[o+48:o+56], r.flags)
	}
	return listBuf, blob.Bytes(), len(recs)
}

// PayloadKind classifies a MetalOld functions-cache payload.
func PayloadKind(p []byte) string {
	if len(p) >= 8 {
		a := binary.LittleEndian.Uint32(p[0:4])
		t := binary.LittleEndian.Uint32(p[4:8])
		if a == 1 {
			switch t {
			case 0:
				return "vertex"
			case 1:
				return "type1"
			case 2:
				return "fragment"
			case 3:
				return "kernel"
			}
		}
		if string(p[:8]) == "MTLPSBIN" {
			return "psbin"
		}
	}
	return "record"
}
