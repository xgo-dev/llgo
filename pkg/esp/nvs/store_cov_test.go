//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build coverage tests for the pure-Go NVS store engine: API guards,
// crafted on-flash pages (corruption, version, state ordering, orphan blobs)
// and fault-injecting flash devices for every read/write/erase error path.
package nvs

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// faultFlash wraps the strict NOR device with call counters and failure
// injection points.
type faultFlash struct {
	*strictNORFlash
	reads, writes, erases int
	failReadAt            int // 1-based call index, 0 = never
	failWriteAt           int
	failEraseAt           int
	failReadMinOffset     uint32 // fail any read at or above this offset
	failWriteMinOffset    uint32
}

func newFaultFlash(t *testing.T, sectors int) *faultFlash {
	return &faultFlash{strictNORFlash: newStrictNORFlash(t, sectors)}
}

func (f *faultFlash) Read(offset uint32, dst []byte) error {
	f.reads++
	if f.failReadAt > 0 && f.reads == f.failReadAt {
		return flash.ErrFlashIO
	}
	if f.failReadMinOffset > 0 && offset >= f.failReadMinOffset {
		return flash.ErrFlashIO
	}
	return f.strictNORFlash.Read(offset, dst)
}

func (f *faultFlash) Write(offset uint32, src []byte) error {
	f.writes++
	if f.failWriteAt > 0 && f.writes == f.failWriteAt {
		return flash.ErrFlashIO
	}
	if f.failWriteMinOffset > 0 && offset >= f.failWriteMinOffset {
		return flash.ErrFlashIO
	}
	return f.strictNORFlash.Write(offset, src)
}

func (f *faultFlash) EraseSector(sector uint32) error {
	f.erases++
	if f.failEraseAt > 0 && f.erases == f.failEraseAt {
		return flash.ErrFlashIO
	}
	return f.strictNORFlash.EraseSector(sector)
}

func mountedStore(t *testing.T, sectors int) (*store, *strictNORFlash) {
	t.Helper()
	dev := newStrictNORFlash(t, sectors)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init: %#x", rc)
	}
	return st, dev
}

func mountedFaultStore(t *testing.T, sectors int) (*store, *faultFlash) {
	t.Helper()
	dev := newFaultFlash(t, sectors)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init: %#x", rc)
	}
	return st, dev
}

func TestStoreInitValidationAndLifecycle(t *testing.T) {
	if rc := newStore(nil, 0, 4*pageSize).init(); rc != espErrInvalidArg {
		t.Errorf("init(nil dev) = %#x, want InvalidArg", rc)
	}
	dev := newStrictNORFlash(t, 4)
	if rc := newStore(dev, 0, pageSize).init(); rc != espErrInvalidArg {
		t.Errorf("init(size < 2 pages) = %#x, want InvalidArg", rc)
	}
	if rc := newStore(dev, 0, 2*pageSize+100).init(); rc != espErrInvalidArg {
		t.Errorf("init(unaligned size) = %#x, want InvalidArg", rc)
	}
	if rc := newStore(dev, 100, 2*pageSize).init(); rc != espErrInvalidArg {
		t.Errorf("init(unaligned base) = %#x, want InvalidArg", rc)
	}

	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init = %#x", rc)
	}
	if rc := st.init(); rc != espOK {
		t.Fatalf("second init = %#x, want OK", rc)
	}
	if rc := st.deinit(); rc != espOK || st.mounted {
		t.Fatalf("deinit = %#x mounted=%v", rc, st.mounted)
	}
	// Unmounted guards.
	if _, rc := st.open("cfg", false); rc != espErrNVSNotInit {
		t.Errorf("open unmounted = %#x, want NotInit", rc)
	}
	if _, rc := st.listKeys("cfg"); rc != espErrNVSNotInit {
		t.Errorf("listKeys unmounted = %#x, want NotInit", rc)
	}
	if _, rc := st.stats(); rc != espErrNVSNotInit {
		t.Errorf("stats unmounted = %#x, want NotInit", rc)
	}
	if rc := st.setPrim(1, "k", itemTypeU8, 1); rc != espErrNVSNotInit {
		t.Errorf("setPrim unmounted = %#x, want NotInit", rc)
	}

	// eraseAll validation and success.
	if rc := newStore(nil, 0, 4*pageSize).eraseAll(); rc != espErrInvalidArg {
		t.Errorf("eraseAll(nil) = %#x, want InvalidArg", rc)
	}
	if rc := newStore(dev, 0, pageSize).eraseAll(); rc != espErrInvalidArg {
		t.Errorf("eraseAll(small) = %#x, want InvalidArg", rc)
	}
	if rc := newStore(dev, 0, 2*pageSize+1).eraseAll(); rc != espErrInvalidArg {
		t.Errorf("eraseAll(unaligned) = %#x, want InvalidArg", rc)
	}
	if rc := st.eraseAll(); rc != espOK || st.mounted {
		t.Fatalf("eraseAll = %#x mounted=%v", rc, st.mounted)
	}
	if rc := st.init(); rc != espOK {
		t.Fatalf("re-init after eraseAll = %#x", rc)
	}

	// eraseAll failure propagates espFail.
	fdev := newFaultFlash(t, 2)
	fst := newStore(fdev, 0, uint32(len(fdev.data)))
	fdev.failEraseAt = 2
	if rc := fst.eraseAll(); rc != espFail {
		t.Errorf("eraseAll erase error = %#x, want espFail", rc)
	}

	// A store at a non-zero page-aligned base offset works.
	st2 := newStore(dev, pageSize, 2*pageSize)
	if rc := st2.init(); rc != espOK {
		t.Fatalf("init at base offset = %#x", rc)
	}
}

