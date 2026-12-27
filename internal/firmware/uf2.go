// Portions of this file are derived from tinygo/builder/uf2.go.
// Copyright (c) 2018-2025 The TinyGo Authors. All rights reserved.
// See ../../LICENSES/TinyGo-BSD-3-Clause.txt for license terms.

package firmware

// UF2 firmware image conversion (https://github.com/Microsoft/uf2).

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strconv"
)

const (
	uf2MagicStart0      = 0x0A324655 // "UF2\n"
	uf2MagicStart1      = 0x9E5D5157
	uf2MagicEnd         = 0x0AB16F30
	uf2PayloadSize      = 256
	uf2DataFieldSize    = 476
	uf2BlockSize        = 512
	flagFamilyIDPresent = 0x00002000
)

// EmitUF2 converts an ELF file into a UF2 bootloader image, optionally patching
// the 256-byte RP2040 boot2 CRC32 when opts.RP2040BootPatch is true.
func EmitUF2(infile, outfile string, opts Options) error {
	targetAddress, data, err := ExtractROM(infile)
	if err != nil {
		return err
	}
	if opts.RP2040BootPatch {
		if err := PatchRP2040Boot2(data); err != nil {
			return err
		}
	}
	if targetAddress > math.MaxUint32 {
		return fmt.Errorf("UF2 target address 0x%x exceeds 32-bit range", targetAddress)
	}
	output, _, err := ConvertBinToUF2(data, uint32(targetAddress), opts.UF2FamilyID)
	if err != nil {
		return err
	}
	return os.WriteFile(outfile, output, 0o644)
}

// ConvertBinToUF2 encodes raw firmware bytes into 512-byte UF2 blocks starting
// at targetAddr, setting the family ID flag when uf2FamilyID is non-empty.
func ConvertBinToUF2(input []byte, targetAddr uint32, uf2FamilyID string) ([]byte, int, error) {
	blocks := splitUF2Blocks(input, uf2PayloadSize)
	bl, err := newUF2Block(targetAddr, uf2FamilyID)
	if err != nil {
		return nil, 0, err
	}
	bl.setNumBlocks(len(blocks))

	output := make([]byte, 0, len(blocks)*uf2BlockSize)
	for i, chunk := range blocks {
		bl.setBlockNo(i)
		bl.setData(chunk)
		output = append(output, bl.bytes()...)
		bl.incrementAddress()
	}
	return output, len(blocks), nil
}

type uf2Block struct {
	magicStart0 uint32
	magicStart1 uint32
	flags       uint32
	targetAddr  uint32
	payloadSize uint32
	blockNo     uint32
	numBlocks   uint32
	familyID    uint32
	data        [uf2DataFieldSize]byte
	magicEnd    uint32
}

func newUF2Block(targetAddr uint32, uf2FamilyID string) (*uf2Block, error) {
	var flags, familyID uint32
	if uf2FamilyID != "" {
		flags |= flagFamilyIDPresent
		v, err := strconv.ParseUint(uf2FamilyID, 0, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid UF2 family ID %q: %w", uf2FamilyID, err)
		}
		familyID = uint32(v)
	}
	return &uf2Block{
		magicStart0: uf2MagicStart0,
		magicStart1: uf2MagicStart1,
		flags:       flags,
		targetAddr:  targetAddr,
		payloadSize: uf2PayloadSize,
		familyID:    familyID,
		magicEnd:    uf2MagicEnd,
	}, nil
}

func (b *uf2Block) bytes() []byte {
	buf := bytes.NewBuffer(make([]byte, 0, uf2BlockSize))
	_ = binary.Write(buf, binary.LittleEndian, b.magicStart0)
	_ = binary.Write(buf, binary.LittleEndian, b.magicStart1)
	_ = binary.Write(buf, binary.LittleEndian, b.flags)
	_ = binary.Write(buf, binary.LittleEndian, b.targetAddr)
	_ = binary.Write(buf, binary.LittleEndian, b.payloadSize)
	_ = binary.Write(buf, binary.LittleEndian, b.blockNo)
	_ = binary.Write(buf, binary.LittleEndian, b.numBlocks)
	_ = binary.Write(buf, binary.LittleEndian, b.familyID)
	buf.Write(b.data[:])
	_ = binary.Write(buf, binary.LittleEndian, b.magicEnd)
	return buf.Bytes()
}

func (b *uf2Block) incrementAddress() {
	b.targetAddr += b.payloadSize
}

func (b *uf2Block) setData(d []byte) {
	clear(b.data[:])
	copy(b.data[:], d)
}

func (b *uf2Block) setBlockNo(bn int) {
	b.blockNo = uint32(bn)
}

func (b *uf2Block) setNumBlocks(total int) {
	b.numBlocks = uint32(total)
}

func splitUF2Blocks(input []byte, limit int) [][]byte {
	if len(input) == 0 {
		return nil
	}
	output := make([][]byte, 0, (len(input)+limit-1)/limit)
	for len(input) >= limit {
		output = append(output, input[:limit])
		input = input[limit:]
	}
	if len(input) > 0 {
		output = append(output, input)
	}
	return output
}
