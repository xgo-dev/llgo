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
	})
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
		if err := appendESP32C3FlashSections(out, []*espImageSegment{{addr: offset, data: []byte{1, 2}}}); err == nil {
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
