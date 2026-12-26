package bincodec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestPrimitivesRoundTripAndTruncation(t *testing.T) {
	magic := []byte("TESTMAG1")
	uvarVals := []uint64{0, 127, 128, math.MaxUint64}
	varVals := []int64{0, -1, 1, math.MinInt64, math.MaxInt64}
	wantSlice := []uint64{0, 1, 1 << 32, math.MaxUint64}

	enc := NewEncoder(64)
	enc.WriteRaw(magic)
	enc.WriteUint32(42)
	enc.WriteBool(false)
	enc.WriteBool(true)
	enc.WriteUint8(0xab)
	enc.WriteUint16(0xcdef)
	enc.WriteUint32(0x12345678)
	enc.WriteUint64(0x0102030405060708)
	for _, v := range uvarVals {
		enc.WriteUvarint(v)
	}
	for _, v := range varVals {
		enc.WriteVarint(v)
	}
	enc.WriteBytes(nil)
	enc.WriteBytes([]byte{1, 2, 3, 4})
	enc.WriteString("")
	enc.WriteString("hello-bincodec")
	enc.WriteUvarintSlice(nil)
	enc.WriteUvarintSlice(wantSlice)
	enc.WriteUint64(PackBits(true, false, true, true, false, false, false, true))

	raw, err := enc.Bytes()
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}

	decodeAll := func(buf []byte) *Decoder {
		d := NewDecoder(buf, nil)
		if !d.ReadHeader(magic, 42) {
			return d
		}
		b0, b1 := d.ReadBool(), d.ReadBool()
		u8, u16, u32, u64 := d.ReadUint8(), d.ReadUint16(), d.ReadUint32(), d.ReadUint64()
		gotUvar := make([]uint64, len(uvarVals))
		for i := range gotUvar {
			gotUvar[i] = d.ReadUvarint()
		}
		gotVar := make([]int64, len(varVals))
		for i := range gotVar {
			gotVar[i] = d.ReadVarint()
		}
		bs0, bs1 := d.ReadBytes(0), d.ReadBytes(0)
		s0, s1 := d.ReadString(0), d.ReadString(0)
		sl0, sl1 := d.ReadUvarintSlice(), d.ReadUvarintSlice()
		bits := d.ReadUint64()
		if d.ExpectEOF() != nil {
			return d
		}
		if b0 || !b1 || u8 != 0xab || u16 != 0xcdef || u32 != 0x12345678 || u64 != 0x0102030405060708 ||
			!reflect.DeepEqual(gotUvar, uvarVals) || !reflect.DeepEqual(gotVar, varVals) ||
			bs0 != nil || !bytes.Equal(bs1, []byte{1, 2, 3, 4}) ||
			s0 != "" || s1 != "hello-bincodec" ||
			sl0 != nil || !reflect.DeepEqual(sl1, wantSlice) || bits != 0b10001101 {
			t.Fatalf("decoded primitives mismatch")
		}
		return d
	}

	if d := decodeAll(raw); d.Err() != nil {
		t.Fatalf("round-trip failed: %v", d.Err())
	}
	for cut := range len(raw) {
		if d := decodeAll(raw[:cut]); d.Err() == nil {
			t.Fatalf("expected error on truncated payload at %d/%d", cut, len(raw))
		}
	}
	if d := decodeAll(append(bytes.Clone(raw), 0x99)); d.Err() == nil {
		t.Fatal("expected trailing-bytes error")
	}
}

