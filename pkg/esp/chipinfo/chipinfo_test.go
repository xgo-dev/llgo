//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build tests for the chipinfo surface: the types and decoders the
// bare-metal backends share, plus the Read/FlashID state machine driven
// through the stubbed backend hooks. (The chip-tagged register decoders
// are tested in the per-chip *_test.go files.)
package chipinfo

import (
	"errors"
	"testing"
)

func TestModelString(t *testing.T) {
	cases := []struct {
		m    Model
		want string
	}{
		{ModelESP32C3, "ESP32-C3"},
		{ModelESP32S3, "ESP32-S3"},
		{ModelESP32S31, "ESP32-S31"},
		{Model(0), "INVALID"},
		{Model(99), "INVALID"},
	}
	for _, c := range cases {
		if got := c.m.String(); got != c.want {
			t.Errorf("Model(%d).String() = %q, want %q", c.m, got, c.want)
		}
	}
	// The numeric values are esp_chip_model_t from esp_chip_info.h.
	if ModelESP32C3 != 5 || ModelESP32S3 != 9 || ModelESP32S31 != 32 {
		t.Errorf("model ids = %d/%d/%d, want 5/9/32", ModelESP32C3, ModelESP32S3, ModelESP32S31)
	}
}

func TestInfoMACString(t *testing.T) {
	i := Info{MAC: [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c}}
	if got := i.MACString(); got != "24:58:7c:ce:38:7c" {
		t.Errorf("MACString = %q", got)
	}
	i = Info{MAC: [6]byte{0x00, 0x0a, 0x1b, 0x2c, 0x3d, 0x4e}}
	if got := i.MACString(); got != "00:0a:1b:2c:3d:4e" {
		t.Errorf("MACString = %q", got)
	}
}

func TestInfoRevision(t *testing.T) {
	cases := []struct {
		major, minor, want uint32
	}{
		{0, 2, 2},
		{1, 2, 102},
		{3, 0, 300},
	}
	for _, c := range cases {
		if got := (Info{Major: c.major, Minor: c.minor}).Revision(); got != c.want {
			t.Errorf("Revision(%d.%d) = %d, want %d", c.major, c.minor, got, c.want)
		}
	}
}

func TestMacFromWords(t *testing.T) {
	// Word values of the board 24:58:7c:ce:38:7c: MAC_0 = 0x7cce387c,
	// MAC_1 = 0x2458 -> bytes in field order (bits 40..47 first).
	got := macFromWords(0x7cce387c, 0x2458)
	want := [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c}
	if got != want {
		t.Errorf("macFromWords = % x, want % x", got, want)
	}
	// Only the low 16 bits of MAC_1 are part of the address.
	if got := macFromWords(0, 0xFFFFFFFF); got != [6]byte{0xff, 0xff, 0, 0, 0, 0} {
		t.Errorf("macFromWords MAC_1 upper bits leaked: % x", got)
	}
}

func TestDecodeFlashID(t *testing.T) {
	// RDID MISO bytes in receive order: 0x85 (mfg), 0x20 (type), 0x18 (cap)
	// -> the memspi_host_read_id_hs layout 0x852018.
	id, err := decodeFlashID(0x182085)
	if err != nil || id != 0x852018 {
		t.Fatalf("decodeFlashID(0x182085) = %#x, %v; want 0x852018, nil", id, err)
	}
	// A no-answer bus reads all zeroes or all ones.
	if _, err := decodeFlashID(0); !errors.Is(err, ErrFlashID) {
		t.Errorf("all-zero response: err = %v, want ErrFlashID", err)
	}
	if _, err := decodeFlashID(0xFFFFFF); !errors.Is(err, ErrFlashID) {
		t.Errorf("all-ones response: err = %v, want ErrFlashID", err)
	}
	// Only the low 24 bits are the ID.
	if id, err := decodeFlashID(0xFF000000 | 0x182085); err != nil || id != 0x852018 {
		t.Errorf("decodeFlashID with high bits set = %#x, %v", id, err)
	}
}

func TestStubBackends(t *testing.T) {
	if _, err := readEFuse(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("stub readEFuse err = %v, want ErrUnsupported", err)
	}
	if _, err := flashID(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("stub flashID err = %v, want ErrUnsupported", err)
	}
	if _, err := Read(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("stub Read err = %v, want ErrUnsupported", err)
	}
	if _, err := FlashID(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("stub FlashID err = %v, want ErrUnsupported", err)
	}
}

// withHooks swaps the two backend hooks for the duration of a test.
func withHooks(t *testing.T, e func() (Info, error), f func() (uint32, error)) {
	t.Helper()
	oe, of := readEFuse, flashID
	readEFuse, flashID = e, f
	t.Cleanup(func() { readEFuse, flashID = oe, of })
}

func TestRead(t *testing.T) {
	want := Info{Model: ModelESP32S3, Major: 0, Minor: 2, Package: 0,
		MAC: [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c}}
	withHooks(t, func() (Info, error) { return want, nil },
		func() (uint32, error) { return 0x852018, nil })

	got, err := Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != (Info{Model: ModelESP32S3, Major: 0, Minor: 2, Package: 0,
		MAC: [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c}, FlashID: 0x852018}) {
		t.Errorf("Read = %+v", got)
	}
	if got.Revision() != 2 {
		t.Errorf("Revision = %d, want 2", got.Revision())
	}
}

func TestReadErrorPaths(t *testing.T) {
	boom := errors.New("boom")

	withHooks(t, func() (Info, error) { return Info{}, boom },
		func() (uint32, error) { t.Fatal("flashID called after efuse error"); return 0, nil })
	if _, err := Read(); !errors.Is(err, boom) {
		t.Errorf("Read with efuse error = %v, want boom", err)
	}

	withHooks(t, func() (Info, error) { return Info{Model: ModelESP32S31}, nil },
		func() (uint32, error) { return 0, ErrFlashID })
	if _, err := Read(); !errors.Is(err, ErrFlashID) {
		t.Errorf("Read with flash error = %v, want ErrFlashID", err)
	}
}

func TestFlashID(t *testing.T) {
	withHooks(t, func() (Info, error) { return Info{}, nil },
		func() (uint32, error) { return 0xC84016, nil })
	if id, err := FlashID(); err != nil || id != 0xC84016 {
		t.Errorf("FlashID = %#x, %v; want 0xC84016, nil", id, err)
	}
}
