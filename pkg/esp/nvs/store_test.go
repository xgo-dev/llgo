//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package nvs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// strictNORFlash enforces real SPI NOR flash physics: programming may only
// clear 1-bits to 0-bits; attempting to turn a 0-bit into a 1-bit without
// erasing the sector first fails the test immediately.
type strictNORFlash struct {
	t      *testing.T
	data   []byte
	erases int
}

func newStrictNORFlash(t *testing.T, numSectors int) *strictNORFlash {
	t.Helper()
	b := make([]byte, numSectors*pageSize)
	for i := range b {
		b[i] = 0xFF
	}
	return &strictNORFlash{t: t, data: b}
}

func (f *strictNORFlash) SectorSize() uint32 { return pageSize }

func (f *strictNORFlash) Read(offset uint32, dst []byte) error {
	if int(offset)+len(dst) > len(f.data) {
		return flash.ErrBadArgs
	}
	copy(dst, f.data[offset:int(offset)+len(dst)])
	return nil
}

func (f *strictNORFlash) Write(offset uint32, src []byte) error {
	if int(offset)+len(src) > len(f.data) {
		return flash.ErrBadArgs
	}
	for i, b := range src {
		cur := f.data[int(offset)+i]
		// Turning a 0-bit into a 1-bit is physically impossible on NOR flash.
		if (^cur & b) != 0 {
			f.t.Fatalf("illegal NOR flash 0->1 bit flip at offset %#x: cur=%#02x write=%#02x",
				int(offset)+i, cur, b)
		}
		f.data[int(offset)+i] = cur & b
	}
	return nil
}

func (f *strictNORFlash) EraseSector(sector uint32) error {
	off := int(sector) * pageSize
	if off+pageSize > len(f.data) {
		return flash.ErrBadArgs
	}
	for i := 0; i < pageSize; i++ {
		f.data[off+i] = 0xFF
	}
	f.erases++
	return nil
}

func TestStoreCRUDCommitAndRemount(t *testing.T) {
	dev := newStrictNORFlash(t, 6)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init failed: %#x", rc)
	}

	h, rc := st.open("cfg", false)
	if rc != espOK {
		t.Fatalf("open failed: %#x", rc)
	}

	// Uncommitted write is visible through same handle, discarded on Close.
	if rc := st.setPrim(h, "temp", itemTypeU8, 99); rc != espOK {
		t.Fatalf("setPrim temp: %#x", rc)
	}
	if v, rc := st.getPrim(h, "temp", itemTypeU8); rc != espOK || v != 99 {
		t.Fatalf("getPrim staged temp = (%d, %#x), want (99, 0)", v, rc)
	}
	st.close(h)

	h, rc = st.open("cfg", false)
	if rc != espOK {
		t.Fatalf("re-open: %#x", rc)
	}
	if _, rc := st.getPrim(h, "temp", itemTypeU8); rc != espErrNVSNotFound {
		t.Fatalf("uncommitted key survived Close: rc=%#x", rc)
	}

	// Stage multiple types and commit.
	blob := []byte{0x00, 0x01, 0xFE, 0xFF, 0x42, 0x99}
	if rc := st.setPrim(h, "u8k", itemTypeU8, 0xAB); rc != espOK {
		t.Fatal(rc)
	}
	negI32 := int32(-123456)
	if rc := st.setPrim(h, "i32k", itemTypeI32, uint64(uint32(negI32))); rc != espOK {
		t.Fatal(rc)
	}
	if rc := st.setPrim(h, "u64k", itemTypeU64, 0x1122334455667788); rc != espOK {
		t.Fatal(rc)
	}
	if rc := st.setString(h, "ssid", []byte("llgo-ap")); rc != espOK {
		t.Fatal(rc)
	}
	if rc := st.setBlob(h, "key", blob); rc != espOK {
		t.Fatal(rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit failed: %#x", rc)
	}
	st.close(h)

	// Remount from scratch on the same flash image (simulates power cycle).
	st2 := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st2.init(); rc != espOK {
		t.Fatalf("remount init failed: %#x", rc)
	}
	h2, rc := st2.open("cfg", false)
	if rc != espOK {
		t.Fatalf("remount open failed: %#x", rc)
	}
	if v, rc := st2.getPrim(h2, "u8k", itemTypeU8); rc != espOK || v != 0xAB {
		t.Fatalf("u8k = (%#x, %#x)", v, rc)
	}
	if v, rc := st2.getPrim(h2, "i32k", itemTypeI32); rc != espOK || int32(uint32(v)) != -123456 {
		t.Fatalf("i32k = (%d, %#x)", int32(uint32(v)), rc)
	}
	if v, rc := st2.getPrim(h2, "u64k", itemTypeU64); rc != espOK || v != 0x1122334455667788 {
		t.Fatalf("u64k = (%#x, %#x)", v, rc)
	}
	if b, rc := st2.getString(h2, "ssid"); rc != espOK || string(b) != "llgo-ap\x00" {
		t.Fatalf("ssid = (%q, %#x)", b, rc)
	}
	if b, rc := st2.getBlob(h2, "key"); rc != espOK || !bytes.Equal(b, blob) {
		t.Fatalf("key = (%x, %#x)", b, rc)
	}

	keys, rc := st2.listKeys("cfg")
	if rc != espOK || len(keys) != 5 {
		t.Fatalf("listKeys = (%v, %#x), want 5 keys", keys, rc)
	}
	stats, rc := st2.stats()
	if rc != espOK || stats.Namespaces != 1 || stats.Used == 0 {
		t.Fatalf("unexpected stats: %+v rc=%#x", stats, rc)
	}

	// Delete + commit + remount.
	if rc := st2.eraseKey(h2, "ssid"); rc != espOK {
		t.Fatalf("eraseKey: %#x", rc)
	}
	if rc := st2.commit(h2); rc != espOK {
		t.Fatalf("commit delete: %#x", rc)
	}
	st3 := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st3.init(); rc != espOK {
		t.Fatalf("remount3: %#x", rc)
	}
	h3, _ := st3.open("cfg", true)
	if _, rc := st3.getString(h3, "ssid"); rc != espErrNVSNotFound {
		t.Fatalf("deleted key still found: rc=%#x", rc)
	}
}

