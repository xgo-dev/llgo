package ota

import (
	"crypto/sha256"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// ESP application image format constants (components/bootloader_support/
// include/esp_app_format.h and esp_app_desc.h in ESP-IDF).
const (
	imageHeaderMagic   = 0xE9
	appDescMagic       = 0xABCD5432
	imageHeaderSize    = 24
	segmentHeaderSize  = 8
	appDescSize        = 256
	imageHashSize      = 32
	maxImageSegments   = 16
	maxSegmentDataSize = 16 * 1024 * 1024
	defaultMMUPageSize = 0x10000
)

// AppDesc is the ESP-IDF application descriptor embedded at image offset
// 0x20 (the first segment's first 256 bytes). The bootloader reads the
// magic, MMU page size and eFuse revision bounds from it; OTA callers use
// the version fields and the embedded ELF digest for reporting.
type AppDesc struct {
	Magic          uint32
	SecureVersion  uint32
	Version        string
	ProjectName    string
	Time           string
	Date           string
	IDFVersion     string
	AppELFSHA256   [32]byte
	MinEfuseBlkRev uint16
	MaxEfuseBlkRev uint16
	MMUPageSize    uint8
	SPIFlashMode   uint8
}

// ImageInfo is the result of parsing and validating an application image.
type ImageInfo struct {
	Length       uint32
	ChipID       uint16
	EntryAddr    uint32
	SPIMode      uint8
	SegmentCount uint8
	AppDesc      AppDesc
	SHA256       [32]byte
}

// imageOpts bounds and cross-checks one image parse. partitionSize 0 means
// unbounded; partitionOffset is the flash address the image starts at (the
// bootloader's MMU alignment check is relative to that absolute address).
type imageOpts struct {
	partitionOffset uint32
	partitionSize   uint32
	checkChip       bool
	chipID          uint16
	checkSPIMode    bool
	spiMode         uint8
	// checkHeaderSPIMode compares the image header's spi_mode byte with
	// headerSPIMode (the running image's header byte). The app descriptor's
	// spi_flash_mode is a different encoding (IDF stores CONFIG value 1..5
	// there, llgo stores the header value), so the header comparison is the
	// one that is always meaningful.
	checkHeaderSPIMode bool
	headerSPIMode      uint8
	sink               imageSink
}

// imageSink receives every raw image byte in order as it is validated. A
// streaming flash writer implements it; read-back validation leaves it nil.
type imageSink interface {
	Write(p []byte) error
}

// byteReader is the minimal input contract the image parser needs. It is
// satisfied by the HTTP body reader, the flash reader and test fakes.
type byteReader interface {
	Read(p []byte) (int, error)
}

func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }
func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
func putLe32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

// cstr returns the NUL-terminated prefix of a fixed-size descriptor field.
func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func parseAppDesc(b []byte) (AppDesc, error) {
	if len(b) < appDescSize {
		return AppDesc{}, esperr.Wrap("esp/ota: app descriptor", ErrBadImage)
	}
	magic := le32(b[0:4])
	if magic != appDescMagic {
		return AppDesc{}, esperr.Wrap("esp/ota: app descriptor", ErrBadImage)
	}
	d := AppDesc{
		Magic:          magic,
		SecureVersion:  le32(b[4:8]),
		Version:        cstr(b[16:48]),
		ProjectName:    cstr(b[48:80]),
		Time:           cstr(b[80:96]),
		Date:           cstr(b[96:112]),
		IDFVersion:     cstr(b[112:144]),
		MinEfuseBlkRev: le16(b[176:178]),
		MaxEfuseBlkRev: le16(b[178:180]),
		MMUPageSize:    b[180],
		SPIFlashMode:   b[181],
	}
	copy(d.AppELFSHA256[:], b[144:176])
	return d, nil
}

const (
	chipIDESP32C3  uint16 = 5
	chipIDESP32S3  uint16 = 0x0009
	chipIDESP32S31 uint16 = 0x20
)

