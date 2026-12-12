package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
)

// macOS IconServices per-account store.index binary format (version 11):
//   Header (20 bytes, <5I): version=11, one=1, count, buckets, heapBytes
//   Bucket table (buckets * 8 bytes): <II (headOff, recSize) or (0, 0)
//   Heap (count * recSize bytes): fixed-size records (172 bytes on macOS 27,
//     152 bytes on macOS 26), padded with >= 512 KiB zero slack to a 4 KiB page.
//
// Each record (common prefix 0x00..0x98):
//   0x00: <II  selfOff, recSize
//   0x08: 16B  icon_digest UUID
//   0x18: <II  nextOff, recSize (0,0 at tail; nextOff MUST be > selfOff)
//   0x20: <I   active (1)
//   0x24: 16B  icon_digest2 UUID
//   0x34: <dddI min, w, h, scale
//   0x50: 16B  desc_digest UUID
//   0x60: 16B  unit UUID (<UUID>.isdata in Library/Caches/com.apple.iconservices.store/)
//   0x70: 40B  validation token (16B lsdb_uuid | 8B lsdb_seq | 16B resource_uuid)
//   0x98: 20B  macOS 27 extension (present when recSize == 172)
const (
	indexVersion    uint32 = 11
	indexHeaderSize        = 20
	recordSize26           = 152
	recordSize27           = 172
	indexSlack             = 512 * 1024
	indexPageSize          = 4096
)

// Constant-valid token (+[NSData _is_validToken], 40 bytes):
// 16 zero bytes + 8 0xff bytes + UUID("04B370B7-9573-3078-A49C-8AB0C5BEF265").
var validToken = [40]byte{
	0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0x04, 0xb3, 0x70, 0xb7, 0x95, 0x73, 0x30, 0x78,
	0xa4, 0x9c, 0x8a, 0xb0, 0xc5, 0xbe, 0xf2, 0x65,
}

// IndexSummary summarizes a validated IconServices v11 store.index.
type IndexSummary struct {
	Version    uint32 `json:"version"`
	Records    uint32 `json:"records"`
	Buckets    uint32 `json:"buckets"`
	Heap       uint32 `json:"heap"`
	RecordSize uint32 `json:"record_size"`
	Reachable  int    `json:"reachable"`
}

func bucketOf(uuidBytes []byte, buckets uint32) uint32 {
	lo := binary.LittleEndian.Uint64(uuidBytes[0:8])
	hi := binary.LittleEndian.Uint64(uuidBytes[8:16])
	return uint32((lo ^ hi) % uint64(buckets))
}

func parseUUID(s string) ([16]byte, error) {
	var out [16]byte
	clean := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(clean) != 32 {
		return out, fmt.Errorf("invalid UUID %q", s)
	}
	b, err := hex.DecodeString(clean)
	if err != nil {
		return out, fmt.Errorf("invalid UUID %q: %w", s, err)
	}
	copy(out[:], b)
	return out, nil
}

// ParseIndex validates a macOS IconServices v11 store.index, including header,
// record bounds, self-offset framing, and strictly ascending bucket chains.
func ParseIndex(data []byte) (IndexSummary, error) {
	if len(data) < indexHeaderSize {
		return IndexSummary{}, fmt.Errorf("icon index shorter than 20-byte header (%d bytes)", len(data))
	}
	version := binary.LittleEndian.Uint32(data[0:4])
	one := binary.LittleEndian.Uint32(data[4:8])
	count := binary.LittleEndian.Uint32(data[8:12])
	buckets := binary.LittleEndian.Uint32(data[12:16])
	heap := binary.LittleEndian.Uint32(data[16:20])

	if version != indexVersion || one != 1 {
		return IndexSummary{}, fmt.Errorf("not a version 11 store.index (version=%d one=%d)", version, one)
	}
	if buckets == 0 {
		return IndexSummary{}, fmt.Errorf("icon index has 0 buckets")
	}
	base := uint64(indexHeaderSize) + uint64(buckets)*8
	if base+uint64(heap) > uint64(len(data)) {
		return IndexSummary{}, fmt.Errorf("icon index truncated: need %d bytes, have %d", base+uint64(heap), len(data))
	}

	var recSize uint32
	if count > 0 {
		if heap%count != 0 {
			return IndexSummary{}, fmt.Errorf("icon index heap %d is not a multiple of %d records", heap, count)
		}
		recSize = heap / count
		if recSize < recordSize26 {
			return IndexSummary{}, fmt.Errorf("icon index record size %d < %d", recSize, recordSize26)
		}
	} else if heap != 0 {
		return IndexSummary{}, fmt.Errorf("icon index has 0 records but non-zero heap %d", heap)
	}

	nextOf := make(map[uint32][2]uint32, count)
	for off := uint32(0); off < heap; off += recSize {
		r := data[base+uint64(off) : base+uint64(off)+uint64(recSize)]
		selfOff := binary.LittleEndian.Uint32(r[0:4])
		sz := binary.LittleEndian.Uint32(r[4:8])
		if selfOff != off || sz != recSize {
			return IndexSummary{}, fmt.Errorf("record at %d names self=(%d, %d), want (%d, %d)", off, selfOff, sz, off, recSize)
		}
		nextOff := binary.LittleEndian.Uint32(r[0x18:0x1c])
		nextSz := binary.LittleEndian.Uint32(r[0x1c:0x20])
		nextOf[off] = [2]uint32{nextOff, nextSz}
	}

	seen := make(map[uint32]bool, count)
	for j := uint32(0); j < buckets; j++ {
		off := binary.LittleEndian.Uint32(data[indexHeaderSize+j*8 : indexHeaderSize+j*8+4])
		sz := binary.LittleEndian.Uint32(data[indexHeaderSize+j*8+4 : indexHeaderSize+j*8+8])
		for off != 0 || sz != 0 {
			if sz != recSize {
				return IndexSummary{}, fmt.Errorf("bucket %d: bad ref size %d (want %d)", j, sz, recSize)
			}
			nxt, exists := nextOf[off]
			if !exists {
				return IndexSummary{}, fmt.Errorf("bucket %d: ref offset %d is not a record", j, off)
			}
			if seen[off] {
				return IndexSummary{}, fmt.Errorf("bucket %d: duplicate/cyclic offset %d", j, off)
			}
			seen[off] = true
			if nxt[0] != 0 || nxt[1] != 0 {
				if nxt[0] <= off {
					return IndexSummary{}, fmt.Errorf("bucket %d: link %d -> %d does not ascend", j, off, nxt[0])
				}
			}
			off, sz = nxt[0], nxt[1]
		}
	}

	return IndexSummary{
		Version:    version,
		Records:    count,
		Buckets:    buckets,
		Heap:       heap,
		RecordSize: recSize,
		Reachable:  len(seen),
	}, nil
}