func TestStoreAPIErrors(t *testing.T) {
	st, _ := mountedStore(t, 2)
	if _, rc := st.open("", false); rc != espErrInvalidArg {
		t.Errorf("open empty = %#x", rc)
	}
	if _, rc := st.open("missing", true); rc != espErrNVSNotFound {
		t.Errorf("open read-only missing = %#x", rc)
	}
	h, rc := st.open("cfg", false)
	if rc != espOK {
		t.Fatalf("open = %#x", rc)
	}
	if rc := st.setPrim(999, "k", itemTypeU8, 1); rc != espErrNVSInvalidHdl {
		t.Errorf("setPrim bad handle = %#x", rc)
	}
	if rc := st.commit(999); rc != espErrNVSInvalidHdl {
		t.Errorf("commit bad handle = %#x", rc)
	}
	if rc := st.eraseNamespace(999); rc != espErrNVSInvalidHdl {
		t.Errorf("eraseNamespace bad handle = %#x", rc)
	}
	if rc := st.setPrim(h, "", itemTypeU8, 1); rc != espErrInvalidArg {
		t.Errorf("setPrim empty key = %#x", rc)
	}
	if _, rc := st.getPrim(h, "", itemTypeU8); rc != espErrInvalidArg {
		t.Errorf("getPrim empty key = %#x", rc)
	}
	if rc := st.setString(h, "", []byte("v")); rc != espErrInvalidArg {
		t.Errorf("setString empty key = %#x", rc)
	}
	if _, rc := st.getString(h, ""); rc != espErrInvalidArg {
		t.Errorf("getString empty key = %#x", rc)
	}
	if rc := st.setBlob(h, "", []byte{1}); rc != espErrInvalidArg {
		t.Errorf("setBlob empty key = %#x", rc)
	}
	if _, rc := st.getBlob(h, ""); rc != espErrInvalidArg {
		t.Errorf("getBlob empty key = %#x", rc)
	}
	if rc := st.eraseKey(h, ""); rc != espErrInvalidArg {
		t.Errorf("eraseKey empty key = %#x", rc)
	}
	if rc := st.setString(h, "big", make([]byte, maxChunkData)); rc != espErrNVSValTooLong {
		t.Errorf("setString too long = %#x", rc)
	}

	// Staged value shapes and type mismatches.
	if rc := st.setPrim(h, "k", itemTypeU8, 7); rc != espOK {
		t.Fatalf("setPrim = %#x", rc)
	}
	if _, rc := st.getPrim(h, "k", itemTypeI32); rc != espErrNVSNotFound {
		t.Errorf("getPrim type mismatch = %#x", rc)
	}
	if _, rc := st.getString(h, "k"); rc != espErrNVSNotFound {
		t.Errorf("getString on staged primitive = %#x", rc)
	}
	if _, rc := st.getBlob(h, "k"); rc != espErrNVSNotFound {
		t.Errorf("getBlob on staged primitive = %#x", rc)
	}
	if rc := st.eraseKey(h, "k"); rc != espOK {
		t.Fatalf("eraseKey staged = %#x", rc)
	}
	if _, rc := st.getPrim(h, "k", itemTypeU8); rc != espErrNVSNotFound {
		t.Errorf("getPrim deleted staged = %#x", rc)
	}
	if rc := st.eraseKey(h, "k"); rc != espErrNVSNotFound {
		t.Errorf("eraseKey already deleted staged = %#x", rc)
	}
	if rc := st.setString(h, "s", []byte("val")); rc != espOK {
		t.Fatalf("setString = %#x", rc)
	}
	if b, rc := st.getString(h, "s"); rc != espOK || string(b) != "val\x00" {
		t.Errorf("getString staged = %q, %#x", b, rc)
	}
	if rc := st.setBlob(h, "b", []byte{1, 2, 3}); rc != espOK {
		t.Fatalf("setBlob = %#x", rc)
	}
	if b, rc := st.getBlob(h, "b"); rc != espOK || !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Errorf("getBlob staged = %v, %#x", b, rc)
	}
	if rc := st.eraseKey(h, "s"); rc != espOK {
		t.Errorf("eraseKey staged string = %#x", rc)
	}
	if _, rc := st.getString(h, "s"); rc != espErrNVSNotFound {
		t.Errorf("getString deleted staged = %#x", rc)
	}

	// Fresh namespace handle (nsIndex 0): reads report NotFound.
	h2, _ := st.open("never", false)
	if _, rc := st.getPrim(h2, "k", itemTypeU8); rc != espErrNVSNotFound {
		t.Errorf("getPrim nsIndex0 = %#x", rc)
	}
	if _, rc := st.getString(h2, "k"); rc != espErrNVSNotFound {
		t.Errorf("getString nsIndex0 = %#x", rc)
	}
	if _, rc := st.getBlob(h2, "k"); rc != espErrNVSNotFound {
		t.Errorf("getBlob nsIndex0 = %#x", rc)
	}
	if rc := st.eraseKey(h2, "k"); rc != espErrNVSNotFound {
		t.Errorf("eraseKey nsIndex0 missing = %#x", rc)
	}
	if rc := st.eraseNamespace(h2); rc != espOK {
		t.Errorf("eraseNamespace nsIndex0 = %#x", rc)
	}

	// Missing keys on flash.
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit = %#x", rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Errorf("empty commit = %#x", rc)
	}
	if _, rc := st.getPrim(h, "missing", itemTypeU8); rc != espErrNVSNotFound {
		t.Errorf("getPrim missing = %#x", rc)
	}
	if _, rc := st.getString(h, "missing"); rc != espErrNVSNotFound {
		t.Errorf("getString missing = %#x", rc)
	}
	if _, rc := st.getBlob(h, "missing"); rc != espErrNVSNotFound {
		t.Errorf("getBlob missing = %#x", rc)
	}
	if rc := st.eraseKey(h, "missing"); rc != espErrNVSNotFound {
		t.Errorf("eraseKey missing = %#x", rc)
	}

	// Read-only handle refuses every mutation.
	ro, rc := st.open("cfg", true)
	if rc != espOK {
		t.Fatalf("open read-only = %#x", rc)
	}
	if rc := st.setPrim(ro, "k", itemTypeU8, 1); rc != espErrNVSReadOnly {
		t.Errorf("ro setPrim = %#x", rc)
	}
	if rc := st.setString(ro, "k", []byte("v")); rc != espErrNVSReadOnly {
		t.Errorf("ro setString = %#x", rc)
	}
	if rc := st.setBlob(ro, "k", []byte{1}); rc != espErrNVSReadOnly {
		t.Errorf("ro setBlob = %#x", rc)
	}
	if rc := st.eraseKey(ro, "k"); rc != espErrNVSReadOnly {
		t.Errorf("ro eraseKey = %#x", rc)
	}
	if rc := st.eraseNamespace(ro); rc != espErrNVSReadOnly {
		t.Errorf("ro eraseNamespace = %#x", rc)
	}
	if rc := st.commit(ro); rc != espErrNVSReadOnly {
		t.Errorf("ro commit = %#x", rc)
	}

	// eraseNamespace wipes the namespace's entries.
	h3, _ := st.open("wipe", false)
	if rc := st.setPrim(h3, "a", itemTypeU8, 1); rc != espOK {
		t.Fatalf("setPrim = %#x", rc)
	}
	if rc := st.setPrim(h3, "b", itemTypeU8, 2); rc != espOK {
		t.Fatalf("setPrim = %#x", rc)
	}
	if rc := st.commit(h3); rc != espOK {
		t.Fatalf("commit = %#x", rc)
	}
	if rc := st.eraseNamespace(h3); rc != espOK {
		t.Fatalf("eraseNamespace = %#x", rc)
	}
	if _, rc := st.getPrim(h3, "a", itemTypeU8); rc != espErrNVSNotFound {
		t.Errorf("key survived eraseNamespace: %#x", rc)
	}
}