// isFlashMapped reports whether a segment load address lives in one of the
// XIP flash windows for the image's chip. ESP32-C3/S3 have internal IRAM/DRAM
// at 0x403xxxxx, which overlaps the ESP32-S31 unified flash window; keep the
// windows chip-specific so internal RAM segments are not alignment-checked as
// flash-mapped data.
func isFlashMapped(addr uint32, chipID uint16) bool {
	switch chipID {
	case chipIDESP32C3:
		return (addr >= 0x3C000000 && addr < 0x3C800000) ||
			(addr >= 0x42000000 && addr < 0x42800000)
	case chipIDESP32S3:
		return (addr >= 0x3C000000 && addr < 0x3D000000) ||
			(addr >= 0x42000000 && addr < 0x42800000)
	case chipIDESP32S31:
		return addr >= 0x40000000 && addr < 0x44000000
	default:
		return (addr >= 0x40000000 && addr < 0x44000000) ||
			(addr >= 0x3C000000 && addr < 0x3E000000)
	}
}

// checkSegmentAlign mirrors the bootloader's verify_segment_header check:
// a flash-mapped segment's data offset and load address must agree modulo
// the MMU page size taken from the app descriptor.
func checkSegmentAlign(partOffset, dataOff, loadAddr, pageSize uint32, chipID uint16) error {
	if !isFlashMapped(loadAddr, chipID) || pageSize == 0 {
		return nil
	}
	if (partOffset+dataOff)%pageSize != loadAddr%pageSize {
		return esperr.Wrap("esp/ota: segment alignment", ErrBadImage)
	}
	return nil
}

func checkImageBounds(pos, add, partSize uint32) error {
	if partSize != 0 && uint64(pos)+uint64(add) > uint64(partSize) {
		return esperr.Wrap("esp/ota: image size", ErrImageTooLarge)
	}
	return nil
}

// readExact fills p from r, mapping a premature EOF to ErrShortRead.
func readExact(r byteReader, p []byte) error {
	for len(p) > 0 {
		n, err := r.Read(p)
		if n > 0 {
			p = p[n:]
		}
		if len(p) == 0 {
			return nil
		}
		if err != nil {
			if isErr(err, esperr.ErrEOF) {
				return esperr.Wrap("esp/ota: image", ErrShortRead)
			}
			return err
		}
		if n == 0 {
			return esperr.Wrap("esp/ota: image", ErrShortRead)
		}
	}
	return nil
}

