package firmware

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestESP32C3FlashSectionPlacement(t *testing.T) {
	code, ok := esp32c3FlashOffset(0x42000004)
	if !ok {
		t.Fatal("code address was not mapped to flash")
	}
	data, ok := esp32c3FlashOffset(0x3c000007)
	if !ok {
		t.Fatal("read-only data address was not mapped to flash")
	}
	out := bytes.NewBuffer([]byte{0xe9, 1})
	err := appendESP32C3FlashSections(out, []*espImageSegment{
		{addr: data, data: []byte{11, 12}},
		{addr: code, data: []byte{1, 2, 3}},
	}, espFlashImageSize)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0xe9, 1, 0xff, 0xff, 1, 2, 3, 11, 12}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("image = %x, want %x", out.Bytes(), want)
	}
}

func TestESP32C3FlashSectionBounds(t *testing.T) {
	for _, offset := range []uint32{0, espFlashImageSize - 1} {
		out := bytes.NewBuffer([]byte{0xe9})
		if err := appendESP32C3FlashSections(out, []*espImageSegment{{addr: offset, data: []byte{1, 2}}}, espFlashImageSize); err == nil {
			t.Errorf("accepted two bytes at offset %#x with a boot image present", offset)
		}
	}
}

func TestEmitESPImageHeaderChecksumAndSHA256(t *testing.T) {
	dir := t.TempDir()
	// Include unsorted PROGBITS + INIT_ARRAY + non-alloc/NOBITS sections to verify
	// filtering, 4-byte padding, address sorting, XOR checksum, and SHA-256 digest.
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "esp32.elf"), syntheticELFSpec{
		machine: elf.EM_RISCV,
		entry:   0x40380000,
		sections: []syntheticSection{
			{name: ".rodata", typ: elf.SHT_INIT_ARRAY, flags: elf.SHF_ALLOC, addr: 0x3fc80010, data: []byte{0x11, 0x22, 0x33}},
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x40380000, data: []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee}},
			{name: ".bss", typ: elf.SHT_NOBITS, flags: elf.SHF_ALLOC | elf.SHF_WRITE, addr: 0x3fc90000, size: 64},
			{name: ".comment", typ: elf.SHT_PROGBITS, flags: 0, addr: 0, data: []byte("ignored")},
		},
	})

	t.Run("esp32_bin_and_img_match", func(t *testing.T) {
		binPath := filepath.Join(dir, "app-esp32.bin")
		imgPath := filepath.Join(dir, "app-esp32.img")
		if err := EmitESPImage(elfPath, binPath, "esp32"); err != nil {
			t.Fatalf("EmitESPImage(esp32): %v", err)
		}
		if err := EmitESPImage(elfPath, imgPath, "esp32-img"); err != nil {
			t.Fatalf("EmitESPImage(esp32-img): %v", err)
		}
		binRaw, err := os.ReadFile(binPath)
		if err != nil {
			t.Fatal(err)
		}
		imgRaw, err := os.ReadFile(imgPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(imgRaw) != espFlashImageSize {
			t.Fatalf("esp32-img length = %d, want %d", len(imgRaw), espFlashImageSize)
		}
		// First 4096 bytes of esp32-img are zero padding; image at 0x1000 matches standalone .bin.
		for i := range 4096 {
			if imgRaw[i] != 0 {
				t.Fatalf("esp32-img prefix byte %d = %#x, want 0", i, imgRaw[i])
			}
		}
		if !bytes.Equal(imgRaw[4096:4096+len(binRaw)], binRaw) {
			t.Fatal("esp32-img image payload at 0x1000 differs from standalone esp32 .bin")
		}

		verifyESP32HeaderAndDigest(t, binRaw, 0x0000, 0x1f, 0x40380000, []espImageSegment{
			{addr: 0x3fc80010, data: []byte{0x11, 0x22, 0x33, 0x00}},
			{addr: 0x40380000, data: []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x00, 0x00, 0x00}},
		})
	})

	t.Run("esp32c3_img_starts_at_zero", func(t *testing.T) {
		imgPath := filepath.Join(dir, "app-esp32c3.img")
		if err := EmitESPImage(elfPath, imgPath, "esp32c3-img"); err != nil {
			t.Fatalf("EmitESPImage(esp32c3-img): %v", err)
		}
		imgRaw, err := os.ReadFile(imgPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(imgRaw) != espFlashImageSize {
			t.Fatalf("esp32c3-img length = %d, want %d", len(imgRaw), espFlashImageSize)
		}
		// Compute exact standalone image length: header(24) + seg1(8+4) + seg2(8+8) = 52 -> padded to 64 + 32 sha256 = 96.
		verifyESP32HeaderAndDigest(t, imgRaw[:96], 0x0005, 0x1f, 0x40380000, []espImageSegment{
			{addr: 0x3fc80010, data: []byte{0x11, 0x22, 0x33, 0x00}},
			{addr: 0x40380000, data: []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x00, 0x00, 0x00}},
		})
	})

	t.Run("esp8266_header_and_checksum", func(t *testing.T) {
		binPath := filepath.Join(dir, "app-esp8266.bin")
		if err := EmitESPImage(elfPath, binPath, "esp8266"); err != nil {
			t.Fatalf("EmitESPImage(esp8266): %v", err)
		}
		raw, err := os.ReadFile(binPath)
		if err != nil {
			t.Fatal(err)
		}
		if raw[0] != 0xE9 || raw[1] != 2 || raw[2] != 0 || raw[3] != 0x20 {
			t.Fatalf("esp8266 header = %x", raw[:8])
		}
		if gotEntry := binary.LittleEndian.Uint32(raw[4:8]); gotEntry != 0x40380000 {
			t.Fatalf("esp8266 entry = %#x, want 0x40380000", gotEntry)
		}
		if len(raw)%16 != 0 {
			t.Fatalf("esp8266 image length %d is not 16-byte aligned", len(raw))
		}
		wantChecksum := byte(0xef) ^ 0x11 ^ 0x22 ^ 0x33 ^ 0xaa ^ 0xbb ^ 0xcc ^ 0xdd ^ 0xee
		if raw[len(raw)-1] != wantChecksum {
			t.Fatalf("esp8266 checksum = %#x, want %#x", raw[len(raw)-1], wantChecksum)
		}
	})

	t.Run("esp32c3_flash_mapped_img", func(t *testing.T) {
		flashELF := writeSyntheticELF32(t, filepath.Join(dir, "esp32c3-flash.elf"), syntheticELFSpec{
			machine: elf.EM_RISCV,
			entry:   0x40380000,
			sections: []syntheticSection{
				{name: ".iram", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x40380000, data: []byte{1, 2, 3, 4}},
				{name: ".flash.text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x42010000, data: []byte{0xde, 0xad, 0xbe, 0xef}},
				{name: ".flash.rodata", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x3c020000, data: []byte("hello")},
			},
		})
		imgPath := filepath.Join(dir, "c3-flash.img")
		if err := EmitESPImage(flashELF, imgPath, "esp32c3-flash-img"); err != nil {
			t.Fatalf("EmitESPImage(esp32c3-flash-img): %v", err)
		}
		raw, err := os.ReadFile(imgPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) != espFlashImageSize {
			t.Fatalf("flash img len = %d, want %d", len(raw), espFlashImageSize)
		}
		// Header spi_speed_size must be 0x2f (4 MiB) and segmentCount must only count SRAM segment (1).
		if raw[0] != 0xE9 || raw[1] != 1 || raw[3] != 0x2f {
			t.Fatalf("esp32c3-flash header = %x", raw[:8])
		}
		if !bytes.Equal(raw[0x10000:0x10004], []byte{0xde, 0xad, 0xbe, 0xef}) {
			t.Fatalf("flash.text at 0x10000 = %x", raw[0x10000:0x10004])
		}
		if string(raw[0x20000:0x20005]) != "hello" {
			t.Fatalf("flash.rodata at 0x20000 = %q", raw[0x20000:0x20005])
		}
		if raw[0x20005] != 0xff || raw[len(raw)-1] != 0xff {
			t.Fatalf("expected 0xff flash fill bytes, got %#x / %#x", raw[0x20005], raw[len(raw)-1])
		}
	})

	t.Run("unknown_format_error", func(t *testing.T) {
		err := EmitESPImage(elfPath, filepath.Join(dir, "bad.bin"), "esp999")
		if err == nil || !strings.Contains(err.Error(), "unknown ESP binary format") {
			t.Fatalf("EmitESPImage(esp999) error = %v", err)
		}
	})
}