func TestStorePrimitiveTypesAndStagedDeletes(t *testing.T) {
	st, _ := mountedStore(t, 2)
	h, _ := st.open("types", false)
	vals := []struct {
		key  string
		typ  uint8
		v    uint64
		read uint8
	}{
		{"u8", itemTypeU8, 0xAB, itemTypeU8},
		{"i8", itemTypeI8, 0x7F, itemTypeI8},
		{"u16", itemTypeU16, 0x1234, itemTypeU16},
		{"i16", itemTypeI16, 0xFFFE, itemTypeI16},
		{"u32", itemTypeU32, 0x12345678, itemTypeU32},
		{"i32", itemTypeI32, 0x80000000, itemTypeI32},
		{"u64", itemTypeU64, 0x1122334455667788, itemTypeU64},
		{"i64", itemTypeI64, 0x8000000000000001, itemTypeI64},
	}
	for _, c := range vals {
		if rc := st.setPrim(h, c.key, c.typ, c.v); rc != espOK {
			t.Fatalf("setPrim(%s) = %#x", c.key, rc)
		}
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit = %#x", rc)
	}
	for _, c := range vals {
		got, rc := st.getPrim(h, c.key, c.read)
		if rc != espOK {
			t.Fatalf("getPrim(%s) = %#x", c.key, rc)
		}
		var want uint64
		switch c.read {
		case itemTypeU8, itemTypeI8:
			want = c.v & 0xFF
		case itemTypeU16, itemTypeI16:
			want = c.v & 0xFFFF
		case itemTypeU32, itemTypeI32:
			want = c.v & 0xFFFFFFFF
		default:
			want = c.v
		}
		if got != want {
			t.Errorf("getPrim(%s) = %#x, want %#x", c.key, got, want)
		}
	}

	// Unknown datatype on flash: the type switch falls through to NotFound.
	if rc := st.setPrim(h, "odd", 0x99, 1); rc != espOK {
		t.Fatalf("setPrim odd = %#x", rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit odd = %#x", rc)
	}
	if _, rc := st.getPrim(h, "odd", 0x99); rc != espErrNVSNotFound {
		t.Errorf("getPrim unknown type = %#x, want NotFound", rc)
	}

	// Staged delete commits through the delete path.
	if rc := st.eraseKey(h, "u8"); rc != espOK {
		t.Fatalf("eraseKey = %#x", rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit delete = %#x", rc)
	}
	if _, rc := st.getPrim(h, "u8", itemTypeU8); rc != espErrNVSNotFound {
		t.Errorf("deleted key still readable: %#x", rc)
	}

	// listKeys: unknown namespace, and a namespace with no live keys.
	if _, rc := st.listKeys("nope"); rc != espErrNVSNotFound {
		t.Errorf("listKeys unknown = %#x", rc)
	}
	h4, _ := st.open("empty", false)
	if rc := st.setPrim(h4, "only", itemTypeU8, 1); rc != espOK {
		t.Fatalf("setPrim = %#x", rc)
	}
	if rc := st.commit(h4); rc != espOK {
		t.Fatalf("commit = %#x", rc)
	}
	if rc := st.eraseKey(h4, "only"); rc != espOK {
		t.Fatalf("eraseKey = %#x", rc)
	}
	if rc := st.commit(h4); rc != espOK {
		t.Fatalf("commit = %#x", rc)
	}
	if _, rc := st.listKeys("empty"); rc != espErrNVSNotFound {
		t.Errorf("listKeys empty = %#x, want NotFound", rc)
	}
}

func TestStoreCommitErrors(t *testing.T) {
	t.Run("namespace exhaustion", func(t *testing.T) {
		st, _ := mountedStore(t, 2)
		for i := 1; i <= 254; i++ {
			st.nsByIdx[uint8(i)] = "x"
		}
		h, _ := st.open("new", false)
		if rc := st.setPrim(h, "k", itemTypeU8, 1); rc != espOK {
			t.Fatalf("setPrim = %#x", rc)
		}
		if rc := st.commit(h); rc != espErrNVSNoSpace {
			t.Errorf("commit with full ns table = %#x, want NoSpace", rc)
		}
	})
	t.Run("write failure surfaces", func(t *testing.T) {
		st, f := mountedFaultStore(t, 2)
		h, _ := st.open("cfg", false)
		if rc := st.setPrim(h, "k", itemTypeU8, 1); rc != espOK {
			t.Fatalf("setPrim = %#x", rc)
		}
		f.failWriteAt = f.writes + 1
		if rc := st.commit(h); rc != espFail {
			t.Errorf("commit write failure = %#x, want espFail", rc)
		}
	})
	t.Run("eraseNamespace key resolution", func(t *testing.T) {
		st, _ := mountedStore(t, 2)
		h1, _ := st.open("late", false) // nsIndex 0
		h2, _ := st.open("late", false)
		if rc := st.setPrim(h2, "k", itemTypeU8, 5); rc != espOK {
			t.Fatalf("setPrim = %#x", rc)
		}
		if rc := st.commit(h2); rc != espOK {
			t.Fatalf("commit = %#x", rc)
		}
		// h1 resolves its namespace lazily from the map on first use.
		if v, rc := st.getPrim(h1, "k", itemTypeU8); rc != espOK || v != 5 {
			t.Fatalf("getPrim via late handle = %d, %#x", v, rc)
		}
		if rc := st.setPrim(h1, "k2", itemTypeU8, 6); rc != espOK {
			t.Fatalf("setPrim = %#x", rc)
		}
		if rc := st.commit(h1); rc != espOK {
			t.Fatalf("commit via late handle = %#x", rc)
		}
		if v, rc := st.getPrim(h2, "k2", itemTypeU8); rc != espOK || v != 6 {
			t.Fatalf("getPrim k2 = %d, %#x", v, rc)
		}
	})
}

func TestStoreStatsClamp(t *testing.T) {
	st, _ := mountedStore(t, 2)
	st.pages[0].state = pageStateActive
	st.pages[0].usedEntries = 200
	st.pages[1].state = pageStateUninit
	st.pages[1].usedEntries = 0
	stats, rc := st.stats()
	if rc != espOK {
		t.Fatalf("stats = %#x", rc)
	}
	if stats.Available != 0 {
		t.Errorf("Available = %d, want clamped 0", stats.Available)
	}
	if stats.Used != 200 {
		t.Errorf("Used = %d, want 200", stats.Used)
	}
}

func TestStoreStringBlobReadErrors(t *testing.T) {
	t.Run("getString payload read error", func(t *testing.T) {
		st, f := mountedFaultStore(t, 2)
		h, _ := st.open("cfg", false)
		st.setString(h, "s", []byte("hello"))
		if rc := st.commit(h); rc != espOK {
			t.Fatalf("commit = %#x", rc)
		}
		// Reads: namespace table header, string entry header, payload.
		f.failReadAt = f.reads + 3
		if _, rc := st.getString(h, "s"); rc != espFail {
			t.Errorf("getString read failure = %#x, want espFail", rc)
		}
	})
	t.Run("getBlob chunk payload read error", func(t *testing.T) {
		st, f := mountedFaultStore(t, 2)
		h, _ := st.open("cfg", false)
		st.setBlob(h, "b", []byte("hello"))
		if rc := st.commit(h); rc != espOK {
			t.Fatalf("commit = %#x", rc)
		}
		// Reads: ns header, chunk header, BLOB_IDX header (find), then
		// ns header, chunk header again, chunk payload (readBlob).
		f.failReadAt = f.reads + 6
		if _, rc := st.getBlob(h, "b"); rc != espFail {
			t.Errorf("getBlob read failure = %#x, want espFail", rc)
		}
	})
}

// ---- crafted on-flash pages ----

func makeRawPage(state, seq uint32, ver uint8) []byte {
	p := make([]byte, pageSize)
	for i := range p {
		p[i] = 0xFF
	}
	putLe32(p[0:4], state)
	putLe32(p[4:8], seq)
	p[8] = ver
	putLe32(p[28:32], pageHeaderCRC32(p[:]))
	return p
}

func pageSetBitmap(page []byte, idx int, st uint8) {
	byteIdx := bitmapOff + idx/4
	shift := uint((idx % 4) * 2)
	page[byteIdx] = (page[byteIdx] &^ (0x3 << shift)) | ((st & 0x3) << shift)
}

func makeEntryRaw(ns, typ, span, chunk uint8, key string, data8 []byte, payload []byte) [32]byte {
	var raw [32]byte
	for i := range raw {
		raw[i] = 0xFF
	}
	raw[0], raw[1], raw[2], raw[3] = ns, typ, span, chunk
	encodeKey(raw[8:24], key)
	if typ == itemTypeStr || typ == itemTypeBlobData || typ == itemTypeBlobV1 {
		putLe16(raw[24:26], uint16(len(payload)))
		putLe32(raw[28:32], nvsCRC32(0xFFFFFFFF, payload))
	} else if data8 != nil {
		copy(raw[24:32], data8)
	}
	putLe32(raw[4:8], entryCRC32(raw[:]))
	return raw
}

// putEntryRaw places a pre-built entry (and its payload slots) at idx and
// marks its span written in the page bitmap.
func putEntryRaw(page []byte, idx int, raw [32]byte, payload []byte, span int) {
	copy(page[entriesOff+idx*entrySize:], raw[:])
	if span > 1 {
		off := entriesOff + (idx+1)*entrySize
		for i := 0; i < (span-1)*entrySize; i++ {
			page[off+i] = 0xFF
		}
		copy(page[off:], payload)
	}
	for i := 0; i < span; i++ {
		pageSetBitmap(page, idx+i, entryWritten)
	}
}

func writePageRaw(dev *strictNORFlash, pageIdx int, page []byte) {
	copy(dev.data[pageIdx*pageSize:], page)
}

func TestStoreCraftedMountPages(t *testing.T) {
	t.Run("corrupt header erased", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		p0 := makeRawPage(pageStateActive, 1, nvsVersionV2)
		p0[10] ^= 0xFF // break header CRC
		writePageRaw(dev, 0, p0)
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if st.pages[0].state != pageStateActive {
			t.Fatalf("page0 state = %#x", st.pages[0].state)
		}
		if dev.erases == 0 {
			t.Fatal("corrupt page was not erased")
		}
	})
	t.Run("newer version refused", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateActive, 1, nvsVersionV2-1))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espErrNVSNewVersion {
			t.Fatalf("init = %#x, want NewVersion", rc)
		}
	})
	t.Run("unknown state corrupt", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(0x12345678, 1, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if dev.erases == 0 {
			t.Fatal("unknown-state page not erased")
		}
	})
	t.Run("two active pages keep newest", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateActive, 1, nvsVersionV2))
		writePageRaw(dev, 1, makeRawPage(pageStateActive, 2, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if st.activeIdx != 1 || st.pages[0].state != pageStateFull {
			t.Fatalf("active=%d p0=%#x", st.activeIdx, st.pages[0].state)
		}
	})
	t.Run("older active marked full", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateActive, 2, nvsVersionV2))
		writePageRaw(dev, 1, makeRawPage(pageStateActive, 1, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if st.activeIdx != 0 || st.pages[1].state != pageStateFull {
			t.Fatalf("active=%d p1=%#x", st.activeIdx, st.pages[1].state)
		}
	})
	t.Run("dirty uninit page treated corrupt", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		dev.data[100] = 0x00 // non-FF in an uninit page
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if dev.erases == 0 {
			t.Fatal("dirty uninit page not erased")
		}
	})
	t.Run("freeing with no active activates uninit", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateFreeing, 1, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		if st.activeIdx != 1 || st.pages[0].state != pageStateUninit {
			t.Fatalf("active=%d p0=%#x", st.activeIdx, st.pages[0].state)
		}
	})
	t.Run("freeing with no uninit fails", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateFreeing, 1, nvsVersionV2))
		writePageRaw(dev, 1, makeRawPage(pageStateFull, 0, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espErrNVSNoFreePages {
			t.Fatalf("init = %#x, want NoFreePages", rc)
		}
	})
	t.Run("all pages full fails", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		writePageRaw(dev, 0, makeRawPage(pageStateFull, 1, nvsVersionV2))
		writePageRaw(dev, 1, makeRawPage(pageStateFull, 2, nvsVersionV2))
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espErrNVSNoFreePages {
			t.Fatalf("init = %#x, want NoFreePages", rc)
		}
	})
}

