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
	"strconv"
	"strings"
)

type espImageSegment struct {
	addr uint32
	data []byte
}

// espFlashImageSize is the default flash capacity (4 MiB) used when a target
// does not declare flash-size.
const espFlashImageSize = 4 * 1024 * 1024

// espFlashWindowSize is the XIP window the ESP32-C3/S31 flash layouts map the
// image into: the linker scripts set FLASH_LEN to 4 MiB.
const espFlashWindowSize = 4 * 1024 * 1024

func espFlashCapacity(flashSizeMB int) int {
	if flashSizeMB > 0 {
		return flashSizeMB * 1024 * 1024
	}
	return espFlashImageSize
}

// parseESPFlashSize reads the flash capacity (MiB) from the target's format
// detail; an empty detail keeps the format default.
func parseESPFlashSize(fmtDetail string) (int, error) {
	if fmtDetail == "" {
		return 0, nil
	}
	mb, err := strconv.Atoi(fmtDetail)
	if err != nil || mb <= 0 {
		return 0, fmt.Errorf("invalid ESP flash size %q", fmtDetail)
	}
	return mb, nil
}

// espFlashSizeCode maps a flash capacity in MiB to the ESP image header
// spi_speed_size high nibble: 0=1MB, 1=2MB, 2=4MB, 3=8MB, 4=16MB, 5=32MB,
// 6=64MB, 7=128MB.
func espFlashSizeCode(mb int) (uint8, bool) {
	switch mb {
	case 1:
		return 0, true
	case 2:
		return 1, true
	case 4:
		return 2, true
	case 8:
		return 3, true
	case 16:
		return 4, true
	case 32:
		return 5, true
	case 64:
		return 6, true
	case 128:
		return 7, true
	}
	return 0, false
}

// EmitESPImage converts an input ELF file to an ESP32/ESP8266 firmware image
// using the format default flash capacity.
func EmitESPImage(infile, outfile, format string) error {
	return EmitESPImageWithDetail(infile, outfile, format, "")
}

