// Package flash provides minimal, cache-safe SPI flash access and ESP-IDF
// partition table lookup for bare-metal ESP32 targets (C3, S31 and S3).
package flash

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// le16/le32/le64 and the put* family are local little-endian shims. The
// stdlib encoding/binary package is deliberately not imported here: it drags
// reflect (and reflect drags ~86 KiB of unicode case tables) into every
// bare-metal image that mounts the store - see esperr's dependency note.
func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }
func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
func le64(b []byte) uint64 {
	return uint64(le32(b)) | uint64(le32(b[4:]))<<32
}
func putLe16(b []byte, v uint16) { b[0] = byte(v); b[1] = byte(v >> 8) }
func putLe32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}
func putLe64(b []byte, v uint64) {
	putLe32(b, uint32(v))
	putLe32(b[4:], uint32(v>>32))
}

const (
	// SectorSize is the standard SPI NOR erase sector size (4 KiB).
	SectorSize = 4096

	// PartitionTableOffset is the default ESP-IDF partition table flash offset.
	PartitionTableOffset = 0x8000
	// PartitionTableMaxLen is the maximum partition table span (0xC00 = 96 entries).
	PartitionTableMaxLen = 0xC00

	PartTypeApp  uint8 = 0x00
	PartTypeData uint8 = 0x01

	PartSubTypeDataOTA     uint8 = 0x00
	PartSubTypeDataPHYInit uint8 = 0x01
	PartSubTypeDataNVS     uint8 = 0x02
)

var (
	// ErrUnsupported reports a call on a build without a flash backend.
	ErrUnsupported = esperr.New("esp/flash: unsupported on this target")
	// ErrFlashIO reports a flash transaction the ROM primitive refused.
	ErrFlashIO = esperr.New("esp/flash: spi flash io failed")
	// ErrBadArgs reports an out-of-range offset, length or sector.
	ErrBadArgs = esperr.New("esp/flash: invalid argument")
)

// Device abstracts a raw SPI NOR flash device (4 KiB erase sectors).
type Device interface {
	Read(offset uint32, dst []byte) error
	Write(offset uint32, src []byte) error
	EraseSector(sector uint32) error
	SectorSize() uint32
}

// Partition describes one entry from the ESP-IDF partition table.
type Partition struct {
	Type    uint8
	SubType uint8
	Offset  uint32
	Size    uint32
	Label   string
	Flags   uint32
}

// FindPartition scans the standard ESP-IDF partition table at 0x8000 and
// returns the first partition matching type, subtype (0xff = any), and label
// (empty = any).
func FindPartition(dev Device, ptype, subtype uint8, label string) (Partition, bool, error) {
	if dev == nil {
		return Partition{}, false, ErrUnsupported
	}
	var entry [32]byte
	for off := uint32(0); off < PartitionTableMaxLen; off += 32 {
		if err := dev.Read(PartitionTableOffset+off, entry[:]); err != nil {
			return Partition{}, false, err
		}
		// End of table: 0xFF 0xFF or MD5 footer 0xEB 0xEB.
		if (entry[0] == 0xFF && entry[1] == 0xFF) || (entry[0] == 0xEB && entry[1] == 0xEB) {
			break
		}
		// Standard entry magic: 0xAA 0x50.
		if entry[0] != 0xAA || entry[1] != 0x50 {
			break
		}
		pt := entry[2]
		st := entry[3]
		pOff := le32(entry[4:8])
		pSize := le32(entry[8:12])
		lblEnd := 12
		for lblEnd < 28 && entry[lblEnd] != 0 {
			lblEnd++
		}
		lbl := string(entry[12:lblEnd])
		flags := le32(entry[28:32])

		if pt != ptype {
			continue
		}
		if subtype != 0xFF && st != subtype {
			continue
		}
		if label != "" && lbl != label {
			continue
		}
		return Partition{
			Type:    pt,
			SubType: st,
			Offset:  pOff,
			Size:    pSize,
			Label:   lbl,
			Flags:   flags,
		}, true, nil
	}
	return Partition{}, false, nil
}