func TestStoreScanCorruption(t *testing.T) {
	dev := newStrictNORFlash(t, 2)
	page := makeRawPage(pageStateActive, 1, nvsVersionV2)
	// Slot 0: EMPTY bitmap but dirty bytes -> marked erased.
	page[entriesOff] = 0x42
	// Slot 1: WRITTEN with a bad header CRC -> erased.
	bad := makeEntryRaw(1, itemTypeU8, 1, chunkAny, "bad", []byte{1}, nil)
	putLe32(bad[4:8], 0xDEADBEEF)
	putEntryRaw(page, 1, bad, nil, 1)
	// Slot 2: illegal bitmap state (1) -> erased.
	putEntryRaw(page, 2, makeEntryRaw(1, itemTypeU8, 1, chunkAny, "ill", []byte{1}, nil), nil, 1)
	pageSetBitmap(page, 2, 1)
	// Slot 3: valid header, invalid span for a primitive -> erased.
	putEntryRaw(page, 3, makeEntryRaw(1, itemTypeU8, 2, chunkAny, "span", []byte{1}, nil), nil, 1)
	// Slot 4: string entry with corrupted payload -> erased (span 2).
	payload := []byte("hello")
	putEntryRaw(page, 4, makeEntryRaw(1, itemTypeStr, 2, chunkAny, "str", nil, payload), payload, 2)
	page[entriesOff+5*entrySize] ^= 0xFF // corrupt payload slot
	// Slot 6: valid primitive entry kept.
	putEntryRaw(page, 6, makeEntryRaw(1, itemTypeU8, 1, chunkAny, "good", []byte{7}, nil), nil, 1)
	writePageRaw(dev, 0, page)

	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init = %#x", rc)
	}
	if st.pages[0].usedEntries != 1 {
		t.Fatalf("usedEntries = %d, want 1 (only the good entry)", st.pages[0].usedEntries)
	}
	h, rc := st.open("cfg", false)
	if rc != espOK {
		t.Fatalf("open = %#x", rc)
	}
	// Namespace index 1 was not registered (no namespace table entry), so
	// read through a handle whose nsIndex is forced.
	oh := st.handles[h]
	oh.nsIndex = 1
	if v, rc := st.getPrim(h, "good", itemTypeU8); rc != espOK || v != 7 {
		t.Fatalf("getPrim(good) = %d, %#x", v, rc)
	}
	if _, rc := st.getPrim(h, "str", itemTypeStr); rc != espErrNVSNotFound {
		t.Fatalf("corrupted string survived: %#x", rc)
	}
}