func TestStringTableDedupAndEnvelope(t *testing.T) {
	magic := [8]byte{'B', 'I', 'N', 'E', 'N', 'V', '0', '1'}
	repeated := strings.Repeat("example.com/long/pkg.TypeName", 4)
	wantMap := map[string][]string{"b": {repeated, "", "leaf"}, "a": nil}

	enc := NewInternedEncoder(256, 16)
	for range 64 {
		enc.WriteInternedString(repeated)
	}
	enc.WriteInternedString("")
	enc.WriteInternedStringSliceMap(wantMap)
	if enc.StringTable().Len() != 4 {
		t.Fatalf("StringTable.Len() = %d, want 4", enc.StringTable().Len())
	}

	raw, err := enc.FinishEnvelope(magic[:], 7)
	if err != nil {
		t.Fatalf("FinishEnvelope: %v", err)
	}
	if count := bytes.Count(raw, []byte("example.com/long/pkg.TypeName")); count != 4 {
		t.Fatalf("expected repeated string stored once (4 substrings), found %d", count)
	}

	sentinel := errors.New("test corrupt")
	dec := NewDecoder(raw, sentinel)
	if !dec.ReadEnvelopeHeader(magic[:], 7) {
		t.Fatalf("ReadEnvelopeHeader: %v", dec.Err())
	}
	for i := range 64 {
		if got := dec.ReadInternedString(); got != repeated {
			t.Fatalf("entry %d got %q, want %q", i, got, repeated)
		}
	}
	if got := dec.ReadInternedString(); got != "" {
		t.Fatalf("empty interned string got %q", got)
	}
	gotMap := dec.ReadInternedStringSliceMap()
	if err := dec.ExpectEOF(); err != nil {
		t.Fatalf("ExpectEOF: %v", err)
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("map mismatch: got %#v want %#v", gotMap, wantMap)
	}

	for cut := range len(raw) {
		d := NewDecoder(raw[:cut], sentinel)
		if d.ReadEnvelopeHeader(magic[:], 7) {
			for range 65 {
				_ = d.ReadInternedString()
			}
			_ = d.ReadInternedStringSliceMap()
		}
		if d.Err() == nil || !errors.Is(d.Err(), sentinel) {
			t.Fatalf("cut %d/%d: err=%v, want wrapped sentinel", cut, len(raw), d.Err())
		}
	}
}

func TestSectionsRoundTripAndIsolation(t *testing.T) {
	enc := NewInternedEncoder(128, 8)
	enc.WriteSection(func(s1 *Encoder) {
		s1.WriteInternedString("outer-symbol")
		s1.WriteSection(func(s2 *Encoder) {
			s2.WriteUint32(0xdeadbeef)
			s2.WriteInternedString("outer-symbol")
		})
		s1.WriteUint8(7)
	})
	enc.WriteUint16(0x1234)

	magic := [4]byte{'S', 'E', 'C', '1'}
	raw, err := enc.FinishEnvelope(magic[:], 1)
	if err != nil {
		t.Fatalf("FinishEnvelope: %v", err)
	}

	dec := NewDecoder(raw, nil)
	if !dec.ReadEnvelopeHeader(magic[:], 1) {
		t.Fatalf("ReadEnvelopeHeader: %v", dec.Err())
	}
	s1 := dec.ReadSection(1024)
	if s1.ReadInternedString() != "outer-symbol" {
		t.Fatal("s1 string mismatch")
	}
	s2 := s1.ReadSection(1024)
	if s2.ReadUint32() != 0xdeadbeef || s2.ReadInternedString() != "outer-symbol" {
		t.Fatal("s2 payload mismatch")
	}
	if _ = s2.ReadUint8(); s2.Err() == nil {
		t.Fatal("expected EOF reading past section boundary")
	}
	if s1.ReadUint8() != 7 || s1.ExpectEOF() != nil {
		t.Fatalf("s1 trailing check failed: %v", s1.Err())
	}
	if dec.ReadUint16() != 0x1234 || dec.ExpectEOF() != nil {
		t.Fatalf("outer trailing check failed: %v", dec.Err())
	}
}