func verifyESP32HeaderAndDigest(t *testing.T, raw []byte, wantChipID uint16, wantSPISpeedSize uint8, wantEntry uint32, wantSegs []espImageSegment) {
	t.Helper()
	if len(raw) < 24+32 {
		t.Fatalf("image too short: %d bytes", len(raw))
	}
	if raw[0] != 0xE9 {
		t.Fatalf("magic = %#x, want 0xe9", raw[0])
	}
	if int(raw[1]) != len(wantSegs) {
		t.Fatalf("segment count = %d, want %d", raw[1], len(wantSegs))
	}
	if raw[2] != 2 || raw[3] != wantSPISpeedSize {
		t.Fatalf("spi mode/speed = (%#x, %#x), want (0x2, %#x)", raw[2], raw[3], wantSPISpeedSize)
	}
	if entry := binary.LittleEndian.Uint32(raw[4:8]); entry != wantEntry {
		t.Fatalf("entry = %#x, want %#x", entry, wantEntry)
	}
	if raw[8] != 0xEE {
		t.Fatalf("wp_pin = %#x, want 0xee", raw[8])
	}
	if chipID := binary.LittleEndian.Uint16(raw[12:14]); chipID != wantChipID {
		t.Fatalf("chip_id = %#x, want %#x", chipID, wantChipID)
	}
	if raw[23] != 1 {
		t.Fatalf("hash_appended = %d, want 1", raw[23])
	}

	off := 24
	wantChecksum := uint8(0xef)
	for i, seg := range wantSegs {
		gotAddr := binary.LittleEndian.Uint32(raw[off : off+4])
		gotLen := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		off += 8
		if gotAddr != seg.addr || int(gotLen) != len(seg.data) {
			t.Fatalf("segment %d header = (%#x, %d), want (%#x, %d)", i, gotAddr, gotLen, seg.addr, len(seg.data))
		}
		if !bytes.Equal(raw[off:off+int(gotLen)], seg.data) {
			t.Fatalf("segment %d data mismatch", i)
		}
		for _, b := range seg.data {
			wantChecksum ^= b
		}
		off += int(gotLen)
	}

	bodyLen := len(raw) - sha256.Size
	if bodyLen%16 != 0 {
		t.Fatalf("body length %d is not 16-byte aligned", bodyLen)
	}
	if raw[bodyLen-1] != wantChecksum {
		t.Fatalf("checksum = %#x, want %#x", raw[bodyLen-1], wantChecksum)
	}
	wantHash := sha256.Sum256(raw[:bodyLen])
	if !bytes.Equal(raw[bodyLen:], wantHash[:]) {
		t.Fatalf("SHA-256 mismatch:\ngot:  %x\nwant: %x", raw[bodyLen:], wantHash[:])
	}
}