func TestStoreScanReadErrors(t *testing.T) {
	t.Run("dirty empty slot read error", func(t *testing.T) {
		dev := newFaultFlash(t, 2)
		dev.failReadMinOffset = entriesOff // any entry-area read fails
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espFail {
			t.Fatalf("init = %#x, want espFail", rc)
		}
	})
	t.Run("written entry read error", func(t *testing.T) {
		dev := newFaultFlash(t, 2)
		page := makeRawPage(pageStateActive, 1, nvsVersionV2)
		putEntryRaw(page, 0, makeEntryRaw(1, itemTypeU8, 1, chunkAny, "k", []byte{1}, nil), nil, 1)
		writePageRaw(dev.strictNORFlash, 0, page)
		dev.failReadMinOffset = entriesOff
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espFail {
			t.Fatalf("init = %#x, want espFail", rc)
		}
	})
	t.Run("string payload read error", func(t *testing.T) {
		dev := newFaultFlash(t, 2)
		page := makeRawPage(pageStateActive, 1, nvsVersionV2)
		payload := []byte("hello")
		putEntryRaw(page, 0, makeEntryRaw(1, itemTypeStr, 2, chunkAny, "s", nil, payload), payload, 2)
		writePageRaw(dev.strictNORFlash, 0, page)
		dev.failReadMinOffset = entriesOff + entrySize // payload slot only
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espFail {
			t.Fatalf("init = %#x, want espFail", rc)
		}
	})
}