func TestHugeLengthAndCorruptInputProtection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    uint64
		limit    int
		minBytes int
		wantSub  string
	}{
		{"exceeds_remaining", 1 << 18, 1 << 20, 4, "exceeds remaining input"},
		{"exceeds_limit", 1<<20 + 1, 1 << 20, 1, "exceeds limit"},
		{"overflow_mul_guard", (1 << 63) + 1, math.MaxInt, 2, "exceeds"},
		{"max_uint64", math.MaxUint64, 0, 1, "exceeds limit"},
	} {
		buf := append(binary.AppendUvarint(nil, tc.count), 0, 0, 0, 0)
		d := NewDecoder(buf, nil)
		if tc.limit > DefaultMaxItems {
			d.SetLimits(tc.limit, 0)
		}
		if got := d.ReadCount(tc.limit, tc.minBytes); got != 0 || d.Err() == nil || !strings.Contains(d.Err().Error(), tc.wantSub) {
			t.Fatalf("%s: got=%d err=%v, want substring %q", tc.name, got, d.Err(), tc.wantSub)
		}
	}

	for _, sz := range []uint64{1 << 24, 1 << 30, math.MaxUint64} {
		buf := binary.AppendUvarint(nil, sz)
		dBytes := NewDecoder(buf, nil)
		if got := dBytes.ReadBytes(0); got != nil || dBytes.Err() == nil {
			t.Fatalf("ReadBytes(%d) should fail", sz)
		}
		dStr := NewDecoder(buf, nil)
		if got := dStr.ReadString(0); got != "" || dStr.Err() == nil {
			t.Fatalf("ReadString(%d) should fail", sz)
		}
		dSec := NewDecoder(buf, nil)
		if sub := dSec.ReadSection(1 << 20); dSec.Err() == nil || sub.Err() == nil {
			t.Fatalf("ReadSection(%d) should fail", sz)
		}
	}

	// Hostile string tables: huge count, huge blob, zero-len entry, sum mismatch, bad IDs.
	badTables := [][]byte{
		binary.AppendUvarint(nil, 1<<20),
		append(binary.AppendUvarint(nil, 1), binary.AppendUvarint(nil, 1<<30)...),
		append(append(binary.AppendUvarint(nil, 1), 1, 0), 'a'),
		append(append(binary.AppendUvarint(nil, 1), 5, 3), "abcde"...),
	}
	for i, bt := range badTables {
		d := NewDecoder(bt, nil)
		if DecodeStringTable(d, 0, 0) != nil || d.Err() == nil {
			t.Fatalf("hostile string table #%d unexpectedly succeeded", i)
		}
	}
	dNoTab := NewDecoder(binary.AppendUvarint(nil, 3), nil)
	if _ = dNoTab.ReadInternedString(); dNoTab.Err() == nil {
		t.Fatal("expected error without loaded string table")
	}
	dBadID := NewDecoder(binary.AppendUvarint(nil, 3), nil)
	dBadID.SetStringTable(&DecodedStringTable{strs: []string{""}})
	if _ = dBadID.ReadInternedString(); dBadID.Err() == nil {
		t.Fatal("expected error for out-of-range string ID")
	}

	// Corrupt varints, bools, headers, and encoder limits.
	overflow := bytes.Repeat([]byte{0xff}, 10)
	if d := NewDecoder([]byte{0x80}, nil); d.ReadUvarint() != 0 || d.Err() == nil {
		t.Fatal("expected truncated uvarint error")
	}
	if d := NewDecoder(overflow, nil); d.ReadUvarint() != 0 || d.Err() == nil {
		t.Fatal("expected overflowing uvarint error")
	}
	if d := NewDecoder(overflow, nil); d.ReadVarint() != 0 || d.Err() == nil {
		t.Fatal("expected overflowing varint error")
	}
	if d := NewDecoder([]byte{2}, nil); d.ReadBool() || d.Err() == nil {
		t.Fatal("expected invalid bool byte error")
	}
	if d := NewDecoder([]byte("BADMAGIC"), nil); d.ReadMagic([]byte("GOODMAGC")) || d.Err() == nil {
		t.Fatal("expected bad magic error")
	}
	if d := NewDecoder(binary.LittleEndian.AppendUint32([]byte("MAG1"), 99), nil); d.ReadHeader([]byte("MAG1"), 1) || d.Err() == nil {
		t.Fatal("expected unsupported version error")
	}
	st := NewStringTable(0)
	st.SetLimits(1, 4)
	if _, err := st.Intern("abcd"); err != nil {
		t.Fatalf("unexpected intern error: %v", err)
	}
	if _, err := st.Intern("e"); err == nil {
		t.Fatal("expected StringTable limit error")
	}
	enc := NewEncoder(0)
	enc.SetMaxItems(2)
	enc.WriteCount(3)
	if _, err := enc.Bytes(); err == nil {
		t.Fatal("expected Encoder maxItems error")
	}
}

