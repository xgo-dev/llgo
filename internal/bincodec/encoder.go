// Package bincodec provides shared, deterministic binary encoding and decoding
// primitives for compiler metadata snapshots and IR caches.
//
// All decoders enforce strict remaining-byte bounds checks before allocating
// slices, maps, or string blobs so truncated or hostile inputs fail cleanly
// without panicking or causing out-of-memory allocations.
package bincodec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
)

const (
	// DefaultMaxItems is the default upper bound on collection counts.
	DefaultMaxItems = 1 << 20
	// DefaultMaxStringBytes is the default upper bound on string table or
	// inline string/byte payload sizes.
	DefaultMaxStringBytes = 64 << 20
)

func effectiveLimit(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// PackBits packs up to 64 booleans into bit positions 0..len(bs)-1 of a uint64.
// It panics if len(bs) > 64 so callers cannot silently drop flags.
func PackBits(bs ...bool) uint64 {
	if len(bs) > 64 {
		panic(fmt.Sprintf("bincodec: PackBits received %d flags (max 64)", len(bs)))
	}
	var m uint64
	for i, b := range bs {
		if b {
			m |= 1 << uint(i)
		}
	}
	return m
}

// PackBits8 packs up to 8 booleans into bit positions 0..len(bs)-1 of a uint8.
// It panics if len(bs) > 8 so callers cannot silently drop flags via uint8 truncation.
func PackBits8(bs ...bool) uint8 {
	if len(bs) > 8 {
		panic(fmt.Sprintf("bincodec: PackBits8 received %d flags (max 8)", len(bs)))
	}
	return uint8(PackBits(bs...))
}

// StringTable is an encoder-side string interner that maps distinct non-empty
// strings to compact 1-based uint32 IDs (ID 0 is reserved for "").
//
// Wire layout: uvarint(N), uvarint(blobLen), N x uvarint(len_i >= 1), raw blob.
// Use DecodeStringTable to decode wire bytes into a read-only DecodedStringTable.
type StringTable struct {
	maxItems int
	maxBytes int
	index    map[string]uint32
	lens     []uint32
	blob     []byte
}

// NewStringTable creates an empty StringTable pre-sized for capHint strings.
func NewStringTable(capHint int) *StringTable {
	st := &StringTable{maxItems: DefaultMaxItems, maxBytes: DefaultMaxStringBytes}
	if capHint > 0 {
		st.index = make(map[string]uint32, capHint)
		st.lens = make([]uint32, 0, capHint)
		st.blob = make([]byte, 0, capHint*16)
	}
	return st
}

// SetLimits overrides the entry count and total byte caps (<=0 restores defaults).
func (st *StringTable) SetLimits(maxItems, maxBytes int) {
	st.maxItems = effectiveLimit(maxItems, DefaultMaxItems)
	st.maxBytes = effectiveLimit(maxBytes, DefaultMaxStringBytes)
}

// Intern returns the deterministic 1-based ID for s (or 0 for "").
func (st *StringTable) Intern(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	if st.index == nil {
		st.index = make(map[string]uint32)
	}
	if id, ok := st.index[s]; ok {
		return id, nil
	}
	maxItems := effectiveLimit(st.maxItems, DefaultMaxItems)
	maxBytes := effectiveLimit(st.maxBytes, DefaultMaxStringBytes)
	if len(st.lens) >= maxItems || len(s) > maxBytes-len(st.blob) {
		return 0, errors.New("bincodec: string table exceeds codec limits")
	}
	id := uint32(len(st.lens) + 1)
	st.index[s] = id
	st.lens = append(st.lens, uint32(len(s)))
	st.blob = append(st.blob, s...)
	return id, nil
}

// Len returns the number of non-empty interned strings in st.
func (st *StringTable) Len() int {
	if st == nil {
		return 0
	}
	return len(st.lens)
}

// Encode writes st to e in canonical wire layout.
func (st *StringTable) Encode(e *Encoder) {
	if e == nil || e.err != nil {
		return
	}
	if st == nil {
		e.WriteUvarint(0)
		e.WriteUvarint(0)
		return
	}
	e.WriteUvarint(uint64(len(st.lens)))
	e.WriteUvarint(uint64(len(st.blob)))
	for _, n := range st.lens {
		e.WriteUvarint(uint64(n))
	}
	e.WriteRaw(st.blob)
}

// Encoder appends deterministic binary primitives to an internal byte buffer
// and latches the first error encountered.
type Encoder struct {
	buf      []byte
	maxItems int
	strTab   *StringTable
	err      error
}

// NewEncoder creates an Encoder with initial capacity hint capHint.
func NewEncoder(capHint int) *Encoder {
	return &Encoder{buf: make([]byte, 0, max(capHint, 0)), maxItems: DefaultMaxItems}
}

// NewInternedEncoder creates an Encoder paired with a StringTable.
func NewInternedEncoder(capHint, strCapHint int) *Encoder {
	e := NewEncoder(capHint)
	e.strTab = NewStringTable(strCapHint)
	return e
}

// SetMaxItems overrides the item count upper bound checked by WriteCount.
func (e *Encoder) SetMaxItems(limit int) { e.maxItems = effectiveLimit(limit, DefaultMaxItems) }

// StringTable returns the attached StringTable, if any.
func (e *Encoder) StringTable() *StringTable { return e.strTab }

// Err returns the first error latched on e, if any.
func (e *Encoder) Err() error { return e.err }

// Failf latches a formatted error on e if no error has been recorded yet.
func (e *Encoder) Failf(format string, args ...any) {
	if e.err == nil {
		e.err = fmt.Errorf("bincodec: "+format, args...)
	}
}

// Bytes returns the encoded buffer, or the latched error if encoding failed.
func (e *Encoder) Bytes() ([]byte, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.buf, nil
}

// WriteRaw appends p verbatim without a length prefix.
func (e *Encoder) WriteRaw(p []byte) {
	if e.err == nil {
		e.buf = append(e.buf, p...)
	}
}

// WriteBool writes a single byte (1 for true, 0 for false).
func (e *Encoder) WriteBool(v bool) {
	var b byte
	if v {
		b = 1
	}
	e.WriteUint8(b)
}

// WriteUint8 appends a single byte.
func (e *Encoder) WriteUint8(v uint8) {
	if e.err == nil {
		e.buf = append(e.buf, v)
	}
}

// WriteUint16 appends v in little-endian byte order.
func (e *Encoder) WriteUint16(v uint16) {
	if e.err == nil {
		e.buf = binary.LittleEndian.AppendUint16(e.buf, v)
	}
}

// WriteUint32 appends v in little-endian byte order.
func (e *Encoder) WriteUint32(v uint32) {
	if e.err == nil {
		e.buf = binary.LittleEndian.AppendUint32(e.buf, v)
	}
}

// WriteUint64 appends v in little-endian byte order.
func (e *Encoder) WriteUint64(v uint64) {
	if e.err == nil {
		e.buf = binary.LittleEndian.AppendUint64(e.buf, v)
	}
}

// WriteUvarint appends an unsigned LEB128 varint.
func (e *Encoder) WriteUvarint(v uint64) {
	if e.err == nil {
		e.buf = binary.AppendUvarint(e.buf, v)
	}
}

// WriteVarint appends a ZigZag-encoded signed varint.
func (e *Encoder) WriteVarint(v int64) {
	if e.err == nil {
		e.buf = binary.AppendVarint(e.buf, v)
	}
}

// WriteBytes appends a uvarint length prefix followed by p.
func (e *Encoder) WriteBytes(p []byte) {
	if e.err == nil {
		e.buf = binary.AppendUvarint(e.buf, uint64(len(p)))
		e.buf = append(e.buf, p...)
	}
}

// WriteString appends a uvarint length prefix followed by s.
func (e *Encoder) WriteString(s string) {
	if e.err == nil {
		e.buf = binary.AppendUvarint(e.buf, uint64(len(s)))
		e.buf = append(e.buf, s...)
	}
}

// WriteCount validates 0 <= n <= maxItems and appends n as a uvarint.
func (e *Encoder) WriteCount(n int) {
	if e.err != nil {
		return
	}
	limit := effectiveLimit(e.maxItems, DefaultMaxItems)
	if n < 0 || n > limit {
		e.Failf("count %d exceeds codec limit %d", n, limit)
		return
	}
	e.buf = binary.AppendUvarint(e.buf, uint64(n))
}

// WriteUvarintSlice appends a count-prefixed slice of uvarint values.
func (e *Encoder) WriteUvarintSlice(vs []uint64) {
	e.WriteCount(len(vs))
	for _, v := range vs {
		e.WriteUvarint(v)
	}
}

// WriteSection encodes a uvarint-length-prefixed sub-section using fn.
func (e *Encoder) WriteSection(fn func(*Encoder)) {
	if e.err != nil {
		return
	}
	sub := Encoder{maxItems: e.maxItems, strTab: e.strTab}
	fn(&sub)
	if sub.err != nil {
		e.err = sub.err
		return
	}
	if e.strTab == nil && sub.strTab != nil {
		e.strTab = sub.strTab
	}
	e.WriteBytes(sub.buf)
}

// WriteInternedString interns s in e's StringTable and writes its uvarint ID.
func (e *Encoder) WriteInternedString(s string) {
	if e.err != nil {
		return
	}
	if e.strTab == nil {
		e.strTab = NewStringTable(0)
	}
	id, err := e.strTab.Intern(s)
	if err != nil {
		e.err = err
		return
	}
	e.WriteUvarint(uint64(id))
}

// WriteInternedStrings writes a count-prefixed slice of interned strings.
func (e *Encoder) WriteInternedStrings(ss []string) {
	e.WriteCount(len(ss))
	for _, s := range ss {
		e.WriteInternedString(s)
	}
}

// WriteInternedStringSliceMap writes m sorted by key using interned strings.
func (e *Encoder) WriteInternedStringSliceMap(m map[string][]string) {
	if len(m) == 0 {
		e.WriteUvarint(0)
		return
	}
	keys := slices.Sorted(maps.Keys(m))
	e.WriteCount(len(keys))
	for _, k := range keys {
		e.WriteInternedString(k)
		e.WriteInternedStrings(m[k])
	}
}

// FinishEnvelope assembles [magic][uint32 LE version][StringTable][body].
func (e *Encoder) FinishEnvelope(magic []byte, version uint32) ([]byte, error) {
	if e.err != nil {
		return nil, e.err
	}
	st := e.strTab
	if st == nil {
		st = NewStringTable(0)
	}
	out := NewEncoder(len(magic) + 4 + 16 + len(st.lens)*2 + len(st.blob) + len(e.buf))
	out.WriteRaw(magic)
	out.WriteUint32(version)
	st.Encode(out)
	out.WriteRaw(e.buf)
	return out.Bytes()
}