func TestStoreOrphanBlobCleanup(t *testing.T) {
	dev := newStrictNORFlash(t, 2)
	p0 := makeRawPage(pageStateFull, 1, nvsVersionV2)
	p1 := makeRawPage(pageStateActive, 2, nvsVersionV2)

	blobIdx := func(key string, total uint32, chunks, ver uint8) [32]byte {
		var d [8]byte
		putLe32(d[0:4], total)
		d[4], d[5] = chunks, ver
		return makeEntryRaw(1, itemTypeBlobIdx, 1, chunkAny, key, d[:], nil)
	}
	// key "b": two BLOB_IDX entries on different pages; page1 (higher seq) wins.
	putEntryRaw(p0, 0, blobIdx("b", 4, 1, verOffset0), nil, 1)
	putEntryRaw(p1, 0, blobIdx("b", 4, 1, verOffset0), nil, 1)
	// key "b": a newer duplicate on the same page (idx 1 > idx 0) wins.
	putEntryRaw(p1, 1, blobIdx("b", 4, 1, verOffset0), nil, 1)
	// key "b": an older duplicate on page0 at idx 1 loses.
	putEntryRaw(p0, 1, blobIdx("b", 4, 1, verOffset0), nil, 1)
	// BLOB_DATA for "b": matching version kept, other version erased.
	chunkOK := []byte("data")
	putEntryRaw(p1, 2, makeEntryRaw(1, itemTypeBlobData, 2, verOffset0, "b", nil, chunkOK), chunkOK, 2)
	putEntryRaw(p1, 4, makeEntryRaw(1, itemTypeBlobData, 2, verOffset1, "b", nil, chunkOK), chunkOK, 2)
	// Orphan BLOB_DATA (no BLOB_IDX) erased.
	putEntryRaw(p1, 6, makeEntryRaw(1, itemTypeBlobData, 2, verOffset0, "orphan", nil, chunkOK), chunkOK, 2)
	writePageRaw(dev, 0, p0)
	writePageRaw(dev, 1, p1)

	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init = %#x", rc)
	}
	// Count surviving entries per type.
	var idxs, dataChunks int
	var dataKeys []string
	st.forEachEntryLocked(func(pm *pageMeta, idx int, e *nvsEntry) bool {
		switch e.datatype {
		case itemTypeBlobIdx:
			idxs++
		case itemTypeBlobData:
			dataChunks++
			dataKeys = append(dataKeys, e.key)
		}
		return true
	})
	if idxs != 1 {
		t.Errorf("surviving BLOB_IDX = %d, want 1", idxs)
	}
	if dataChunks != 1 || len(dataKeys) != 1 || dataKeys[0] != "b" {
		t.Errorf("surviving BLOB_DATA = %d %v, want one chunk of b", dataChunks, dataKeys)
	}
}

