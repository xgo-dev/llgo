package bincodec

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
)

func clampLimit(explicit, capLimit int) int {
	if explicit <= 0 || explicit > capLimit {
		return capLimit
	}
	return explicit
}

// DecodedStringTable is a read-only, decoder-side string table decoded from
// wire format by DecodeStringTable. All non-empty entries slice a single
// backing string allocation, and ID 0 always resolves to "".
type DecodedStringTable struct {
	strs []string
}

// Len returns the number of non-empty strings in st.
func (st *DecodedStringTable) Len() int {
	if st == nil || len(st.strs) == 0 {
		return 0
	}
	return len(st.strs) - 1
}

// Lookup resolves a 1-based string ID (or 0 for "") in st.
func (st *DecodedStringTable) Lookup(id uint64) (string, bool) {
	if id == 0 {
		return "", true
	}
	if st == nil || id >= uint64(len(st.strs)) {
		return "", false
	}
	return st.strs[id], true
}

// Decoder reads binary primitives from a byte slice with strict bounds checks
// and latches the first error encountered.
type Decoder struct {
	buf           []byte
	pos           int
	maxItems      int
	maxStringSize int
	strTab        *DecodedStringTable
	wrapErr       error
	err           error
}

// NewDecoder returns a Decoder over data. When wrapErr is non-nil, latched
// errors wrap wrapErr so errors.Is(err, wrapErr) holds.
func NewDecoder(data []byte, wrapErr error) *Decoder {
	return &Decoder{
		buf:           data,
		maxItems:      DefaultMaxItems,
		maxStringSize: DefaultMaxStringBytes,
		wrapErr:       wrapErr,
	}
}

// SetLimits sets the upper caps on collection counts and byte/string payload
// sizes (values <= 0 restore DefaultMaxItems / DefaultMaxStringBytes).
// Explicit per-call limits passed to ReadCount, ReadBytes, ReadString, and
// DecodeStringTable are clamped to these caps.
func (d *Decoder) SetLimits(maxItems, maxStringBytes int) {
	d.maxItems = effectiveLimit(maxItems, DefaultMaxItems)
	d.maxStringSize = effectiveLimit(maxStringBytes, DefaultMaxStringBytes)
}

// SetStringTable attaches st to d for interned string reads.
func (d *Decoder) SetStringTable(st *DecodedStringTable) { d.strTab = st }

// StringTable returns the attached DecodedStringTable, if any.
func (d *Decoder) StringTable() *DecodedStringTable { return d.strTab }

// Err returns the first error latched on d, if any.
func (d *Decoder) Err() error { return d.err }

// Remaining returns the number of unread bytes left in d.
func (d *Decoder) Remaining() int { return len(d.buf) - d.pos }

// Failf latches a formatted error on d if no error has been recorded yet.
func (d *Decoder) Failf(format string, args ...any) {
	if d.err != nil {
		return
	}
	if d.wrapErr != nil {
		d.err = fmt.Errorf("%w: "+format, append([]any{d.wrapErr}, args...)...)
		return
	}
	d.err = fmt.Errorf("bincodec: "+format, args...)
}

// ExpectEOF latches an error if unread trailing bytes remain and returns d.Err().
func (d *Decoder) ExpectEOF() error {
	if d.err == nil && d.pos != len(d.buf) {
		d.Failf("trailing bytes (%d)", len(d.buf)-d.pos)
	}
	return d.err
}

// ReadRaw returns the next n bytes without copying, or latches unexpected EOF.
func (d *Decoder) ReadRaw(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || n > len(d.buf)-d.pos {
		d.Failf("unexpected EOF")
		return nil
	}
	out := d.buf[d.pos : d.pos+n]
	d.pos += n
	return out
}

// ReadMagic verifies that the next len(magic) bytes equal magic.
func (d *Decoder) ReadMagic(magic []byte) bool {
	if raw := d.ReadRaw(len(magic)); d.err != nil {
		return false
	} else if !bytes.Equal(raw, magic) {
		d.Failf("bad magic")
		return false
	}
	return true
}

// ReadHeader verifies magic followed by a little-endian uint32 version.
func (d *Decoder) ReadHeader(magic []byte, wantVersion uint32) bool {
	if !d.ReadMagic(magic) {
		return false
	}
	if ver := d.ReadUint32(); d.err != nil {
		return false
	} else if ver != wantVersion {
		d.Failf("unsupported version %d", ver)
		return false
	}
	return true
}