func TestStoreMultiChunkBlobAndGCWearLeveling(t *testing.T) {
	// 4 pages = 16 KiB: tight enough to force multiple GC compactions.
	dev := newStrictNORFlash(t, 4)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init: %#x", rc)
	}
	h, rc := st.open("phy", false)
	if rc != espOK {
		t.Fatalf("open: %#x", rc)
	}

	// Write a 5100-byte blob (exceeds 4000-byte single-page chunk limit).
	big1 := make([]byte, 5100)
	for i := range big1 {
		big1[i] = byte((i*7 + 3) & 0xFF)
	}
	if rc := st.setBlob(h, "cal", big1); rc != espOK {
		t.Fatalf("setBlob big1: %#x", rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit big1: %#x", rc)
	}

	// Overwrite big1 with big2 (exercises VerOffset 0x00 -> 0x80 atomic swap).
	big2 := make([]byte, 4500)
	for i := range big2 {
		big2[i] = byte((i*13 + 9) & 0xFF)
	}
	if rc := st.setBlob(h, "cal", big2); rc != espOK {
		t.Fatalf("setBlob big2: %#x", rc)
	}
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit big2: %#x", rc)
	}

	// Repeatedly update a counter 300 times to trigger several full-page GC cycles.
	for i := uint32(1); i <= 300; i++ {
		if rc := st.setPrim(h, "boot", itemTypeU32, uint64(i)); rc != espOK {
			t.Fatalf("setPrim boot=%d: %#x", i, rc)
		}
		if rc := st.commit(h); rc != espOK {
			t.Fatalf("commit boot=%d: %#x", i, rc)
		}
	}
	if dev.erases < 2 {
		t.Fatalf("expected >= 2 GC sector erases, got %d", dev.erases)
	}

	// Remount and verify both big2 and boot=300 survived all GC cycles intact.
	st2 := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st2.init(); rc != espOK {
		t.Fatalf("remount: %#x", rc)
	}
	h2, rc := st2.open("phy", true)
	if rc != espOK {
		t.Fatalf("open ro: %#x", rc)
	}
	gotBlob, rc := st2.getBlob(h2, "cal")
	if rc != espOK || !bytes.Equal(gotBlob, big2) {
		t.Fatalf("big2 mismatch after GC: rc=%#x len=%d", rc, len(gotBlob))
	}
	gotBoot, rc := st2.getPrim(h2, "boot", itemTypeU32)
	if rc != espOK || gotBoot != 300 {
		t.Fatalf("boot = (%d, %#x), want 300", gotBoot, rc)
	}
}

