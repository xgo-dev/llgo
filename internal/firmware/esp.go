// Portions of this file are derived from tinygo/builder/esp.go.
// Copyright (c) 2018-2025 The TinyGo Authors. All rights reserved.
// See ../../LICENSES/TinyGo-BSD-3-Clause.txt for license terms.

package firmware

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
)

type espImageSegment struct {
	addr uint32
	data []byte
}

const espFlashImageSize = 4 * 1024 * 1024

// EmitESPImage converts an input ELF file to an ESP32, ESP32-C3, or ESP8266
// firmware image (format: "esp32", "esp32-img", "esp32c3", "esp32c3-img",
// "esp32c3-flash", "esp32c3-flash-img", "esp8266", or "esp8266-img").
func EmitESPImage(infile, outfile, format string) error {
	inf, err := elf.Open(infile)
	if err != nil {
		return err
	}
	defer inf.Close()

	chip := strings.TrimSuffix(format, "-img")
	makeImage := chip != format
	flashMapped := chip == "esp32c3-flash"
	if flashMapped {
		chip = "esp32c3"
	}

	// Load all allocatable progbits and constructor-array sections, matching esptool.
	var segments, flashSegments []*espImageSegment
	for _, section := range inf.Sections {
		if section.Size == 0 || section.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		switch section.Type {
		case elf.SHT_PROGBITS, elf.SHT_INIT_ARRAY, elf.SHT_PREINIT_ARRAY, elf.SHT_FINI_ARRAY:
		default:
			continue
		}
		data, err := section.Data()
		if err != nil {
			return fmt.Errorf("failed to read section data: %w", err)
		}
		if uint64(uint32(section.Addr)) != section.Addr {
			return fmt.Errorf("section address too big: 0x%x", section.Addr)
		}
		addr := uint32(section.Addr)
		if flashMapped {
			if offset, ok := esp32c3FlashOffset(addr); ok {
				flashSegments = append(flashSegments, &espImageSegment{addr: offset, data: data})
				continue
			}
		}
		for len(data)%4 != 0 {
			// The ROM loads segments in 4-byte units.
			data = append(data, 0)
		}
		segments = append(segments, &espImageSegment{addr: addr, data: data})
	}
	if len(segments) > 255 {
		return fmt.Errorf("ESP image has %d segments, exceeding 255-segment header limit", len(segments))
	}

	sort.SliceStable(segments, func(i, j int) bool { return segments[i].addr < segments[j].addr })

	checksum := uint8(0xef)
	for _, segment := range segments {
		for _, b := range segment.data {
			checksum ^= b
		}
	}

	outf := &bytes.Buffer{}
	if makeImage && chip == "esp32" {
		// ESP32 (Xtensa) bootloader starts at flash offset 0x1000.
		outf.Write(make([]byte, 4096))
	}
	imageStart := outf.Len()

	chipID := map[string]uint16{
		"esp32":   0x0000,
		"esp32c3": 0x0005,
	}[chip]

	switch chip {
	case "esp32", "esp32c3":
		spiSpeedSize := uint8(0x1f) // 80 MHz, 2 MiB
		if flashMapped {
			spiSpeedSize = 0x2f // 80 MHz, 4 MiB
		}
		_ = binary.Write(outf, binary.LittleEndian, struct {
			magic        uint8
			segmentCount uint8
			spiMode      uint8
			spiSpeedSize uint8
			entryAddr    uint32
			wpPin        uint8
			spiPinDrv    [3]uint8
			chipID       uint16
			minChipRev   uint8
			reserved     [8]uint8
			hashAppended bool
		}{
			magic:        0xE9,
			segmentCount: byte(len(segments)),
			spiMode:      2, // ESP_IMAGE_SPI_MODE_DIO
			spiSpeedSize: spiSpeedSize,
			entryAddr:    uint32(inf.Entry),
			wpPin:        0xEE,
			chipID:       chipID,
			hashAppended: true,
		})
	case "esp8266":
		_ = binary.Write(outf, binary.LittleEndian, struct {
			magic        uint8
			segmentCount uint8
			spiMode      uint8
			spiSpeedSize uint8
			entryAddr    uint32
		}{
			magic:        0xE9,
			segmentCount: byte(len(segments)),
			spiMode:      0,
			spiSpeedSize: 0x20,
			entryAddr:    uint32(inf.Entry),
		})
	default:
		return fmt.Errorf("firmware: unknown ESP binary format %q, expected esp32, esp32c3, esp32c3-flash, or esp8266", format)
	}

	for _, segment := range segments {
		_ = binary.Write(outf, binary.LittleEndian, struct {
			addr   uint32
			length uint32
		}{
			addr:   segment.addr,
			length: uint32(len(segment.data)),
		})
		outf.Write(segment.data)
	}

	// Pad image body to 16-byte alignment including the 1-byte XOR checksum.
	bodyLen := outf.Len() - imageStart
	outf.Write(make([]byte, 15-bodyLen%16))
	outf.WriteByte(checksum)

	if chip != "esp8266" {
		// SHA-256 covers the ESP image from magic byte 0xE9 through checksum.
		hash := sha256.Sum256(outf.Bytes()[imageStart:])
		outf.Write(hash[:])
	}

	if flashMapped {
		if err := appendESP32C3FlashSections(outf, flashSegments); err != nil {
			return err
		}
	}

	if makeImage {
		grow := espFlashImageSize - outf.Len()
		if grow > 0 {
			fill := byte(0)
			if flashMapped {
				fill = 0xff
			}
			outf.Write(bytes.Repeat([]byte{fill}, grow))
		}
	}

	return os.WriteFile(outfile, outf.Bytes(), 0o666)
}

// esp32c3FlashOffset maps ESP32-C3 IROM/DROM virtual addresses to SPI flash offsets.
// Keep these windows in sync with targets/esp32c3-flash.ld.
func esp32c3FlashOffset(addr uint32) (uint32, bool) {
	for _, base := range [...]uint32{0x42000000, 0x3c000000} {
		if addr >= base && addr < base+espFlashImageSize {
			return addr - base, true
		}
	}
	return 0, false
}

// appendESP32C3FlashSections places flash-mapped sections after the ROM-loaded
// SRAM image at the offsets the flash MMU uses at runtime.
func appendESP32C3FlashSections(out *bytes.Buffer, sections []*espImageSegment) error {
	sort.Slice(sections, func(i, j int) bool { return sections[i].addr < sections[j].addr })
	for _, section := range sections {
		offset := int(section.addr)
		if offset < out.Len() {
			return fmt.Errorf("ESP32-C3 flash section at offset %#x overlaps preceding image data", offset)
		}
		if len(section.data) > espFlashImageSize-offset {
			return fmt.Errorf("ESP32-C3 flash section at offset %#x exceeds 4 MiB", offset)
		}
		out.Write(bytes.Repeat([]byte{0xff}, offset-out.Len()))
		out.Write(section.data)
	}
	return nil
}