// ReadEnvelopeHeader verifies [magic][uint32 LE version] and decodes the StringTable.
func (d *Decoder) ReadEnvelopeHeader(magic []byte, wantVersion uint32) bool {
	if !d.ReadHeader(magic, wantVersion) {
		return false
	}
	d.strTab = DecodeStringTable(d, d.maxItems, d.maxStringSize)
	return d.err == nil
}

// ReadBool reads a single boolean byte (0 or 1), rejecting other values.
func (d *Decoder) ReadBool() bool {
	b := d.ReadUint8()
	if d.err == nil && b > 1 {
		d.Failf("invalid bool byte 0x%x", b)
		return false
	}
	return d.err == nil && b != 0
}

// ReadUint8 reads a single byte.
func (d *Decoder) ReadUint8() uint8 {
	if b := d.ReadRaw(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

// ReadUint16 reads a little-endian uint16.
func (d *Decoder) ReadUint16() uint16 {
	if b := d.ReadRaw(2); len(b) == 2 {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

// ReadUint32 reads a little-endian uint32.
func (d *Decoder) ReadUint32() uint32 {
	if b := d.ReadRaw(4); len(b) == 4 {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

// ReadUint64 reads a little-endian uint64.
func (d *Decoder) ReadUint64() uint64 {
	if b := d.ReadRaw(8); len(b) == 8 {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// ReadUvarint reads an unsigned LEB128 varint.
func (d *Decoder) ReadUvarint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.buf[d.pos:])
	if n <= 0 {
		d.Failf("invalid uvarint")
		return 0
	}
	d.pos += n
	return v
}

// ReadVarint reads a ZigZag-encoded signed varint.
func (d *Decoder) ReadVarint() int64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Varint(d.buf[d.pos:])
	if n <= 0 {
		d.Failf("invalid varint")
		return 0
	}
	d.pos += n
	return v
}

func (d *Decoder) readLenPrefixed(kind string, maxLen int, clampToStringCap bool) []byte {
	n := d.ReadUvarint()
	if d.err != nil {
		return nil
	}
	if clampToStringCap {
		maxLen = clampLimit(maxLen, effectiveLimit(d.maxStringSize, DefaultMaxStringBytes))
	}
	if maxLen > 0 && n > uint64(maxLen) {
		d.Failf("%s length %d exceeds limit %d", kind, n, maxLen)
		return nil
	}
	rem := uint64(d.Remaining())
	if n > rem {
		d.Failf("%s length %d exceeds remaining input (%d bytes)", kind, n, rem)
		return nil
	}
	if n == 0 {
		return nil
	}
	return d.ReadRaw(int(n))
}

// ReadBytes reads a uvarint-length-prefixed byte slice bounded by maxLen
// (clamped to the decoder's byte/string cap; <=0 uses the cap) and remaining input.
func (d *Decoder) ReadBytes(maxLen int) []byte { return d.readLenPrefixed("byte", maxLen, true) }

// ReadString reads a uvarint-length-prefixed string bounded by maxLen
// (clamped to the decoder's byte/string cap; <=0 uses the cap) and remaining input.
func (d *Decoder) ReadString(maxLen int) string {
	if raw := d.readLenPrefixed("string", maxLen, true); len(raw) > 0 {
		return string(raw)
	}
	return ""
}

// ReadCount reads a uvarint collection count and enforces both limit (clamped
// to the decoder's maxItems cap; <=0 uses maxItems) and an overflow-safe
// remaining-byte bound using minRecordBytes.
func (d *Decoder) ReadCount(limit, minRecordBytes int) int {
	v := d.ReadUvarint()
	if d.err != nil {
		return 0
	}
	limit = clampLimit(limit, effectiveLimit(d.maxItems, DefaultMaxItems))
	if v > uint64(limit) || v > uint64(math.MaxInt) {
		d.Failf("count %d exceeds limit %d", v, limit)
		return 0
	}
	minRecordBytes = max(minRecordBytes, 1)
	rem := uint64(d.Remaining())
	if v > rem/uint64(minRecordBytes) {
		d.Failf("count %d exceeds remaining input (%d bytes)", v, rem)
		return 0
	}
	return int(v)
}

// ReadCountMin is shorthand for ReadCount(0, minRecordBytes).
func (d *Decoder) ReadCountMin(minRecordBytes int) int { return d.ReadCount(0, minRecordBytes) }

// ReadSection reads a uvarint-length-prefixed section bounded by maxBytes (when >0)
// and remaining input, returning a child Decoder isolated to that section's bytes.
func (d *Decoder) ReadSection(maxBytes int) *Decoder {
	sub := d.readLenPrefixed("section", maxBytes, false)
	if d.err != nil {
		return &Decoder{wrapErr: d.wrapErr, err: d.err}
	}
	return &Decoder{
		buf:           sub,
		maxItems:      d.maxItems,
		maxStringSize: d.maxStringSize,
		strTab:        d.strTab,
		wrapErr:       d.wrapErr,
	}
}

// ReadUvarintSlice reads a count-prefixed slice of uvarint values.
func (d *Decoder) ReadUvarintSlice() []uint64 {
	n := d.ReadCountMin(1)
	if d.err != nil || n == 0 {
		return nil
	}
	out := make([]uint64, n)
	for i := range n {
		out[i] = d.ReadUvarint()
		if d.err != nil {
			return nil
		}
	}
	return out
}

// ReadInternedString reads a uvarint string ID and resolves it via d's StringTable.
func (d *Decoder) ReadInternedString() string {
	id := d.ReadUvarint()
	if d.err != nil {
		return ""
	}
	if d.strTab == nil {
		d.Failf("string table not loaded")
		return ""
	}
	s, ok := d.strTab.Lookup(id)
	if !ok {
		d.Failf("string id %d out of range (%d)", id, d.strTab.Len()+1)
		return ""
	}
	return s
}

// ReadInternedStrings reads a count-prefixed slice of interned strings.
func (d *Decoder) ReadInternedStrings() []string {
	n := d.ReadCountMin(1)
	if d.err != nil || n == 0 {
		return nil
	}
	out := make([]string, n)
	for i := range n {
		out[i] = d.ReadInternedString()
		if d.err != nil {
			return nil
		}
	}
	return out
}

// ReadInternedStringSliceMap reads a count-prefixed map of interned string keys
// to slices of interned strings.
func (d *Decoder) ReadInternedStringSliceMap() map[string][]string {
	n := d.ReadCountMin(2)
	if d.err != nil || n == 0 {
		return nil
	}
	out := make(map[string][]string, n)
	for range n {
		k, v := d.ReadInternedString(), d.ReadInternedStrings()
		if d.err != nil {
			return nil
		}
		out[k] = v
	}
	return out
}

// DecodeStringTable reads and validates a DecodedStringTable from d, backing
// all decoded strings with a single string allocation. maxItems and maxBytes
// are clamped to d's configured limits (<=0 uses d's limits).
func DecodeStringTable(d *Decoder, maxItems, maxBytes int) *DecodedStringTable {
	if d == nil || d.err != nil {
		return nil
	}
	maxItems = clampLimit(maxItems, effectiveLimit(d.maxItems, DefaultMaxItems))
	maxBytes = clampLimit(maxBytes, effectiveLimit(d.maxStringSize, DefaultMaxStringBytes))
	nStrs := d.ReadCount(maxItems, 2)
	blobLen := d.ReadUvarint()
	if d.err != nil {
		return nil
	}
	if blobLen > uint64(maxBytes) || blobLen > uint64(d.Remaining()) {
		d.Failf("string blob length %d invalid", blobLen)
		return nil
	}
	var lens []uint32
	if nStrs > 0 {
		lens = make([]uint32, nStrs)
	}
	var sum uint64
	for i := range nStrs {
		l := d.ReadUvarint()
		if d.err != nil {
			return nil
		}
		if l == 0 || l > blobLen-sum {
			d.Failf("invalid string table entry length %d", l)
			return nil
		}
		lens[i] = uint32(l)
		sum += l
	}
	if sum != blobLen {
		d.Failf("string table length mismatch (%d != %d)", sum, blobLen)
		return nil
	}
	rawBlob := d.ReadRaw(int(blobLen))
	if d.err != nil {
		return nil
	}
	blob := string(rawBlob)
	strs := make([]string, nStrs+1)
	off := 0
	for i, l := range lens {
		end := off + int(l)
		strs[i+1] = blob[off:end]
		off = end
	}
	return &DecodedStringTable{strs: strs}
}