func TestWriteSectionAdoptsLazyStringTable(t *testing.T) {
	magic := [4]byte{'L', 'A', 'Z', 'Y'}
	enc := NewEncoder(64)
	enc.WriteSection(func(plain *Encoder) {
		plain.WriteUint16(0x4242)
	})
	if enc.StringTable() != nil {
		t.Fatal("plain section without interning should not allocate StringTable")
	}
	enc.WriteSection(func(s1 *Encoder) {
		s1.WriteSection(func(s2 *Encoder) {
			s2.WriteInternedString("hello")
		})
		s1.WriteInternedString("world")
	})
	if enc.StringTable() == nil || enc.StringTable().Len() != 2 {
		t.Fatalf("expected adopted StringTable with 2 entries, got %v", enc.StringTable())
	}
	enc.WriteSection(func(s3 *Encoder) {
		s3.WriteInternedString("hello")
	})
	if enc.StringTable().Len() != 2 {
		t.Fatalf("expected deduplicated StringTable len 2, got %d", enc.StringTable().Len())
	}

	raw, err := enc.FinishEnvelope(magic[:], 3)
	if err != nil {
		t.Fatalf("FinishEnvelope: %v", err)
	}

	// Decode explicitly via ReadHeader + DecodeStringTable + SetStringTable.
	dec := NewDecoder(raw, nil)
	if !dec.ReadHeader(magic[:], 3) {
		t.Fatalf("ReadHeader: %v", dec.Err())
	}
	st := DecodeStringTable(dec, 0, 0)
	if dec.Err() != nil || st == nil || st.Len() != 2 {
		t.Fatalf("DecodeStringTable: st=%v err=%v", st, dec.Err())
	}
	if s, ok := st.Lookup(0); !ok || s != "" {
		t.Fatalf("Lookup(0) = (%q, %v)", s, ok)
	}
	if s, ok := st.Lookup(1); !ok || s != "hello" {
		t.Fatalf("Lookup(1) = (%q, %v)", s, ok)
	}
	if s, ok := st.Lookup(2); !ok || s != "world" {
		t.Fatalf("Lookup(2) = (%q, %v)", s, ok)
	}
	if _, ok := st.Lookup(3); ok {
		t.Fatal("Lookup(3) unexpectedly succeeded")
	}
	dec.SetStringTable(st)
	if dec.StringTable() != st {
		t.Fatal("Decoder.StringTable mismatch")
	}

	plainSec := dec.ReadSection(1024)
	if plainSec.ReadUint16() != 0x4242 || plainSec.ExpectEOF() != nil {
		t.Fatalf("plain section mismatch: %v", plainSec.Err())
	}
	s1 := dec.ReadSection(1024)
	s2 := s1.ReadSection(1024)
	if got := s2.ReadInternedString(); got != "hello" || s2.ExpectEOF() != nil {
		t.Fatalf("s2 got %q err=%v", got, s2.Err())
	}
	if got := s1.ReadInternedString(); got != "world" || s1.ExpectEOF() != nil {
		t.Fatalf("s1 got %q err=%v", got, s1.Err())
	}
	s3 := dec.ReadSection(1024)
	if got := s3.ReadInternedString(); got != "hello" || s3.ExpectEOF() != nil {
		t.Fatalf("s3 got %q err=%v", got, s3.Err())
	}
	if err := dec.ExpectEOF(); err != nil {
		t.Fatalf("ExpectEOF: %v", err)
	}

	// Nil and zero-value StringTable / DecodedStringTable edge cases.
	var nilEncST *StringTable
	if nilEncST.Len() != 0 {
		t.Fatal("nil StringTable.Len() should be 0")
	}
	emptyEnc := NewEncoder(8)
	nilEncST.Encode(emptyEnc)
	emptyRaw, err := emptyEnc.Bytes()
	if err != nil {
		t.Fatalf("nil StringTable.Encode: %v", err)
	}
	emptyDec := NewDecoder(emptyRaw, nil)
	emptyST := DecodeStringTable(emptyDec, 0, 0)
	if emptyDec.Err() != nil || emptyST.Len() != 0 {
		t.Fatalf("empty table decode failed: len=%d err=%v", emptyST.Len(), emptyDec.Err())
	}
	var nilDecST *DecodedStringTable
	if nilDecST.Len() != 0 {
		t.Fatal("nil DecodedStringTable.Len() should be 0")
	}
	if s, ok := nilDecST.Lookup(0); !ok || s != "" {
		t.Fatalf("nil Lookup(0) = (%q, %v)", s, ok)
	}
	if _, ok := nilDecST.Lookup(1); ok {
		t.Fatal("nil Lookup(1) unexpectedly succeeded")
	}
	var zeroDecST DecodedStringTable
	if zeroDecST.Len() != 0 {
		t.Fatal("zero DecodedStringTable.Len() should be 0")
	}
	if _, ok := zeroDecST.Lookup(1); ok {
		t.Fatal("zero Lookup(1) unexpectedly succeeded")
	}
}