func TestESPFlashCapacityAndSizeCode(t *testing.T) {
	for mb, want := range map[int]int{0: 4 << 20, 1: 1 << 20, 16: 16 << 20, 128: 128 << 20} {
		if got := espFlashCapacity(mb); got != want {
			t.Errorf("espFlashCapacity(%d) = %d, want %d", mb, got, want)
		}
	}
	for mb, want := range map[int]uint8{1: 0, 2: 1, 4: 2, 8: 3, 16: 4, 32: 5, 64: 6, 128: 7} {
		got, ok := espFlashSizeCode(mb)
		if !ok || got != want {
			t.Errorf("espFlashSizeCode(%d) = %d, %v; want %d, true", mb, got, ok, want)
		}
	}
	for _, mb := range []int{0, 3, 12, 256} {
		if _, ok := espFlashSizeCode(mb); ok {
			t.Errorf("espFlashSizeCode(%d) accepted", mb)
		}
	}
	for _, tc := range []struct {
		detail string
		want   int
		bad    bool
	}{
		{"", 0, false},
		{"16", 16, false},
		{"0", 0, true},
		{"-1", 0, true},
		{"x", 0, true},
	} {
		got, err := parseESPFlashSize(tc.detail)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("parseESPFlashSize(%q) = %d, %v; want %d bad=%v", tc.detail, got, err, tc.want, tc.bad)
		}
	}
}

func TestESP32S3FlashLayoutAndRegion(t *testing.T) {
	const ramSize = 0x20000
	iromAddr := uint32(0x42000000)
	dromAddr := uint32(0x3c000000)
	iromLen, dromLen := 3<<20, 2<<20
	iromOff, dromOff, err := esp32s3FlashLayout(ramSize, iromAddr, iromLen, dromAddr, dromLen, 16<<20)
	if err != nil {
		t.Fatalf("16 MiB flash rejected: %v", err)
	}
	if iromOff != 0x20000 || dromOff != 0x320000 {
		t.Errorf("layout = (%#x, %#x), want (0x20000, 0x320000)", iromOff, dromOff)
	}
	if _, _, err := esp32s3FlashLayout(ramSize, iromAddr, iromLen, dromAddr, dromLen, 4<<20); err == nil {
		t.Error("layout ending past 4 MiB accepted for a 4 MiB flash")
	}
	if _, _, err := esp32s3FlashLayout(ramSize, iromAddr, iromLen, dromAddr, dromLen, dromOff+dromLen); err != nil {
		t.Errorf("layout ending exactly at flash end rejected: %v", err)
	}
	for _, addr := range []uint32{0x3C000000, 0x42010000} {
		if !esp32s3FlashRegion(addr) {
			t.Errorf("flash address %#x not recognized", addr)
		}
	}
	for _, addr := range []uint32{0x3FC88000, 0x40378000, 0x60000000} {
		if esp32s3FlashRegion(addr) {
			t.Errorf("RAM address %#x classified as flash", addr)
		}
	}
	if got := esp32s3FlashOffset(0x9c0, 0x42000000); got != 0x10000 {
		t.Errorf("IROM offset = %#x, want 0x10000", got)
	}
	if got := esp32s3FlashOffset(0x195f4, 0x3c010000); got != 0x20000 {
		t.Errorf("DROM offset = %#x, want 0x20000", got)
	}
}

