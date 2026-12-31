//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package flash

import (
	"bytes"
	"errors"
	"testing"
)

func TestLittleEndianHelpers(t *testing.T) {
	b := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	if got := le16(b); got != 0x0201 {
		t.Errorf("le16 = %#x", got)
	}
	if got := le32(b); got != 0x04030201 {
		t.Errorf("le32 = %#x", got)
	}
	if got := le64(b); got != 0x0807060504030201 {
		t.Errorf("le64 = %#x", got)
	}
	buf := make([]byte, 8)
	putLe16(buf, 0x0201)
	putLe32(buf[2:], 0x06050403)
	putLe64(buf, 0x0807060504030201)
	if !bytes.Equal(buf, []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}) {
		t.Errorf("put helpers wrote % x", buf)
	}
}

func TestFindPartitionEdges(t *testing.T) {
	if _, _, err := FindPartition(nil, PartTypeData, 0xff, ""); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("FindPartition(nil) = %v, want ErrUnsupported", err)
	}

	t.Run("read error propagates", func(t *testing.T) {
		dev := newMemFlash(0x100)
		_, _, err := FindPartition(dev, PartTypeData, 0xff, "")
		if err == nil {
			t.Fatal("expected read error")
		}
	})

	t.Run("end of table markers", func(t *testing.T) {
		for _, marker := range [][2]byte{{0xFF, 0xFF}, {0xEB, 0xEB}} {
			dev := newMemFlash(0x20000)
			entry := make([]byte, 32)
			entry[0], entry[1] = marker[0], marker[1]
			if err := dev.Write(PartitionTableOffset, entry); err != nil {
				t.Fatal(err)
			}
			_, ok, err := FindPartition(dev, PartTypeData, 0xff, "")
			if err != nil || ok {
				t.Fatalf("marker %x: ok=%v err=%v", marker, ok, err)
			}
		}
	})

	t.Run("bad magic stops scan", func(t *testing.T) {
		dev := newMemFlash(0x20000)
		entry := make([]byte, 32)
		entry[0], entry[1] = 0x00, 0x00
		if err := dev.Write(PartitionTableOffset, entry); err != nil {
			t.Fatal(err)
		}
		_, ok, err := FindPartition(dev, PartTypeData, 0xff, "")
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("filters and match without NUL", func(t *testing.T) {
		dev := newMemFlash(0x20000)
		put := func(idx int, e [32]byte) {
			t.Helper()
			if err := dev.Write(PartitionTableOffset+uint32(idx*32), e[:]); err != nil {
				t.Fatal(err)
			}
		}
		var e [32]byte
		// 0: app partition (type mismatch)
		e[0], e[1] = 0xAA, 0x50
		e[2], e[3] = PartTypeApp, 0x10
		copy(e[12:28], "factory")
		put(0, e)
		// 1: data partition with different subtype
		e = [32]byte{}
		e[0], e[1] = 0xAA, 0x50
		e[2], e[3] = PartTypeData, PartSubTypeDataPHYInit
		copy(e[12:28], "phy")
		put(1, e)
		// 2: data/NVS with different label
		e = [32]byte{}
		e[0], e[1] = 0xAA, 0x50
		e[2], e[3] = PartTypeData, PartSubTypeDataNVS
		copy(e[12:28], "other")
		put(2, e)
		// 3: full 16-byte label (no NUL terminator)
		e = [32]byte{}
		e[0], e[1] = 0xAA, 0x50
		e[2], e[3] = PartTypeData, 0x42
		copy(e[12:28], "0123456789abcdef")
		e[28], e[29], e[30], e[31] = 0x78, 0x56, 0x34, 0x12
		put(3, e)

		// subtype 0xff wildcard and empty label picks the first data entry
		p, ok, err := FindPartition(dev, PartTypeData, 0xff, "")
		if err != nil || !ok || p.Label != "phy" {
			t.Fatalf("wildcard match = %+v ok=%v err=%v", p, ok, err)
		}
		// exact label match on the 16-byte label
		p, ok, err = FindPartition(dev, PartTypeData, 0x42, "0123456789abcdef")
		if err != nil || !ok {
			t.Fatalf("full-label match ok=%v err=%v", ok, err)
		}
		if p.Flags != 0x12345678 || p.Label != "0123456789abcdef" {
			t.Fatalf("entry fields wrong: %+v", p)
		}
		// no matching entry
		_, ok, err = FindPartition(dev, PartTypeData, PartSubTypeDataOTA, "")
		if err != nil || ok {
			t.Fatalf("expected no match, ok=%v err=%v", ok, err)
		}
	})
}

func TestDefaultStub(t *testing.T) {
	if Default() != nil {
		t.Fatal("Default() should be nil on host")
	}
}