func TestDecoderSetLimitsCapsExplicitLimits(t *testing.T) {
	// ReadCount: explicit limit > SetLimits cap is clamped to cap; tighter limit still wins.
	count5 := append(binary.AppendUvarint(nil, 5), make([]byte, 16)...)
	d := NewDecoder(count5, nil)
	d.SetLimits(4, 5)
	if got := d.ReadCount(1<<20, 1); got != 0 || d.Err() == nil || !strings.Contains(d.Err().Error(), "exceeds limit 4") {
		t.Fatalf("ReadCount with higher explicit limit: got=%d err=%v", got, d.Err())
	}

	count4 := append(binary.AppendUvarint(nil, 4), make([]byte, 16)...)
	dOK := NewDecoder(count4, nil)
	dOK.SetLimits(4, 5)
	if got := dOK.ReadCount(1<<20, 1); got != 4 || dOK.Err() != nil {
		t.Fatalf("ReadCount at cap: got=%d err=%v", got, dOK.Err())
	}
	dTight := NewDecoder(count4, nil)
	dTight.SetLimits(10, 5)
	if got := dTight.ReadCount(2, 1); got != 0 || dTight.Err() == nil || !strings.Contains(dTight.Err().Error(), "exceeds limit 2") {
		t.Fatalf("ReadCount tighter explicit limit: got=%d err=%v", got, dTight.Err())
	}

	// ReadBytes and ReadString: explicit limit > SetLimits cap is clamped to cap.
	enc := NewEncoder(32)
	enc.WriteString("abcdef")
	rawStr6, err := enc.Bytes()
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	dStr := NewDecoder(rawStr6, nil)
	dStr.SetLimits(4, 5)
	if got := dStr.ReadString(1 << 20); got != "" || dStr.Err() == nil || !strings.Contains(dStr.Err().Error(), "exceeds limit 5") {
		t.Fatalf("ReadString with higher explicit limit: got=%q err=%v", got, dStr.Err())
	}
	dBytes := NewDecoder(rawStr6, nil)
	dBytes.SetLimits(4, 5)
	if got := dBytes.ReadBytes(1 << 20); got != nil || dBytes.Err() == nil || !strings.Contains(dBytes.Err().Error(), "exceeds limit 5") {
		t.Fatalf("ReadBytes with higher explicit limit: got=%v err=%v", got, dBytes.Err())
	}

	// SetLimits(0, 0) restores defaults so 6-byte string succeeds.
	dReset := NewDecoder(rawStr6, nil)
	dReset.SetLimits(4, 5)
	dReset.SetLimits(0, 0)
	if got := dReset.ReadString(1 << 20); got != "abcdef" || dReset.Err() != nil {
		t.Fatalf("ReadString after reset: got=%q err=%v", got, dReset.Err())
	}

	// DecodeStringTable clamps explicit maxItems/maxBytes to d's configured limits.
	stEnc := NewEncoder(32)
	st := NewStringTable(4)
	for _, s := range []string{"aa", "bb", "cc"} {
		if _, err := st.Intern(s); err != nil {
			t.Fatalf("Intern: %v", err)
		}
	}
	st.Encode(stEnc)
	rawST, err := stEnc.Bytes()
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	dSTItems := NewDecoder(rawST, nil)
	dSTItems.SetLimits(2, 100)
	if DecodeStringTable(dSTItems, 1<<20, 1<<20) != nil || dSTItems.Err() == nil {
		t.Fatal("expected DecodeStringTable to enforce d.maxItems cap")
	}
	dSTBytes := NewDecoder(rawST, nil)
	dSTBytes.SetLimits(100, 5)
	if DecodeStringTable(dSTBytes, 1<<20, 1<<20) != nil || dSTBytes.Err() == nil {
		t.Fatal("expected DecodeStringTable to enforce d.maxStringSize cap")
	}

	// Child section decoders inherit SetLimits caps.
	secEnc := NewEncoder(32)
	secEnc.WriteSection(func(s *Encoder) {
		s.WriteString("abcdef")
	})
	rawSec, err := secEnc.Bytes()
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	dSec := NewDecoder(rawSec, nil)
	dSec.SetLimits(4, 5)
	sub := dSec.ReadSection(0)
	if got := sub.ReadString(1 << 20); got != "" || sub.Err() == nil || !strings.Contains(sub.Err().Error(), "exceeds limit 5") {
		t.Fatalf("child section ReadString should inherit cap: got=%q err=%v", got, sub.Err())
	}
}

