package firmware

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
)

const (
	// RP2040Boot2Size is the fixed 256-byte size of the RP2040 boot2 block.
	RP2040Boot2Size = 256
	// RP2040Boot2PayloadSize is the 252-byte code region preceding the 4-byte CRC32.
	RP2040Boot2PayloadSize = RP2040Boot2Size - 4
	rp2040CRC32Poly        = 0x04c11db7
)

// RP2040Boot2CRC32 computes the CRC-32/MPEG-2 checksum required by the RP2040
// ROM bootloader (polynomial 0x04C11DB7, initial value 0xFFFFFFFF, MSB-first,
// no output reflection, no final XOR).
func RP2040Boot2CRC32(data []byte) uint32 {
	crc := uint32(0xffffffff)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ rp2040CRC32Poly
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// PatchRP2040Boot2 computes the RP2040 boot2 CRC32 over data[0:252] and writes
// it as a little-endian uint32 into data[252:256].
func PatchRP2040Boot2(data []byte) error {
	if len(data) < RP2040Boot2Size {
		return fmt.Errorf("RP2040 boot2 patch requires at least %d bytes, got %d", RP2040Boot2Size, len(data))
	}
	crc := RP2040Boot2CRC32(data[:RP2040Boot2PayloadSize])
	binary.LittleEndian.PutUint32(data[RP2040Boot2PayloadSize:RP2040Boot2Size], crc)
	return nil
}

// PatchRP2040Boot2ELF patches the trailing 4-byte CRC32 of the 256-byte .boot2
// section directly in an RP2040 ELF file.
func PatchRP2040Boot2ELF(elfPath string) error {
	ef, err := elf.Open(elfPath)
	if err != nil {
		return fmt.Errorf("open ELF for RP2040 boot2 patch: %w", err)
	}
	sec := ef.Section(".boot2")
	if sec == nil {
		_ = ef.Close()
		return fmt.Errorf("ELF %s has no .boot2 section", elfPath)
	}
	if sec.Type == elf.SHT_NOBITS {
		_ = ef.Close()
		return fmt.Errorf("ELF %s .boot2 section has no file data", elfPath)
	}
	if sec.Size != RP2040Boot2Size {
		_ = ef.Close()
		return fmt.Errorf("ELF %s .boot2 section size = %d, want %d", elfPath, sec.Size, RP2040Boot2Size)
	}
	data, err := sec.Data()
	offset := sec.Offset
	_ = ef.Close()
	if err != nil {
		return fmt.Errorf("read .boot2 section from %s: %w", elfPath, err)
	}
	if len(data) != RP2040Boot2Size {
		return fmt.Errorf("ELF %s .boot2 data length = %d, want %d", elfPath, len(data), RP2040Boot2Size)
	}
	crc := RP2040Boot2CRC32(data[:RP2040Boot2PayloadSize])
	var raw [4]byte
	binary.LittleEndian.PutUint32(raw[:], crc)

	f, err := os.OpenFile(elfPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s read-write for RP2040 boot2 patch: %w", elfPath, err)
	}
	if _, err := f.WriteAt(raw[:], int64(offset)+RP2040Boot2PayloadSize); err != nil {
		_ = f.Close()
		return fmt.Errorf("write RP2040 boot2 CRC32 to %s: %w", elfPath, err)
	}
	return f.Close()
}