func TestESPImageFlashSizeHeader(t *testing.T) {
	dir := t.TempDir()
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "s3.elf"), syntheticELFSpec{
		machine: elf.EM_XTENSA,
		entry:   0x40380000,
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x40380000, data: []byte{1, 2, 3, 4}},
		},
	})
	out := filepath.Join(dir, "s3.bin")
	if err := EmitESPImageWithDetail(elfPath, out, "esp32s3", "16"); err != nil {
		t.Fatalf("EmitESPImageWithDetail(esp32s3,16): %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if raw[0] != 0xE9 || raw[3] != 0x4f {
		t.Fatalf("esp32s3 header = %x, want spi_speed_size 0x4f (16 MiB)", raw[:8])
	}
	if got := binary.LittleEndian.Uint16(raw[12:14]); got != 0x0009 {
		t.Fatalf("esp32s3 chip id = %#x, want 0x0009", got)
	}
	if err := EmitESPImageWithDetail(elfPath, out, "esp32s3", "bad"); err == nil {
		t.Fatal("invalid flash-size accepted")
	}
}

func TestESP32S3FlashBootloaderImage(t *testing.T) {
	dir := t.TempDir()
	// The linker script places the mapped segments at file-offset-congruent
	// virtual addresses; keep that invariant in the synthetic layout.
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "s3-flash.elf"), syntheticELFSpec{
		machine: elf.EM_XTENSA,
		entry:   0x40380000,
		sections: []syntheticSection{
			{name: ".rodata", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x3c00002c, data: []byte{0x31, 0x32, 0x33, 0x34}},
			{name: ".data", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_WRITE, addr: 0x3fc8c000, data: []byte{1, 2, 3, 4}},
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x42000038, data: []byte{5, 6, 7, 8}},
		},
	})
	out := filepath.Join(dir, "s3-flash.bin")
	if err := EmitESPImageWithDetail(elfPath, out, "esp32s3-flash", "16"); err != nil {
		t.Fatalf("EmitESPImageWithDetail(esp32s3-flash): %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if raw[0] != 0xE9 || raw[1] != 3 || raw[3] != 0x4f {
		t.Fatalf("esp32s3-flash header = %x, want 3 segments and 16 MiB flash", raw[:8])
	}
	if got := binary.LittleEndian.Uint16(raw[12:14]); got != 0x0009 {
		t.Fatalf("esp32s3-flash chip id = %#x, want 0x0009", got)
	}
	// Segments must be RAM (.data), DROM (.rodata), IROM (.text) in that
	// order; each mapped segment's file data offset must agree with its load
	// address modulo the fixed 64 KiB S3 MMU page size.
	off := 24
	wantAddr := []uint32{0x3fc8c000, 0x3c00002c, 0x42000038}
	for i, want := range wantAddr {
		if off+8 > len(raw) {
			t.Fatalf("segment %d header truncated", i)
		}
		addr := binary.LittleEndian.Uint32(raw[off : off+4])
		length := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		if addr != want {
			t.Fatalf("segment %d load addr = %#x, want %#x", i, addr, want)
		}
		if i > 0 && (off+8)%0x10000 != int(addr%0x10000) {
			t.Fatalf("segment %d data offset %#x not congruent with load addr %#x", i, off+8, addr)
		}
		off += 8 + int(length)
	}
}

func TestESP32S31ImageHeaderAndSegmentAlignment(t *testing.T) {
	dir := t.TempDir()
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "s31.elf"), syntheticELFSpec{
		machine: elf.EM_RISCV,
		entry:   0x40001000,
		sections: []syntheticSection{
			{name: ".data", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_WRITE, addr: 0x3fc80000, data: []byte{1, 2, 3, 4}},
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x40001000, data: []byte{5, 6, 7, 8}},
			{name: ".text2", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x40001004, data: []byte{9, 10, 11, 12}},
		},
	})
	out := filepath.Join(dir, "s31.bin")
	if err := EmitESPImage(elfPath, out, "esp32s31"); err != nil {
		t.Fatalf("EmitESPImage(esp32s31): %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if raw[0] != 0xE9 || raw[1] != 2 {
		t.Fatalf("esp32s31 header = %x, want 2 segments (.data and merged .text)", raw[:8])
	}
	if got := binary.LittleEndian.Uint16(raw[12:14]); got != 0x0020 {
		t.Fatalf("esp32s31 chip id = %#x, want 0x0020", got)
	}
}