func TestPackBitsAndPackBits8(t *testing.T) {
	if got := PackBits8(); got != 0 {
		t.Fatalf("PackBits8() = 0x%x, want 0", got)
	}
	if got := PackBits8(true, false, true, true, false, false, false, true); got != 0b10001101 {
		t.Fatalf("PackBits8(...) = 0b%08b, want 0b10001101", got)
	}
	if got := PackBits8(true, true, true, true, true, true, true, true); got != 0xff {
		t.Fatalf("PackBits8(8x true) = 0x%x, want 0xff", got)
	}

	if got := PackBits(); got != 0 {
		t.Fatalf("PackBits() = 0x%x, want 0", got)
	}
	flags64 := make([]bool, 64)
	flags64[0] = true
	flags64[63] = true
	if got := PackBits(flags64...); got != (uint64(1)<<63)|1 {
		t.Fatalf("PackBits(64 flags) = 0x%x, want 0x%x", got, (uint64(1)<<63)|1)
	}

	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("%s: expected panic, got none", name)
			}
		}()
		fn()
	}
	mustPanic("PackBits8(>8)", func() {
		_ = PackBits8(make([]bool, 9)...)
	})
	mustPanic("PackBits(>64)", func() {
		_ = PackBits(make([]bool, 65)...)
	})
}
