package firmware

import (
	"bytes"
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

func TestESP32S3FlashRegion(t *testing.T) {
	for _, addr := range []uint32{0x3C000000, 0x3C010000, 0x42000000, 0x42010000} {
		if !esp32s3FlashRegion(addr) {
			t.Errorf("flash address %#x not recognized", addr)
		}
	}
	for _, addr := range []uint32{0x3FC88000, 0x40378000, 0x60000000} {
		if esp32s3FlashRegion(addr) {
			t.Errorf("RAM address %#x classified as flash", addr)
		}
	}
}

func TestESP32S3FlashOffset(t *testing.T) {
	// IROM starts on a fresh page after the RAM image.
	if got := esp32s3FlashOffset(0x9c0, 0x42000000); got != 0x10000 {
		t.Errorf("IROM offset = %#x, want 0x10000", got)
	}
	// DROM virtual address already starts at MMU index 1 (after one IROM
	// page), so it lands two pages in.
	if got := esp32s3FlashOffset(0x195f4, 0x3c010000); got != 0x20000 {
		t.Errorf("DROM offset = %#x, want 0x20000", got)
	}
	// The low 16 bits of the virtual address are preserved within a page.
	if got := esp32s3FlashOffset(0x10000, 0x3c012345); got != 0x12345 {
		t.Errorf("offset = %#x, want 0x12345", got)
	}
}

func TestESP32S3FlashSectionAppend(t *testing.T) {
	out := bytes.NewBuffer([]byte{0xe9, 1})
	appendESP32S3FlashSections(out,
		&espImageSegment{data: []byte{1, 2}}, 4,
		&espImageSegment{data: []byte{3, 4}}, 8)
	want := []byte{0xe9, 1, 0, 0, 1, 2, 0, 0, 3, 4}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("image = %x, want %x", out.Bytes(), want)
	}
}

func TestESPFlashSizeCode(t *testing.T) {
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
}

func TestParseESPFlashSize(t *testing.T) {
	for _, tc := range []struct {
		detail string
		want   int
		bad    bool
	}{
		{"", 0, false},
		{"16", 16, false},
		{"4", 4, false},
		{"0", 0, true},
		{"-1", 0, true},
		{"x", 0, true},
	} {
		got, err := parseESPFlashSize(tc.detail)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("parseESPFlashSize(%q) = %d, %v; want %d, bad=%v", tc.detail, got, err, tc.want, tc.bad)
		}
	}
}