func TestStoreV1BlobRead(t *testing.T) {
	dev := newStrictNORFlash(t, 2)
	page := makeRawPage(pageStateActive, 1, nvsVersionV2)
	payload := []byte("v1data")
	putEntryRaw(page, 0, makeEntryRaw(1, itemTypeBlobV1, 2, chunkAny, "old", nil, payload), payload, 2)
	writePageRaw(dev, 0, page)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init = %#x", rc)
	}
	h, _ := st.open("cfg", false)
	st.handles[h].nsIndex = 1
	b, rc := st.getBlob(h, "old")
	if rc != espOK || !bytes.Equal(b, payload) {
		t.Fatalf("getBlob(v1) = %q, %#x", b, rc)
	}
}

func TestStoreV1BlobReadError(t *testing.T) {
	dev := newFaultFlash(t, 2)
	page := makeRawPage(pageStateActive, 1, nvsVersionV2)
	payload := []byte("v1data")
	putEntryRaw(page, 0, makeEntryRaw(1, itemTypeBlobV1, 2, chunkAny, "old", nil, payload), payload, 2)
	writePageRaw(dev.strictNORFlash, 0, page)
	dev.failReadMinOffset = entriesOff + entrySize
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espFail {
		t.Fatalf("init = %#x", rc)
	}
}