// parseImage validates an ESP application image from r. It streams the raw
// bytes to opts.sink (when set) and verifies the header, segment layout,
// app descriptor, XOR checksum and appended SHA-256 digest. The image must
// have hash_appended set: the digest is what makes a truncated or corrupted
// download detectable before the boot slot is switched.
func parseImage(r byteReader, opts *imageOpts) (*ImageInfo, error) {
	if opts == nil {
		opts = &imageOpts{}
	}
	var hdr [imageHeaderSize]byte
	if err := readExact(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != imageHeaderMagic {
		return nil, esperr.Wrap("esp/ota: image header", ErrBadImage)
	}
	segCount := hdr[1]
	if segCount == 0 || segCount > maxImageSegments {
		return nil, esperr.Wrap("esp/ota: segment count", ErrBadImage)
	}
	if hdr[23] == 0 {
		return nil, esperr.Wrap("esp/ota: image has no appended SHA-256", ErrBadImage)
	}
	chipID := le16(hdr[12:14])
	if opts.checkChip && chipID != opts.chipID {
		return nil, esperr.Wrap("esp/ota: image chip", ErrChipMismatch)
	}
	if opts.checkHeaderSPIMode && hdr[2] != opts.headerSPIMode {
		return nil, esperr.Wrap("esp/ota: image flash mode", ErrFlashModeMismatch)
	}

	h := sha256.New()
	h.Write(hdr[:])
	if opts.sink != nil {
		if err := opts.sink.Write(hdr[:]); err != nil {
			return nil, err
		}
	}
	pos := uint32(imageHeaderSize)
	checksum := byte(0xEF)
	var desc AppDesc
	pageSize := uint32(defaultMMUPageSize)
	buf := make([]byte, 1024)

	feedData := func(p []byte) error {
		h.Write(p)
		for _, b := range p {
			checksum ^= b
		}
		if opts.sink != nil {
			return opts.sink.Write(p)
		}
		return nil
	}

	for i := 0; i < int(segCount); i++ {
		var sh [segmentHeaderSize]byte
		if err := readExact(r, sh[:]); err != nil {
			return nil, err
		}
		loadAddr := le32(sh[0:4])
		dataLen := le32(sh[4:8])
		if dataLen%4 != 0 || dataLen >= maxSegmentDataSize {
			return nil, esperr.Wrap("esp/ota: segment length", ErrBadImage)
		}
		if err := checkImageBounds(pos, segmentHeaderSize+dataLen, opts.partitionSize); err != nil {
			return nil, err
		}
		h.Write(sh[:])
		if opts.sink != nil {
			if err := opts.sink.Write(sh[:]); err != nil {
				return nil, err
			}
		}
		pos += segmentHeaderSize
		dataOff := pos

		if i == 0 {
			if dataLen < appDescSize {
				return nil, esperr.Wrap("esp/ota: missing app descriptor", ErrBadImage)
			}
			var db [appDescSize]byte
			if err := readExact(r, db[:]); err != nil {
				return nil, err
			}
			if err := feedData(db[:]); err != nil {
				return nil, err
			}
			pos += appDescSize
			var err error
			desc, err = parseAppDesc(db[:])
			if err != nil {
				return nil, err
			}
			if desc.MMUPageSize > 20 {
				return nil, esperr.Wrap("esp/ota: MMU page size", ErrBadImage)
			}
			if desc.MMUPageSize > 0 {
				pageSize = 1 << desc.MMUPageSize
			}
			if opts.checkSPIMode && opts.spiMode != 0 && desc.SPIFlashMode != 0 &&
				desc.SPIFlashMode != opts.spiMode {
				return nil, esperr.Wrap("esp/ota: image flash mode", ErrFlashModeMismatch)
			}
			if err := checkSegmentAlign(opts.partitionOffset, dataOff, loadAddr, pageSize, chipID); err != nil {
				return nil, err
			}
			remaining := dataLen - appDescSize
			for remaining > 0 {
				n := uint32(len(buf))
				if n > remaining {
					n = remaining
				}
				if err := readExact(r, buf[:n]); err != nil {
					return nil, err
				}
				if err := feedData(buf[:n]); err != nil {
					return nil, err
				}
				pos += n
				remaining -= n
			}
			continue
		}

		if err := checkSegmentAlign(opts.partitionOffset, dataOff, loadAddr, pageSize, chipID); err != nil {
			return nil, err
		}
		remaining := dataLen
		for remaining > 0 {
			n := uint32(len(buf))
			if n > remaining {
				n = remaining
			}
			if err := readExact(r, buf[:n]); err != nil {
				return nil, err
			}
			if err := feedData(buf[:n]); err != nil {
				return nil, err
			}
			pos += n
			remaining -= n
		}
	}

	// Checksum block: zero padding up to the 16-byte boundary, then the
	// checksum byte in the last position.
	padLen := ((pos + 1 + 15) &^ 15) - pos
	if err := checkImageBounds(pos, padLen+imageHashSize, opts.partitionSize); err != nil {
		return nil, err
	}
	var pad [16]byte
	if err := readExact(r, pad[:padLen]); err != nil {
		return nil, err
	}
	if pad[padLen-1] != checksum {
		return nil, esperr.Wrap("esp/ota: image checksum", ErrBadImage)
	}
	h.Write(pad[:padLen])
	if opts.sink != nil {
		if err := opts.sink.Write(pad[:padLen]); err != nil {
			return nil, err
		}
	}
	pos += padLen

	sum := h.Sum(nil)
	var got [imageHashSize]byte
	if err := readExact(r, got[:]); err != nil {
		return nil, err
	}
	for i := 0; i < imageHashSize; i++ {
		if got[i] != sum[i] {
			return nil, esperr.Wrap("esp/ota: image SHA-256", ErrBadImage)
		}
	}
	if opts.sink != nil {
		if err := opts.sink.Write(got[:]); err != nil {
			return nil, err
		}
	}
	pos += imageHashSize

	info := &ImageInfo{
		Length:       pos,
		ChipID:       chipID,
		EntryAddr:    le32(hdr[4:8]),
		SPIMode:      hdr[2],
		SegmentCount: segCount,
		AppDesc:      desc,
	}
	copy(info.SHA256[:], sum)
	return info, nil
}

// flashReader adapts one partition of the flash device to byteReader for
// read-back validation.
type flashReader struct {
	dev  Device
	base uint32
	size uint32
	off  uint32
}

func (r *flashReader) Read(p []byte) (int, error) {
	if r.off >= r.size {
		return 0, esperr.ErrEOF
	}
	n := uint32(len(p))
	if n > r.size-r.off {
		n = r.size - r.off
	}
	if n == 0 {
		return 0, esperr.ErrEOF
	}
	if err := r.dev.Read(r.base+r.off, p[:n]); err != nil {
		return 0, esperr.Wrap("esp/ota: read flash", err)
	}
	r.off += n
	return int(n), nil
}

// flashSink erases and writes the image sequentially into a partition.
// Sectors are erased once, lazily, as the write cursor reaches them, so an
// update touches only the flash the new image actually occupies.
type flashSink struct {
	dev     Device
	part    Partition
	sector  uint32
	written uint32
	erased  uint32
}

func newFlashSink(dev Device, p Partition) (*flashSink, error) {
	if dev == nil {
		return nil, ErrInvalidArg
	}
	sec := dev.SectorSize()
	if sec == 0 || p.Size == 0 || p.Offset%sec != 0 || p.Size%sec != 0 ||
		uint64(p.Offset)+uint64(p.Size) > 1<<32 {
		return nil, esperr.Wrap("esp/ota: partition layout", ErrInvalidPartition)
	}
	return &flashSink{dev: dev, part: p, sector: sec}, nil
}

func (s *flashSink) Write(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if uint64(s.written)+uint64(len(p)) > uint64(s.part.Size) {
		return esperr.Wrap("esp/ota: write", ErrImageTooLarge)
	}
	end := s.written + uint32(len(p))
	for s.erased < end {
		sectorIdx := (s.part.Offset + s.erased) / s.sector
		if err := s.dev.EraseSector(sectorIdx); err != nil {
			return esperr.Wrap("esp/ota: erase flash", err)
		}
		s.erased += s.sector
	}
	if err := s.dev.Write(s.part.Offset+s.written, p); err != nil {
		return esperr.Wrap("esp/ota: write flash", err)
	}
	s.written = end
	return nil
}

// readAppDesc reads and parses the descriptor from the first segment of
// the image in partition p. ok is false when the descriptor magic does not
// match (an empty or foreign partition); I/O errors are returned as errors.
func readAppDesc(dev Device, p Partition) (desc AppDesc, ok bool, err error) {
	if dev == nil {
		return AppDesc{}, false, ErrInvalidArg
	}
	const descOff = imageHeaderSize + segmentHeaderSize
	if p.Size < descOff+appDescSize || uint64(p.Offset)+uint64(descOff+appDescSize) > 1<<32 {
		return AppDesc{}, false, esperr.Wrap("esp/ota: app descriptor bounds", ErrInvalidPartition)
	}
	var b [appDescSize]byte
	if err := dev.Read(p.Offset+descOff, b[:]); err != nil {
		return AppDesc{}, false, esperr.Wrap("esp/ota: read app descriptor", err)
	}
	d, perr := parseAppDesc(b[:])
	if perr != nil {
		return AppDesc{}, false, nil
	}
	return d, true, nil
}

// ReadAppDesc returns the application descriptor stored in partition p.
func ReadAppDesc(dev Device, p Partition) (AppDesc, error) {
	d, ok, err := readAppDesc(dev, p)
	if err != nil {
		return AppDesc{}, err
	}
	if !ok {
		return AppDesc{}, esperr.Wrap("esp/ota: app descriptor", ErrBadImage)
	}
	return d, nil
}

// readImageHeader reads the chip id and the flash SPI mode byte from the
// image header at the start of partition p. ok is false when the magic does
// not match; a partition too small to hold a header is an error.
func readImageHeader(dev Device, p Partition) (chipID uint16, spiMode uint8, ok bool, err error) {
	if dev == nil {
		return 0, 0, false, ErrInvalidArg
	}
	if p.Size < imageHeaderSize || uint64(p.Offset)+uint64(imageHeaderSize) > 1<<32 {
		return 0, 0, false, esperr.Wrap("esp/ota: image header bounds", ErrInvalidPartition)
	}
	var hdr [imageHeaderSize]byte
	if err := dev.Read(p.Offset, hdr[:]); err != nil {
		return 0, 0, false, esperr.Wrap("esp/ota: read image header", err)
	}
	if hdr[0] != imageHeaderMagic {
		return 0, 0, false, nil
	}
	return le16(hdr[12:14]), hdr[2], true, nil
}

// ValidatePartition parses and validates the application image stored in
// partition p (header, segments, app descriptor, checksum and SHA-256).
func ValidatePartition(dev Device, p Partition) (*ImageInfo, error) {
	if dev == nil || p.Size == 0 {
		return nil, ErrInvalidArg
	}
	fr := &flashReader{dev: dev, base: p.Offset, size: p.Size}
	return parseImage(fr, &imageOpts{partitionOffset: p.Offset, partitionSize: p.Size})
}