// EmitESPImageWithDetail converts an input ELF file to an ESP firmware image.
// Supported formats are esp32, esp32c3, esp32c3-flash, esp32s3, esp32s31,
// esp8266 and their -img variants. fmtDetail carries the target flash-size
// in MiB for ESP image headers.
func EmitESPImageWithDetail(infile, outfile, format, fmtDetail string) error {
	inf, err := elf.Open(infile)
	if err != nil {
		return err
	}
	defer inf.Close()

	chip := strings.TrimSuffix(format, "-img")
	makeImage := chip != format
	s3Boot := chip == "esp32s3-flash"
	flashMapped := chip == "esp32c3-flash"
	if flashMapped {
		chip = "esp32c3"
	}
	if s3Boot {
		chip = "esp32s3"
		// The app image is written to an ESP-IDF app partition; the
		// bootloader validates the app descriptor and maps the segments.
		makeImage = false
	}
	flashSizeMB, err := parseESPFlashSize(fmtDetail)
	if err != nil {
		return err
	}
	flashCap := espFlashCapacity(flashSizeMB)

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
		if chip == "esp32s3" && !s3Boot && esp32s3FlashRegion(addr) {
			for len(data)%4 != 0 {
				data = append(data, 0)
			}
			flashSegments = append(flashSegments, &espImageSegment{addr: addr, data: data})
			continue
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
	if s3Boot {
		// The IDF bootloader expects the RAM data segment first (the app
		// descriptor is at its start, image offset 0x20), followed by the
		// mapped DROM and IROM segments.
		rank := func(addr uint32) int {
			switch {
			case addr >= 0x3C000000 && addr < 0x3D000000:
				return 2 // DROM (bootloader expects it before IROM)
			case addr >= 0x42000000 && addr < 0x44000000:
				return 3 // IROM
			default:
				return 1 // RAM
			}
		}
		sort.SliceStable(segments, func(i, j int) bool {
			ri, rj := rank(segments[i].addr), rank(segments[j].addr)
			if ri != rj {
				return ri < rj
			}
			return segments[i].addr < segments[j].addr
		})
	}

	// ESP32-S3: compute the flash offsets of the IROM/DROM sections and patch
	// their physical page addresses into the RAM image where startup reads them.
	var s3Irom, s3Drom *espImageSegment
	var s3IromOffset, s3DromOffset int
	if chip == "esp32s3" && !s3Boot && len(flashSegments) > 0 {
		s3Irom, s3Drom, s3IromOffset, s3DromOffset, err = prepareESP32S3Flash(inf, segments, flashSegments, flashCap)
		if err != nil {
			return err
		}
	}

	// ESP32-S31: merge exactly contiguous flash-mapped segments and align each
	// mapped segment's data offset to its load address within the 64 KiB MMU
	// page (the bootloader checks data_offset % page == load_addr % page).
	isFlashMappedSeg := func(s *espImageSegment) bool {
		return s.addr >= 0x40000000 && s.addr < 0x40000000+espFlashWindowSize
	}
	if chip == "esp32s31" {
		merged := make([]*espImageSegment, 0, len(segments))
		for _, segment := range segments {
			if n := len(merged); n > 0 {
				last := merged[n-1]
				if isFlashMappedSeg(last) && isFlashMappedSeg(segment) &&
					segment.addr == last.addr+uint32(len(last.data)) {
					last.data = append(last.data, segment.data...)
					continue
				}
			}
			merged = append(merged, segment)
		}
		segments = merged
	}

	checksum := uint8(0xef)
	for _, segment := range segments {
		for _, b := range segment.data {
			checksum ^= b
		}
	}

	outf := &bytes.Buffer{}
	if makeImage {
		// ESP32 (Xtensa): bootloader starts at 0x1000, so pad 4KB of zeros.
		// ESP32-S31: bootloader starts at 0x2000, so pad 8KB of zeros.
		if chip == "esp32" {
			outf.Write(make([]byte, 4096))
		} else if chip == "esp32s31" {
			outf.Write(make([]byte, 8192))
		}
	}
	imageStart := outf.Len()

	chipID := map[string]uint16{
		"esp32":    0x0000,
		"esp32c3":  0x0005,
		"esp32s31": 0x0020,
		"esp32s3":  0x0009,
	}[chip]

	switch chip {
	case "esp32", "esp32c3", "esp32s31", "esp32s3":
		spiSpeedSize := uint8(0x1f) // 80 MHz, 2 MiB
		if flashMapped || chip == "esp32s3" || flashSizeMB > 0 {
			// 80 MHz, 4 MiB by default; a target flash-size overrides the
			// high nibble (chip_size) used by the ROM and bootloader.
			sizeCode := uint8(2)
			if flashSizeMB > 0 {
				code, ok := espFlashSizeCode(flashSizeMB)
				if !ok {
					return fmt.Errorf("unsupported flash size %d MiB for %s", flashSizeMB, chip)
				}
				sizeCode = code
			}
			spiSpeedSize = sizeCode<<4 | 0x0f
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
		return fmt.Errorf("firmware: unknown ESP binary format %q, expected esp32, esp32c3, esp32c3-flash, esp32s3, esp32s31, or esp8266", format)
	}

	for _, segment := range segments {
		if chip == "esp32s31" && isFlashMappedSeg(segment) {
			pad := (int(segment.addr)%0x10000 - (outf.Len()+8)%0x10000 + 0x10000) % 0x10000
			outf.Write(make([]byte, pad))
		}
		_ = binary.Write(outf, binary.LittleEndian, struct {
			addr   uint32
			length uint32
		}{
			addr:   segment.addr,
			length: uint32(len(segment.data)),
		})
		outf.Write(segment.data)
	}

	// Pad the image body to 16 bytes including the 1-byte XOR checksum.
	bodyLen := outf.Len() - imageStart
	outf.Write(make([]byte, 15-bodyLen%16))
	outf.WriteByte(checksum)

	if chip != "esp8266" {
		// SHA-256 covers the ESP image from magic 0xE9 through checksum, not
		// the optional QEMU prefix.
		hash := sha256.Sum256(outf.Bytes()[imageStart:])
		outf.Write(hash[:])
	}

	if flashMapped {
		if err := appendESP32C3FlashSections(outf, flashSegments, flashCap); err != nil {
			return err
		}
	}
	if chip == "esp32s3" && !s3Boot && s3Irom != nil && s3Drom != nil {
		appendESP32S3FlashSections(outf, s3Irom, s3IromOffset, s3Drom, s3DromOffset)
	}
	if outf.Len() > flashCap {
		return fmt.Errorf("%s: image size %d bytes exceeds the %d MiB flash", chip, outf.Len(), flashCap>>20)
	}
	if makeImage {
		grow := flashCap - outf.Len()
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
// Keep these windows in sync with targets/esp32c3-flash.memory.ld.
func esp32c3FlashOffset(addr uint32) (uint32, bool) {
	for _, base := range [...]uint32{0x42000000, 0x3c000000} {
		if addr >= base && addr < base+espFlashWindowSize {
			return addr - base, true
		}
	}
	return 0, false
}

// appendESP32C3FlashSections places flash-mapped sections after the ROM-loaded
// SRAM image at the offsets the flash MMU uses at runtime.
func appendESP32C3FlashSections(out *bytes.Buffer, sections []*espImageSegment, flashCap int) error {
	sort.Slice(sections, func(i, j int) bool { return sections[i].addr < sections[j].addr })
	for _, section := range sections {
		offset := int(section.addr)
		if offset < out.Len() {
			return fmt.Errorf("ESP32-C3 flash section at offset %#x overlaps preceding image data", offset)
		}
		if len(section.data) > flashCap-offset {
			return fmt.Errorf("ESP32-C3 flash section at offset %#x exceeds the %d MiB flash", offset, flashCap>>20)
		}
		out.Write(bytes.Repeat([]byte{0xff}, offset-out.Len()))
		out.Write(section.data)
	}
	return nil
}

// esp32s3FlashRegion reports whether addr is one of the ESP32-S3 flash XIP
// windows: DROM at 0x3C000000 and IROM at 0x42000000.
func esp32s3FlashRegion(addr uint32) bool {
	return (addr >= 0x3C000000 && addr < 0x3D000000) ||
		(addr >= 0x42000000 && addr < 0x44000000)
}

// prepareESP32S3Flash computes where the IROM and DROM payloads sit in the
// flash image and patches the physical page addresses the startup code reads
// (_irom_flash_addr, _drom_flash_addr) in the RAM segments.
func prepareESP32S3Flash(inf *elf.File, segments, flashSegments []*espImageSegment, flashCap int) (irom, drom *espImageSegment, iromOffset, dromOffset int, err error) {
	const pageSize = 0x10000
	var iromData, dromData []byte
	var iromAddr, dromAddr uint32
	for _, seg := range flashSegments {
		switch {
		case seg.addr >= 0x42000000 && seg.addr < 0x44000000:
			iromAddr = seg.addr
			iromData = append(iromData, seg.data...)
		case seg.addr >= 0x3C000000 && seg.addr < 0x3D000000:
			dromAddr = seg.addr
			dromData = append(dromData, seg.data...)
		}
	}
	if len(iromData) == 0 || len(dromData) == 0 {
		return nil, nil, 0, 0, fmt.Errorf("ESP32-S3: missing IROM or DROM section")
	}

	// RAM image size: 24-byte header, 8-byte header + data per segment,
	// footer padded to 16 bytes including checksum, 32-byte SHA-256.
	ramImageSize := 24
	for _, seg := range segments {
		ramImageSize += 8 + len(seg.data)
	}
	ramImageSize += 16 - ramImageSize%16
	ramImageSize += 32

	iromOffset, dromOffset, err = esp32s3FlashLayout(ramImageSize, iromAddr, len(iromData), dromAddr, len(dromData), flashCap)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	irom = &espImageSegment{addr: iromAddr, data: iromData}
	drom = &espImageSegment{addr: dromAddr, data: dromData}

	syms, err := inf.Symbols()
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("ESP32-S3: reading symbols: %w", err)
	}
	patch := func(name string, value uint32) error {
		var addr uint64
		found := false
		for _, s := range syms {
			if s.Name == name {
				addr = s.Value
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("ESP32-S3: symbol %s not found", name)
		}
		for _, seg := range segments {
			start := uint64(seg.addr)
			end := start + uint64(len(seg.data))
			if addr >= start && addr+4 <= end {
				off := int(addr - start)
				binary.LittleEndian.PutUint32(seg.data[off:], value)
				return nil
			}
		}
		return fmt.Errorf("ESP32-S3: symbol %s (0x%x) not in a RAM segment", name, addr)
	}
	if err := patch("_irom_flash_addr", uint32(iromOffset)&^uint32(pageSize-1)); err != nil {
		return nil, nil, 0, 0, err
	}
	if err := patch("_drom_flash_addr", uint32(dromOffset)&^uint32(pageSize-1)); err != nil {
		return nil, nil, 0, 0, err
	}
	return irom, drom, iromOffset, dromOffset, nil
}

// esp32s3FlashLayout places the IROM and DROM payloads after the RAM image
// and checks that the last byte lands inside the target's flash capacity.
func esp32s3FlashLayout(ramImageSize int, iromAddr uint32, iromLen int, dromAddr uint32, dromLen, flashCap int) (iromOffset, dromOffset int, err error) {
	iromOffset = esp32s3FlashOffset(ramImageSize, iromAddr)
	dromOffset = esp32s3FlashOffset(iromOffset+iromLen, dromAddr)
	if dromOffset+dromLen > flashCap {
		return 0, 0, fmt.Errorf("ESP32-S3: flash sections end at flash offset %#x, beyond the %d MiB flash", dromOffset+dromLen, flashCap>>20)
	}
	return iromOffset, dromOffset, nil
}

// esp32s3FlashOffset returns the first flash offset at or after minOffset that
// is congruent to addr modulo the 64 KiB cache MMU page size.
func esp32s3FlashOffset(minOffset int, addr uint32) int {
	const pageSize = 0x10000
	offset := (minOffset &^ (pageSize - 1)) + int(addr&(pageSize-1))
	if offset < minOffset {
		offset += pageSize
	}
	return offset
}

// appendESP32S3FlashSections appends the IROM and DROM payloads at their
// computed flash offsets, zero-padding the gaps.
func appendESP32S3FlashSections(out *bytes.Buffer, irom *espImageSegment, iromOffset int, drom *espImageSegment, dromOffset int) {
	if out.Len() < iromOffset {
		out.Write(make([]byte, iromOffset-out.Len()))
	}
	out.Write(irom.data)
	if out.Len() < dromOffset {
		out.Write(make([]byte, dromOffset-out.Len()))
	}
	out.Write(drom.data)
}