func TestStorePowerLossRecovery(t *testing.T) {
	dev := newStrictNORFlash(t, 4)
	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("init: %#x", rc)
	}
	h, _ := st.open("sys", false)
	_ = st.setString(h, "ver", []byte("v1"))
	_ = st.setPrim(h, "cnt", itemTypeU32, 42)
	if rc := st.commit(h); rc != espOK {
		t.Fatalf("commit: %#x", rc)
	}

	// Simulate an interrupted GC: mark page 0 FREEING directly in flash.
	var freeing [4]byte
	binary.LittleEndian.PutUint32(freeing[:], pageStateFreeing)
	if err := dev.Write(0, freeing[:]); err != nil {
		t.Fatal(err)
	}

	// Remount must finish migrating live entries out of page 0 and erase page 0.
	st2 := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st2.init(); rc != espOK {
		t.Fatalf("recovery init failed: %#x", rc)
	}
	h2, rc := st2.open("sys", true)
	if rc != espOK {
		t.Fatalf("open after recovery: %#x", rc)
	}
	if b, rc := st2.getString(h2, "ver"); rc != espOK || string(b) != "v1\x00" {
		t.Fatalf("ver after crash recovery = (%q, %#x)", b, rc)
	}
	if v, rc := st2.getPrim(h2, "cnt", itemTypeU32); rc != espOK || v != 42 {
		t.Fatalf("cnt after crash recovery = (%d, %#x)", v, rc)
	}
}

// TestStoreIDFOnDiskBinaryCompatibility pins exact byte-for-byte compatibility
// with ESP-IDF's NVS on-disk page header, entry encoding, and esp_rom_crc32_le
// checksums (verified against ESP-IDF v6.1.1 part_old_blob_format.bin).
func TestStoreIDFOnDiskBinaryCompatibility(t *testing.T) {
	// Golden v2 page header (seq=0, version=0xFE): CRC32 must match zlib(0xFFFFFFFF).
	var hdr [32]byte
	for i := range hdr {
		hdr[i] = 0xFF
	}
	binary.LittleEndian.PutUint32(hdr[0:4], pageStateActive)
	binary.LittleEndian.PutUint32(hdr[4:8], 0)
	hdr[8] = nvsVersionV2
	if got, want := pageHeaderCRC32(hdr[:]), uint32(0xb9ba2d84); got != want {
		t.Fatalf("v2 pageHeaderCRC32 = %#x, want %#x", got, want)
	}

	// Golden entry0 from ESP-IDF v6.1.1 part_old_blob_format.bin:
	// nsIndex=0, type=U8(1), span=1, chunk=0xFF, key="dummyNamespace", val=1.
	var entry [32]byte
	for i := range entry {
		entry[i] = 0xFF
	}
	entry[0] = nsIndexTable
	entry[1] = itemTypeU8
	entry[2] = 1
	entry[3] = chunkAny
	encodeKey(entry[8:24], "dummyNamespace")
	entry[24] = 1
	if got, want := entryCRC32(entry[:]), uint32(0x07a43ec9); got != want {
		t.Fatalf("IDF golden entry0 CRC32 = %#x, want %#x", got, want)
	}

	// Mount a synthetic ESP-IDF v1 page (version=0xFF, header CRC 0xdcdd16c2)
	// and verify our v2 store reads the namespace seamlessly.
	dev := newStrictNORFlash(t, 2)
	binary.LittleEndian.PutUint32(dev.data[0:4], pageStateActive)
	binary.LittleEndian.PutUint32(dev.data[4:8], 0)
	dev.data[8] = 0xFF // v1
	binary.LittleEndian.PutUint32(dev.data[28:32], 0xdcdd16c2)
	bitmapSet((*[32]byte)(dev.data[32:64]), 0, entryWritten)
	binary.LittleEndian.PutUint32(entry[4:8], 0x07a43ec9)
	copy(dev.data[64:96], entry[:])

	st := newStore(dev, 0, uint32(len(dev.data)))
	if rc := st.init(); rc != espOK {
		t.Fatalf("mount IDF v1 page failed: %#x", rc)
	}
	if idx, ok := st.namespaces["dummyNamespace"]; !ok || idx != 1 {
		t.Fatalf("expected dummyNamespace=1, got (%d, %v)", idx, ok)
	}
}