// RecordSpec describes a record to append to a macOS v11 store.index.
type RecordSpec struct {
	IconDigest string  `json:"icon_digest"`
	Min        float64 `json:"min"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Scale      uint32  `json:"scale"`
	DescDigest string  `json:"desc_digest"`
	Unit       string  `json:"unit"`
	ExtraHex   string  `json:"extra_hex,omitempty"`
}

// IndexWriter edits or constructs a macOS IconServices v11 store.index while
// maintaining strictly ascending bucket chains.
type IndexWriter struct {
	buckets uint32
	recSize uint32
	heap    []byte
	head    map[uint32]uint32
	tail    map[uint32]uint32
}

// NewEmptyIndex creates a new empty v11 store.index with the given bucket count
// and record size (172 for macOS 27, 152 for macOS 26).
func NewEmptyIndex(buckets, recSize uint32) (*IndexWriter, error) {
	if buckets == 0 {
		return nil, fmt.Errorf("buckets must be > 0")
	}
	if recSize == 0 {
		recSize = recordSize27
	}
	if recSize != recordSize26 && recSize != recordSize27 {
		return nil, fmt.Errorf("unsupported record size %d (want 152 or 172)", recSize)
	}
	return &IndexWriter{
		buckets: buckets,
		recSize: recSize,
		head:    map[uint32]uint32{},
		tail:    map[uint32]uint32{},
	}, nil
}

// OpenIndexWriter loads an existing validated v11 store.index for appending or
// rehashing.
func OpenIndexWriter(data []byte) (*IndexWriter, error) {
	sum, err := ParseIndex(data)
	if err != nil {
		return nil, err
	}
	recSize := sum.RecordSize
	if recSize == 0 {
		recSize = recordSize27
	}
	base := uint64(indexHeaderSize) + uint64(sum.Buckets)*8
	heap := make([]byte, sum.Heap)
	copy(heap, data[base:base+uint64(sum.Heap)])

	w := &IndexWriter{
		buckets: sum.Buckets,
		recSize: recSize,
		heap:    heap,
		head:    map[uint32]uint32{},
		tail:    map[uint32]uint32{},
	}
	for j := uint32(0); j < sum.Buckets; j++ {
		off := binary.LittleEndian.Uint32(data[indexHeaderSize+j*8 : indexHeaderSize+j*8+4])
		sz := binary.LittleEndian.Uint32(data[indexHeaderSize+j*8+4 : indexHeaderSize+j*8+8])
		if off == 0 && sz == 0 {
			continue
		}
		w.head[j] = off
		cur := off
		for {
			nxtOff := binary.LittleEndian.Uint32(w.heap[cur+0x18 : cur+0x1c])
			nxtSz := binary.LittleEndian.Uint32(w.heap[cur+0x1c : cur+0x20])
			if nxtOff == 0 && nxtSz == 0 {
				w.tail[j] = cur
				break
			}
			cur = nxtOff
		}
	}
	return w, nil
}

// Add appends one real v11 record at the tail of its bucket chain.
func (w *IndexWriter) Add(spec RecordSpec) (uint32, error) {
	iconUUID, err := parseUUID(spec.IconDigest)
	if err != nil {
		return 0, fmt.Errorf("icon_digest: %w", err)
	}
	descUUID, err := parseUUID(spec.DescDigest)
	if err != nil {
		return 0, fmt.Errorf("desc_digest: %w", err)
	}
	unitUUID, err := parseUUID(spec.Unit)
	if err != nil {
		return 0, fmt.Errorf("unit: %w", err)
	}

	off := uint32(len(w.heap))
	rec := make([]byte, w.recSize)
	binary.LittleEndian.PutUint32(rec[0:4], off)
	binary.LittleEndian.PutUint32(rec[4:8], w.recSize)
	copy(rec[0x08:0x18], iconUUID[:])
	binary.LittleEndian.PutUint32(rec[0x20:0x24], 1) // active
	copy(rec[0x24:0x34], iconUUID[:])
	binary.LittleEndian.PutUint64(rec[0x34:0x3c], math.Float64bits(spec.Min))
	binary.LittleEndian.PutUint64(rec[0x3c:0x44], math.Float64bits(spec.W))
	binary.LittleEndian.PutUint64(rec[0x44:0x4c], math.Float64bits(spec.H))
	binary.LittleEndian.PutUint32(rec[0x4c:0x50], spec.Scale)
	copy(rec[0x50:0x60], descUUID[:])
	copy(rec[0x60:0x70], unitUUID[:])
	copy(rec[0x70:0x98], validToken[:])

	if w.recSize > recordSize26 && spec.ExtraHex != "" {
		extra, err := hex.DecodeString(spec.ExtraHex)
		if err != nil || len(extra) > int(w.recSize-recordSize26) {
			return 0, fmt.Errorf("invalid extra_hex (want at most %d bytes)", w.recSize-recordSize26)
		}
		copy(rec[0x98:], extra)
	}

	w.heap = append(w.heap, rec...)
	w.link(bucketOf(iconUUID[:], w.buckets), off)
	return off, nil
}

func (w *IndexWriter) link(j, off uint32) {
	if t, ok := w.tail[j]; ok {
		binary.LittleEndian.PutUint32(w.heap[t+0x18:t+0x1c], off)
		binary.LittleEndian.PutUint32(w.heap[t+0x1c:t+0x20], w.recSize)
	} else {
		w.head[j] = off
	}
	binary.LittleEndian.PutUint32(w.heap[off+0x18:off+0x1c], 0)
	binary.LittleEndian.PutUint32(w.heap[off+0x1c:off+0x20], 0)
	w.tail[j] = off
}

// Rehash re-chains every reachable record in heap order into a table of
// newBuckets so every chain remains strictly ascending.
func (w *IndexWriter) Rehash(newBuckets uint32) error {
	if newBuckets == 0 {
		return fmt.Errorf("rehash buckets must be > 0")
	}
	var chained []uint32
	for _, headOff := range w.head {
		cur := headOff
		for {
			chained = append(chained, cur)
			nxtOff := binary.LittleEndian.Uint32(w.heap[cur+0x18 : cur+0x1c])
			nxtSz := binary.LittleEndian.Uint32(w.heap[cur+0x1c : cur+0x20])
			if nxtOff == 0 && nxtSz == 0 {
				break
			}
			cur = nxtOff
		}
	}
	sort.Slice(chained, func(i, j int) bool { return chained[i] < chained[j] })
	w.buckets = newBuckets
	w.head = map[uint32]uint32{}
	w.tail = map[uint32]uint32{}
	for _, off := range chained {
		w.link(bucketOf(w.heap[off+0x08:off+0x18], newBuckets), off)
	}
	return nil
}

// Bytes serializes the store.index with >= 512 KiB slack padded to a 4 KiB page
// boundary and validates the result with ParseIndex.
func (w *IndexWriter) Bytes() ([]byte, IndexSummary, error) {
	count := uint32(len(w.heap)) / w.recSize
	usedLen := indexHeaderSize + int(w.buckets)*8 + len(w.heap)
	paddedLen := ((usedLen + indexSlack + indexPageSize - 1) / indexPageSize) * indexPageSize

	out := make([]byte, paddedLen)
	binary.LittleEndian.PutUint32(out[0:4], indexVersion)
	binary.LittleEndian.PutUint32(out[4:8], 1)
	binary.LittleEndian.PutUint32(out[8:12], count)
	binary.LittleEndian.PutUint32(out[12:16], w.buckets)
	binary.LittleEndian.PutUint32(out[16:20], uint32(len(w.heap)))

	for j, off := range w.head {
		binary.LittleEndian.PutUint32(out[indexHeaderSize+j*8:indexHeaderSize+j*8+4], off)
		binary.LittleEndian.PutUint32(out[indexHeaderSize+j*8+4:indexHeaderSize+j*8+8], w.recSize)
	}
	copy(out[indexHeaderSize+int(w.buckets)*8:], w.heap)

	sum, err := ParseIndex(out)
	if err != nil {
		return nil, IndexSummary{}, err
	}
	return out, sum, nil
}
