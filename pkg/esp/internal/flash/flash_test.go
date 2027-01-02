//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package flash

import (
	"encoding/binary"
	"testing"
)

type memFlash struct {
	data []byte
}

func newMemFlash(size int) *memFlash {
	b := make([]byte, size)
	for i := range b {
		b[i] = 0xFF
	}
	return &memFlash{data: b}
}

func (m *memFlash) SectorSize() uint32 { return SectorSize }

func (m *memFlash) Read(offset uint32, dst []byte) error {
	if int(offset)+len(dst) > len(m.data) {
		return ErrBadArgs
	}
	copy(dst, m.data[offset:int(offset)+len(dst)])
	return nil
}

func (m *memFlash) Write(offset uint32, src []byte) error {
	if int(offset)+len(src) > len(m.data) {
		return ErrBadArgs
	}
	// NOR flash semantics: programming only clears 1-bits to 0-bits.
	for i, b := range src {
		m.data[int(offset)+i] &= b
	}
	return nil
}

func (m *memFlash) EraseSector(sector uint32) error {
	off := int(sector) * SectorSize
	if off+SectorSize > len(m.data) {
		return ErrBadArgs
	}
	for i := 0; i < SectorSize; i++ {
		m.data[off+i] = 0xFF
	}
	return nil
}

func TestFindPartition(t *testing.T) {
	dev := newMemFlash(0x20000)
	var e [32]byte
	e[0], e[1] = 0xAA, 0x50
	e[2], e[3] = PartTypeData, PartSubTypeDataNVS
	binary.LittleEndian.PutUint32(e[4:8], 0x9000)
	binary.LittleEndian.PutUint32(e[8:12], 0x6000)
	copy(e[12:28], "nvs")
	if err := dev.Write(PartitionTableOffset, e[:]); err != nil {
		t.Fatal(err)
	}

	p, ok, err := FindPartition(dev, PartTypeData, PartSubTypeDataNVS, "nvs")
	if err != nil || !ok {
		t.Fatalf("FindPartition failed: ok=%v err=%v", ok, err)
	}
	if p.Offset != 0x9000 || p.Size != 0x6000 || p.Label != "nvs" {
		t.Fatalf("unexpected partition: %+v", p)
	}

	_, ok, err = FindPartition(dev, PartTypeData, PartSubTypeDataNVS, "missing")
	if err != nil || ok {
		t.Fatalf("expected missing partition, got ok=%v err=%v", ok, err)
	}
}
