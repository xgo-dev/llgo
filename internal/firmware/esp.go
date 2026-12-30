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

// espFlashImageSize is the flash capacity assumed when a target does not
// declare flash-size (MiB): the image header advertises 4 MiB and the image
// file is grown to that size.
const espFlashImageSize = 4 * 1024 * 1024

// espFlashWindowSize is the XIP window the flash-mapped ESP32-C3/S31
// layouts map the image into: targets/esp32c3-flash.memory.ld and
// targets/esp32s31-flash.memory.ld both set FLASH_LEN to 4 MiB, so the
// linker cannot place more image bytes than the window holds.
const espFlashWindowSize = 4 * 1024 * 1024

// espFlashCapacity returns the flash capacity in bytes from the target's
// flash-size (MiB), falling back to the 4 MiB default.
func espFlashCapacity(flashSizeMB int) int {
	if flashSizeMB > 0 {
		return flashSizeMB * 1024 * 1024
	}
	return espFlashImageSize
}

// parseESPFlashSize reads the flash size (MiB) from the target's format
// detail string; an empty string keeps the format default.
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

// espFlashSizeCode maps a flash size in MiB to the ESP image header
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

// makeESPFirmareImage converts an input ELF file to an image file for an ESP32 or
// ESP8266 chip. This is a special purpose image format just for the ESP chip
// family, and is parsed by the on-chip mask ROM bootloader.
//
// The following documentation has been used:
// https://github.com/espressif/esptool/wiki/Firmware-Image-Format
// https://github.com/espressif/esp-idf/blob/8fbb63c2a701c22ccf4ce249f43aded73e134a34/components/bootloader_support/include/esp_image_format.h#L58
// https://github.com/espressif/esptool/blob/master/esptool.py
func makeESPFirmareImage(infile, outfile, format, fmtDetail string) error {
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
	flashSizeMB, err := parseESPFlashSize(fmtDetail)
	if err != nil {
		return err
	}
	flashCap := espFlashCapacity(flashSizeMB)

	// Load all segments to be written to the image. These are actually ELF
	// sections, not true ELF segments (similar to how esptool does it).
	var segments, flashSegments []*espImageSegment
	for _, section := range inf.Sections {
		if section.Size == 0 || section.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		switch section.Type {
		case elf.SHT_PROGBITS, elf.SHT_INIT_ARRAY, elf.SHT_PREINIT_ARRAY, elf.SHT_FINI_ARRAY:
			// Keep allocatable data sections that may contain startup tables.
			// With some linker layouts, .rodata can be emitted as INIT/PREINIT/FINI_ARRAY
			// type when constructor arrays are merged into it.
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
		if chip == "esp32s3" && esp32s3FlashRegion(addr) {
			// Flash-mapped sections are not ROM-loaded segments: the startup
			// code maps them through the cache MMU after the RAM image.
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

	// Sort the segments by address. This is what esptool does too.
	sort.SliceStable(segments, func(i, j int) bool { return segments[i].addr < segments[j].addr })

	// ESP32-S3: compute the flash offsets of the IROM/DROM sections (placed
	// after the RAM image, each on a 64 KiB MMU page boundary matching its
	// VMA low bits), and patch their physical page addresses into the RAM
	// image where the startup code reads them.
	var s3Irom, s3Drom *espImageSegment
	var s3IromOffset, s3DromOffset int
	if chip == "esp32s3" && len(flashSegments) > 0 {
		var err error
		s3Irom, s3Drom, s3IromOffset, s3DromOffset, err = prepareESP32S3Flash(inf, segments, flashSegments, flashCap)
		if err != nil {
			return err
		}
	}

	// esp32s31: the second-stage bootloader verifies every flash-mapped (XIP)
	// segment with `data_offset % mmu_page_size == load_addr % mmu_page_size`
	// (bootloader_support/esp_image_format.c). Sequential packing only
	// preserves that invariant by luck; one drifting section misaligns every
	// later segment and the app fails to boot with "Segment N load address
	// ... doesn't match data". Two esptool-compatible fixes:
	//   1. merge exactly-contiguous flash segments (bin_image.py
	//      merge_adjacent_segments: never pad gaps, just concatenate),
	//   2. before writing a mapped segment's 8-byte header, pad so its data
	//      starts at the same offset within the 64 KiB MMU page as its load
	//      address (bin_image.py get_alignment_data_needed). The flash data
	//      offset equals outf.Len() because the app partition base (0x10000)
	//      is itself page-aligned. Already-aligned images are untouched.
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

	// Calculate checksum over the segment data. This is used in the image
	// footer.
	checksum := uint8(0xef)
	for _, segment := range segments {
		for _, b := range segment.data {
			checksum ^= b
		}
	}

	// Write first to an in-memory buffer, primarily so that we can easily
	// calculate a hash over the entire image.
	// An added benefit is that we don't need to check for errors all the time.
	outf := &bytes.Buffer{}

	if makeImage {
		// For QEMU emulation, we need to place the image at the correct offset.
		// ESP32 (Xtensa): bootloader starts at 0x1000, so we pad 4KB of zeros.
		// ESP32-C3 (RISC-V): bootloader starts at 0x0, so no padding needed.
		// ESP32-S31 (RISC-V): bootloader starts at 0x2000 (the first two flash
		// sectors are reserved), so we pad 8KB of zeros.
		if chip == "esp32" {
			outf.Write(make([]byte, 4096))
		} else if chip == "esp32s31" {
			outf.Write(make([]byte, 8192))
		}
	}

	// Chip IDs. Source:
	// https://github.com/espressif/esp-idf/blob/master/components/bootloader_support/include/esp_app_format.h
	chip_id := map[string]uint16{
		"esp32":    0x0000,
		"esp32c3":  0x0005,
		"esp32s31": 0x0020,
		"esp32s3":  0x0009,
	}[chip]

	// Image header.
	switch chip {
	case "esp32", "esp32c3", "esp32s31", "esp32s3":
		// Header format:
		// https://github.com/espressif/esp-idf/blob/v4.3/components/bootloader_support/include/esp_app_format.h#L71
		// Note: not adding a SHA256 hash as the binary is modified by
		// esptool.py while flashing and therefore the hash won't be valid
		// anymore.
		spiSpeedSize := uint8(0x1f) // 80 MHz, 2 MiB
		if flashMapped || chip == "esp32s3" {
			// 80 MHz, 4 MiB by default: the header size nibble sets the
			// ROM's chip_size, which bounds ROM spiflash addresses. A
			// target with flash-size (MiB) overrides the nibble.
			sizeCode := uint8(2) // 4 MiB
			if flashSizeMB > 0 {
				code, ok := espFlashSizeCode(flashSizeMB)
				if !ok {
					return fmt.Errorf("unsupported flash size %d MiB for %s", flashSizeMB, chip)
				}
				sizeCode = code
			}
			spiSpeedSize = sizeCode<<4 | 0x0f
		}
		binary.Write(outf, binary.LittleEndian, struct {
			magic          uint8
			segment_count  uint8
			spi_mode       uint8
			spi_speed_size uint8
			entry_addr     uint32
			wp_pin         uint8
			spi_pin_drv    [3]uint8
			chip_id        uint16
			min_chip_rev   uint8
			reserved       [8]uint8
			hash_appended  bool
		}{
			magic:          0xE9,
			segment_count:  byte(len(segments)),
			spi_mode:       2, // ESP_IMAGE_SPI_MODE_DIO
			spi_speed_size: spiSpeedSize,
			entry_addr:     uint32(inf.Entry),
			wp_pin:         0xEE, // disable WP pin
			chip_id:        chip_id,
			hash_appended:  true, // add a SHA256 hash
		})
	case "esp8266":
		// Header format:
		// https://github.com/espressif/esptool/wiki/Firmware-Image-Format
		// Basically a truncated version of the ESP32 header.
		binary.Write(outf, binary.LittleEndian, struct {
			magic          uint8
			segment_count  uint8
			spi_mode       uint8
			spi_speed_size uint8
			entry_addr     uint32
		}{
			magic:          0xE9,
			segment_count:  byte(len(segments)),
			spi_mode:       0,    // irrelevant, replaced by esptool when flashing
			spi_speed_size: 0x20, // spi_speed, spi_size: replaced by esptool when flashing
			entry_addr:     uint32(inf.Entry),
		})
	default:
		return fmt.Errorf("builder: unknown binary format %#v, expected esp32 or esp8266", format)
	}

	// Write all segments to the image.
	// https://github.com/espressif/esptool/wiki/Firmware-Image-Format#segment
	for _, segment := range segments {
		if chip == "esp32s31" && isFlashMappedSeg(segment) {
			pad := (int(segment.addr)%0x10000 - (outf.Len()+8)%0x10000 + 0x10000) % 0x10000
			outf.Write(make([]byte, pad))
		}
		binary.Write(outf, binary.LittleEndian, struct {
			addr   uint32
			length uint32
		}{
			addr:   segment.addr,
			length: uint32(len(segment.data)),
		})
		outf.Write(segment.data)
	}

	// Footer, including checksum.
	// The entire image size must be a multiple of 16, so pad the image to one
	// byte less than that before writing the checksum.
	outf.Write(make([]byte, 15-outf.Len()%16))
	outf.WriteByte(checksum)

	if chip != "esp8266" {
		// SHA256 hash (to protect against image corruption, not for security).
		hash := sha256.Sum256(outf.Bytes())
		outf.Write(hash[:])
	}

	if flashMapped {
		if err := appendESP32C3FlashSections(outf, flashSegments, flashCap); err != nil {
			return err
		}
	}

	if chip == "esp32s3" && s3Irom != nil && s3Drom != nil {
		appendESP32S3FlashSections(outf, s3Irom, s3IromOffset, s3Drom, s3DromOffset)
	}

	// The image must fit in the target's flash: the header tells the ROM
	// the flash capacity, and the bootloader/partition table place the app
	// inside it.
	if outf.Len() > flashCap {
		return fmt.Errorf("%s: image size %d bytes exceeds the %d MiB flash", chip, outf.Len(), flashCap>>20)
	}

	// QEMU (or more precisely, qemu-system-xtensa from Espressif) expects the
	// image to be a certain size.
	if makeImage {
		// Fill the image to the declared flash capacity.
		grow := flashCap - outf.Len()
		if grow > 0 {
			fill := byte(0)
			if flashMapped {
				fill = 0xff
			}
			outf.Write(bytes.Repeat([]byte{fill}, grow))
		}
	}

	// Write the image to the output file.
	return os.WriteFile(outfile, outf.Bytes(), 0666)
}

// The boot code maps the same SPI flash offsets into the instruction and data
// windows. Keep these windows in sync with targets/esp32c3-flash.memory.ld.
func esp32c3FlashOffset(addr uint32) (uint32, bool) {
	for _, base := range [...]uint32{0x42000000, 0x3c000000} {
		if addr >= base && addr < base+espFlashWindowSize {
			return addr - base, true
		}
	}
	return 0, false
}

// The ROM loads only the checksummed SRAM image. Place mapped sections after
// that image at the offsets the flash MMU will use at runtime.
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

// prepareESP32S3Flash computes where the IROM (.text) and DROM (.rodata)
// sections sit in the flash image and patches the physical page addresses the
// startup code reads (_irom_flash_addr, _drom_flash_addr) in the RAM segments.
//
// The image layout matches the ROM-loaded RAM part (header + RAM segments +
// checksum + SHA-256) followed, at 64 KiB page boundaries whose low bits match
// the section VMA, by the raw IROM and DROM payloads. The cache MMU maps whole
// 64 KiB pages, so only the page-aligned physical address is recorded.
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
// is congruent to addr modulo the 64 KiB cache MMU page size. The cache maps
// whole pages, so the section must be placed at an offset whose low bits match
// its virtual address for the XIP address to resolve to the same bytes.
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