func TestStoreBlobChunkErrors(t *testing.T) {
	t.Run("missing chunk", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		page := makeRawPage(pageStateActive, 1, nvsVersionV2)
		var d [8]byte
		putLe32(d[0:4], 4)
		d[4], d[5] = 1, verOffset0
		putEntryRaw(page, 0, makeEntryRaw(1, itemTypeBlobIdx, 1, chunkAny, "b", d[:], nil), nil, 1)
		writePageRaw(dev, 0, page)
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		h, _ := st.open("cfg", false)
		st.handles[h].nsIndex = 1
		if _, rc := st.getBlob(h, "b"); rc != espErrNVSNotFound {
			t.Errorf("getBlob missing chunk = %#x, want NotFound", rc)
		}
	})
	t.Run("size mismatch", func(t *testing.T) {
		dev := newStrictNORFlash(t, 2)
		page := makeRawPage(pageStateActive, 1, nvsVersionV2)
		var d [8]byte
		putLe32(d[0:4], 10) // claims 10 bytes
		d[4], d[5] = 1, verOffset0
		putEntryRaw(page, 0, makeEntryRaw(1, itemTypeBlobIdx, 1, chunkAny, "b", d[:], nil), nil, 1)
		chunk := []byte("data") // only 4 bytes
		putEntryRaw(page, 1, makeEntryRaw(1, itemTypeBlobData, 2, verOffset0, "b", nil, chunk), chunk, 2)
		writePageRaw(dev, 0, page)
		st := newStore(dev, 0, uint32(len(dev.data)))
		if rc := st.init(); rc != espOK {
			t.Fatalf("init = %#x", rc)
		}
		h, _ := st.open("cfg", false)
		st.handles[h].nsIndex = 1
		if _, rc := st.getBlob(h, "b"); rc != espErrNVSNotFound {
			t.Errorf("getBlob size mismatch = %#x, want NotFound", rc)
		}
	})
	t.Run("non-blob datatype", func(t *testing.T) {
		st, _ := mountedStore(t, 2)
		e := nvsEntry{datatype: itemTypeU8}
		if _, rc := st.readBlobFlashLocked(1, "k", &e, &st.pages[0], 0); rc != espErrNVSTypeMismatch {
			t.Errorf("readBlobFlashLocked(U8) = %#x, want TypeMismatch", rc)
		}
	})
}

func TestStoreListKeysAndEraseKeyDirect(t *testing.T) {
	st, _ := mountedStore(t, 2)
	if _, rc := st.listKeys("absent"); rc != espErrNVSNotFound {
		t.Errorf("listKeys absent = %#x", rc)
	}
	if rc := st.eraseKeyFlashLocked(1, "nope"); rc != espErrNVSNotFound {
		t.Errorf("eraseKeyFlashLocked missing = %#x, want NotFound", rc)
	}
	// findFlashEntryLocked mismatch flag.
	dev := newStrictNORFlash(t, 2)
	page := makeRawPage(pageStateActive, 1, nvsVersionV2)
	putEntryRaw(page, 0, makeEntryRaw(1, itemTypeU8, 1, chunkAny, "k", []byte{1}, nil), nil, 1)
	writePageRaw(dev, 0, page)
	st2 := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st2.init(); rc != espOK {
		t.Fatalf("init = %#x", rc)
	}
	_, _, _, found, mismatch := st2.findFlashEntryLocked(1, "k", itemTypeStr)
	if found || !mismatch {
		t.Errorf("findFlashEntry mismatch = found:%v mismatch:%v, want false/true", found, mismatch)
	}
	_ = errors.Is
}
