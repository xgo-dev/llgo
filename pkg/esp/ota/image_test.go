package ota

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestParseAppDesc(t *testing.T) {
	b := defaultImage()
	raw := b.data[b.segDataOff[0] : b.segDataOff[0]+appDescSize]
	d, err := parseAppDesc(raw)
	if err != nil {
		t.Fatalf("parseAppDesc: %v", err)
	}
	if d.Magic != appDescMagic || d.Version != "1.0.0" || d.ProjectName != "llgo-ota-test" ||
		d.Time != "00:00:00" || d.Date != "Jan  1 2025" || d.IDFVersion != "llgo-baremetal" {
		t.Fatalf("unexpected descriptor: %+v", d)
	}
	if d.AppELFSHA256[0] != 0xAB || d.MMUPageSize != 16 || d.SPIFlashMode != 2 ||
		d.MinEfuseBlkRev != 0 || d.MaxEfuseBlkRev != 0xFFFF {
		t.Fatalf("unexpected descriptor fields: %+v", d)
	}
	if _, err := parseAppDesc(raw[:10]); !errors.Is(err, ErrBadImage) {
		t.Fatalf("short desc err = %v, want ErrBadImage", err)
	}
	bad := append([]byte(nil), raw...)
	bad[0] ^= 0xFF
	if _, err := parseAppDesc(bad); !errors.Is(err, ErrBadImage) {
		t.Fatalf("bad magic err = %v, want ErrBadImage", err)
	}
}

func TestCSTR(t *testing.T) {
	if got := cstr([]byte("abc\x00def")); got != "abc" {
		t.Fatalf("cstr with NUL = %q", got)
	}
	if got := cstr([]byte("abcdef")); got != "abcdef" {
		t.Fatalf("cstr without NUL = %q", got)
	}
}

func TestParseImageValid(t *testing.T) {
	b := defaultImage()
	sink := &captureSink{}
	opts := &imageOpts{
		partitionOffset: testOTA0Off,
		partitionSize:   testAppPartSize,
		checkChip:       true,
		chipID:          5,
		checkSPIMode:    true,
		spiMode:         2,
		sink:            sink,
	}
	info, err := parseImage(newSliceReader(b.data), opts)
	if err != nil {
		t.Fatalf("parseImage: %v", err)
	}
	if info.Length != uint32(len(b.data)) || info.ChipID != 5 || info.EntryAddr != 0x42000000 ||
		info.SPIMode != 2 || info.SegmentCount != 3 {
		t.Fatalf("unexpected info: %+v", info)
	}
	if info.AppDesc.Version != "1.0.0" {
		t.Fatalf("version = %q", info.AppDesc.Version)
	}
	wantSum := sha256.Sum256(b.data[:len(b.data)-imageHashSize])
	if info.SHA256 != wantSum {
		t.Fatal("SHA256 field does not match image digest")
	}
	if !bytes.Equal(sink.buf, b.data) {
		t.Fatalf("sink captured %d bytes, want %d", len(sink.buf), len(b.data))
	}

	// nil opts and a one-segment image with no extra data exercise the
	// defaults and the zero-remaining segment path.
	small := buildImage(imgSpec{
		chipID: 5, spiMode: 2, version: "1.0.0", mmuPageSize: 16, descSPIMode: 2,
		hashAppended: true,
	})
	info2, err := parseImage(newSliceReader(small.data), nil)
	if err != nil {
		t.Fatalf("parseImage(small): %v", err)
	}
	if info2.SegmentCount != 1 || info2.Length != uint32(len(small.data)) {
		t.Fatalf("unexpected small info: %+v", info2)
	}
}

type captureSink struct{ buf []byte }

func (s *captureSink) Write(p []byte) error {
	s.buf = append(s.buf, p...)
	return nil
}

type failSink struct {
	writes int
	failAt int
	err    error
}

func (s *failSink) Write(p []byte) error {
	if s.writes == s.failAt {
		return s.err
	}
	s.writes++
	return nil
}

func TestParseImageErrors(t *testing.T) {
	base := defaultImage()
	mut := func(fn func(b []byte, bi *builtImage)) []byte {
		cp := append([]byte(nil), base.data...)
		fn(cp, base)
		return cp
	}
	tooLongSeg := mut(func(b []byte, bi *builtImage) {
		putLe32(b[bi.segHdrOff[1]+4:], maxSegmentDataSize)
	})
	unalignedLen := mut(func(b []byte, bi *builtImage) {
		putLe32(b[bi.segHdrOff[1]+4:], 9)
	})
	shortFirst := mut(func(b []byte, bi *builtImage) {
		putLe32(b[bi.segHdrOff[0]+4:], 4)
	})
	badDesc := mut(func(b []byte, bi *builtImage) { b[bi.segDataOff[0]] ^= 0xFF })
	badMMU := mut(func(b []byte, bi *builtImage) { b[bi.segDataOff[0]+180] = 21 })
	badAlign := mut(func(b []byte, bi *builtImage) {
		off := bi.segHdrOff[2]
		addr := le32(b[off : off+4])
		putLe32(b[off:], addr+0x1000)
	})
	badChecksum := mut(func(b []byte, bi *builtImage) { b[bi.checksumOff] ^= 0xFF })
	badHash := mut(func(b []byte, bi *builtImage) { b[bi.hashOff] ^= 0x01 })

	cases := []struct {
		name string
		data []byte
		opts *imageOpts
		want error
	}{
		{"truncated header", base.data[:23], nil, ErrShortRead},
		{"bad magic", mut(func(b []byte, _ *builtImage) { b[0] = 0 }), nil, ErrBadImage},
		{"zero segments", mut(func(b []byte, _ *builtImage) { b[1] = 0 }), nil, ErrBadImage},
		{"too many segments", mut(func(b []byte, _ *builtImage) { b[1] = maxImageSegments + 1 }), nil, ErrBadImage},
		{"no hash appended", mut(func(b []byte, _ *builtImage) { b[23] = 0 }), nil, ErrBadImage},
		{"chip mismatch", base.data, &imageOpts{checkChip: true, chipID: 9}, ErrChipMismatch},
		{"flash mode mismatch", base.data, &imageOpts{checkSPIMode: true, spiMode: 1}, ErrFlashModeMismatch},
		{"flash mode zero exempt", base.data, &imageOpts{checkSPIMode: true, spiMode: 0}, nil},
		{"segment length not multiple of 4", unalignedLen, nil, ErrBadImage},
		{"segment length too big", tooLongSeg, nil, ErrBadImage},
		{"image exceeds partition", base.data, &imageOpts{partitionSize: 64}, ErrImageTooLarge},
		{"first segment too short for desc", shortFirst, nil, ErrBadImage},
		{"bad app desc magic", badDesc, nil, ErrBadImage},
		{"mmu page size too large", badMMU, nil, ErrBadImage},
		{"segment alignment", badAlign, nil, ErrBadImage},
		{"bad checksum", badChecksum, nil, ErrBadImage},
		{"bad hash", badHash, nil, ErrBadImage},
		{"truncated in first segment", base.data[:100], nil, ErrShortRead},
		{"truncated at second segment header", base.data[:base.segHdrOff[1]+4], nil, ErrShortRead},
		{"truncated in first segment extra data", base.data[:base.segDataOff[0]+appDescSize+50], nil, ErrShortRead},
		{"truncated in second segment data", base.data[:base.segDataOff[1]+4], nil, ErrShortRead},
		{"first segment alignment", base.data, &imageOpts{partitionOffset: testOTA0Off + 0x10}, ErrBadImage},
		{"checksum block exceeds partition", base.data, &imageOpts{partitionSize: uint32(base.checksumOff)}, ErrImageTooLarge},
		{"truncated in checksum block", base.data[:base.checksumOff], nil, ErrShortRead},
		{"truncated hash", base.data[:len(base.data)-1], nil, ErrShortRead},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseImage(newSliceReader(tc.data), tc.opts)
			if tc.want == nil {
				if err != nil || info == nil {
					t.Fatalf("parseImage = %v, %v; want success", info, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("parseImage err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParseImageReaderErrors(t *testing.T) {
	// Non-EOF reader errors propagate untouched.
	boom := errors.New("read boom")
	_, err := parseImage(errReader{err: boom}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	// A reader that makes no progress is a short read.
	_, err = parseImage(zeroReader{}, nil)
	if !errors.Is(err, ErrShortRead) {
		t.Fatalf("zero reader err = %v, want ErrShortRead", err)
	}
	// Underlying error after a complete image surfaces while reading the
	// checksum block.
	b := defaultImage()
	r := &errAfterReader{data: b.data[:b.checksumOff], err: boom}
	if _, err := parseImage(r, nil); !errors.Is(err, boom) {
		t.Fatalf("err after data = %v, want boom", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read(p []byte) (int, error) { return 0, r.err }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { return 0, nil }

type errAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func TestParseImageSinkErrors(t *testing.T) {
	b := defaultImage()
	boom := errors.New("sink boom")
	// The default image produces 10 sink writes; failing each in turn
	// covers every sink error path in the parser.
	for i := 0; i < 11; i++ {
		fs := &failSink{failAt: i, err: boom}
		_, err := parseImage(newSliceReader(b.data), &imageOpts{sink: fs})
		if !errors.Is(err, boom) {
			t.Fatalf("failAt %d: err = %v, want sink boom", i, err)
		}
	}
}

func TestReadExact(t *testing.T) {
	p := make([]byte, 4)
	if err := readExact(newSliceReader([]byte("abcd")), p); err != nil {
		t.Fatalf("readExact: %v", err)
	}
	if string(p) != "abcd" {
		t.Fatalf("p = %q", p)
	}
	if err := readExact(newSliceReader([]byte("ab")), p); !errors.Is(err, ErrShortRead) {
		t.Fatalf("short err = %v", err)
	}
	boom := errors.New("x")
	if err := readExact(errReader{err: boom}, p); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if err := readExact(zeroReader{}, p); !errors.Is(err, ErrShortRead) {
		t.Fatalf("zero err = %v", err)
	}
	// Empty destination succeeds without reading.
	if err := readExact(errReader{err: boom}, nil); err != nil {
		t.Fatalf("empty readExact = %v", err)
	}
}

func TestImageHelpers(t *testing.T) {
	cases := []struct {
		addr   uint32
		chipID uint16
		want   bool
	}{
		{0x3BFFFFFF, chipIDESP32C3, false},
		{0x3C000000, chipIDESP32C3, true},
		{0x3C7FFFFF, chipIDESP32C3, true},
		{0x3C800000, chipIDESP32C3, false},
		{0x3FC80000, chipIDESP32C3, false},
		{0x403BA000, chipIDESP32C3, false},
		{0x42000000, chipIDESP32C3, true},
		{0x427FFFFF, chipIDESP32C3, true},
		{0x42800000, chipIDESP32C3, false},
		{0x3BFFFFFF, chipIDESP32S3, false},
		{0x3C000000, chipIDESP32S3, true},
		{0x3CFFFFFF, chipIDESP32S3, true},
		{0x3D000000, chipIDESP32S3, false},
		{0x40378000, chipIDESP32S3, false},
		{0x42000000, chipIDESP32S3, true},
		{0x427FFFFF, chipIDESP32S3, true},
		{0x42800000, chipIDESP32S3, false},
		{0x40000000, chipIDESP32S31, true},
		{0x43FFFFFF, chipIDESP32S31, true},
		{0x44000000, chipIDESP32S31, false},
		{0x40000000, 0, true},
	}
	for _, c := range cases {
		if got := isFlashMapped(c.addr, c.chipID); got != c.want {
			t.Errorf("isFlashMapped(%#x, %#x) = %v, want %v", c.addr, c.chipID, got, c.want)
		}
	}
	if err := checkSegmentAlign(0x20000, 0x20, 0x3C000020, 0x10000, chipIDESP32C3); err != nil {
		t.Fatalf("aligned: %v", err)
	}
	if err := checkSegmentAlign(0x20000, 0x24, 0x3C000020, 0x10000, chipIDESP32C3); !errors.Is(err, ErrBadImage) {
		t.Fatalf("misaligned err = %v", err)
	}
	if err := checkSegmentAlign(0x20000, 0x24, 0x3FC80000, 0x10000, chipIDESP32C3); err != nil {
		t.Fatalf("non-mapped: %v", err)
	}
	if err := checkSegmentAlign(0x10000, 0x20, 0x3C000020, 0x10000, chipIDESP32S3); err != nil {
		t.Fatalf("s3 DROM segment alignment: %v", err)
	}
	if err := checkSegmentAlign(0x10000, 0x24, 0x3C000020, 0x10000, chipIDESP32S3); !errors.Is(err, ErrBadImage) {
		t.Fatalf("s3 DROM misalignment err = %v, want ErrBadImage", err)
	}
	if err := checkSegmentAlign(0x10000, 0x24, 0x40378000, 0x10000, chipIDESP32S3); err != nil {
		t.Fatalf("s3 RAM segment must not require flash alignment: %v", err)
	}
	// C3 internal IRAM at 0x403ba000 overlaps S31's unified flash window but
	// is not flash-mapped on C3.
	if err := checkSegmentAlign(0x210000, 0x24, 0x403BA000, 0x10000, chipIDESP32C3); err != nil {
		t.Fatalf("c3 IRAM segment must not require flash alignment: %v", err)
	}
	if err := checkSegmentAlign(0x20000, 0x24, 0x3C000020, 0, chipIDESP32C3); err != nil {
		t.Fatalf("zero page size: %v", err)
	}
	if err := checkImageBounds(10, 5, 0); err != nil {
		t.Fatalf("unbounded: %v", err)
	}
	if err := checkImageBounds(10, 5, 15); err != nil {
		t.Fatalf("exact fit: %v", err)
	}
	if err := checkImageBounds(10, 6, 15); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("overflow err = %v", err)
	}
	if le16([]byte{0x34, 0x12}) != 0x1234 {
		t.Fatal("le16")
	}
}

func TestFlashReader(t *testing.T) {
	dev := newMemDev(0x10000)
	for i := range dev.data {
		dev.data[i] = byte(i)
	}
	r := &flashReader{dev: dev, base: 0x100, size: 8}
	buf := make([]byte, 3)
	if n, err := r.Read(buf); n != 3 || err != nil || !bytes.Equal(buf, []byte{0, 1, 2}) {
		t.Fatalf("Read = %d, %v, %v", n, err, buf)
	}
	big := make([]byte, 16)
	if n, err := r.Read(big); n != 5 || err != nil {
		t.Fatalf("Read rest = %d, %v", n, err)
	}
	if n, err := r.Read(buf); n != 0 || !errors.Is(err, esperr.ErrEOF) {
		t.Fatalf("EOF = %d, %v", n, err)
	}
	if n, err := (&flashReader{dev: dev, base: 0, size: 4}).Read(nil); n != 0 || !errors.Is(err, esperr.ErrEOF) {
		t.Fatalf("zero-len read = %d, %v", n, err)
	}
	dev.failReadOff = 0x100
	r2 := &flashReader{dev: dev, base: 0x100, size: 8}
	if _, err := r2.Read(buf); err == nil {
		t.Fatalf("expected wrapped read error, got %v", err)
	}
}

func TestFlashSink(t *testing.T) {
	dev := newMemDev(testFlashSize)
	part := Partition{Label: "ota_1", Offset: testOTA1Off, Size: testAppPartSize}
	s, err := newFlashSink(dev, part)
	if err != nil {
		t.Fatalf("newFlashSink: %v", err)
	}
	// Empty write is a no-op.
	if err := s.Write(nil); err != nil {
		t.Fatalf("empty Write: %v", err)
	}
	chunk1 := bytes.Repeat([]byte{0x11}, 1000)
	chunk2 := bytes.Repeat([]byte{0x22}, 5000)
	if err := s.Write(chunk1); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if err := s.Write(chunk2); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if dev.eraseCount != 2 {
		t.Fatalf("eraseCount = %d, want 2", dev.eraseCount)
	}
	if !bytes.Equal(dev.data[part.Offset:part.Offset+1000], chunk1) ||
		!bytes.Equal(dev.data[part.Offset+1000:part.Offset+6000], chunk2) {
		t.Fatal("flash contents mismatch")
	}
	// Writing into the next sector erases it once; a second write in the
	// same sector does not re-erase.
	if err := s.Write(make([]byte, 3000)); err != nil {
		t.Fatalf("Write 3: %v", err)
	}
	if dev.eraseCount != 3 {
		t.Fatalf("eraseCount = %d, want 3", dev.eraseCount)
	}
	if err := s.Write(make([]byte, 100)); err != nil {
		t.Fatalf("Write 4: %v", err)
	}
	if dev.eraseCount != 3 {
		t.Fatalf("eraseCount = %d, want 3", dev.eraseCount)
	}
	// Exceeding the partition fails before erasing.
	over := make([]byte, int(part.Size-s.written)+1)
	if err := s.Write(over); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("too large err = %v", err)
	}

	// Erase failure.
	eraseDev := newMemDev(testFlashSize)
	eraseDev.failEraseSec = int64(testOTA1Off / SectorSize4096)
	es, err := newFlashSink(eraseDev, part)
	if err != nil {
		t.Fatal(err)
	}
	if err := es.Write([]byte{1}); err == nil {
		t.Fatal("expected erase failure")
	}
	// Write failure.
	writeDev := newMemDev(testFlashSize)
	writeDev.failWriteOff = testOTA1Off
	ws, err := newFlashSink(writeDev, part)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write([]byte{1}); err == nil {
		t.Fatal("expected write failure")
	}
	// Invalid geometry.
	if _, err := newFlashSink(nil, part); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	zeroSector := newMemDev(testFlashSize)
	zeroSector.sectorSize = 0
	if _, err := newFlashSink(zeroSector, part); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("zero sector err = %v", err)
	}
	if _, err := newFlashSink(dev, Partition{Offset: 0x100, Size: 0x1000}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("misaligned offset err = %v", err)
	}
	if _, err := newFlashSink(dev, Partition{Offset: 0x1000, Size: 0x100}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("misaligned size err = %v", err)
	}
	if _, err := newFlashSink(dev, Partition{Offset: 0x1000, Size: 0}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("zero size err = %v", err)
	}
	if _, err := newFlashSink(dev, Partition{Offset: 0xFFFFF000, Size: 0x2000}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("overflow range err = %v", err)
	}
}

func TestPartitionImageHelpers(t *testing.T) {
	dev := newMemDev(testFlashSize)
	img := defaultImage()
	copy(dev.data[testOTA0Off:], img.data)
	p := Partition{Label: "ota_0", Offset: testOTA0Off, Size: testAppPartSize, Slot: 0}

	d, err := ReadAppDesc(dev, p)
	if err != nil {
		t.Fatalf("ReadAppDesc: %v", err)
	}
	if d.Version != "1.0.0" {
		t.Fatalf("version = %q", d.Version)
	}
	chip, spiMode, ok, err := readImageHeader(dev, p)
	if err != nil || !ok || chip != 5 || spiMode != 2 {
		t.Fatalf("readImageHeader = %#x, %d, %v, %v", chip, spiMode, ok, err)
	}
	info, err := ValidatePartition(dev, p)
	if err != nil {
		t.Fatalf("ValidatePartition: %v", err)
	}
	if info.Length != uint32(len(img.data)) {
		t.Fatalf("length = %d, want %d", info.Length, len(img.data))
	}
	if _, err := ValidatePartition(nil, p); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev err = %v", err)
	}
	if _, err := ValidatePartition(dev, Partition{Offset: testOTA0Off}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("zero size err = %v", err)
	}

	// Blank partition: no descriptor and no header magic.
	blank := Partition{Label: "ota_1", Offset: testOTA1Off, Size: testAppPartSize, Slot: 1}
	if _, err := ReadAppDesc(dev, blank); !errors.Is(err, ErrBadImage) {
		t.Fatalf("blank desc err = %v", err)
	}
	if d, ok, err := readAppDesc(dev, blank); ok || err != nil || d.Version != "" {
		t.Fatalf("readAppDesc(blank) = %+v, %v, %v", d, ok, err)
	}
	if _, _, ok, err := readImageHeader(dev, blank); ok || err != nil {
		t.Fatalf("blank header = %v, %v", ok, err)
	}
	if _, err := ValidatePartition(dev, blank); !errors.Is(err, ErrBadImage) {
		t.Fatalf("ValidatePartition(blank) err = %v", err)
	}

	// I/O errors.
	dev.failReadOff = testOTA0Off + imageHeaderSize + segmentHeaderSize
	if _, err := ReadAppDesc(dev, p); err == nil {
		t.Fatal("expected desc read error")
	}
	if _, _, err := readAppDesc(dev, p); err == nil {
		t.Fatal("expected readAppDesc error")
	}
	if _, _, err := readAppDesc(nil, p); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev readAppDesc err = %v", err)
	}
	dev.failReadOff = testOTA0Off
	if _, _, _, err := readImageHeader(dev, p); err == nil {
		t.Fatal("expected header read error")
	}
	if _, _, _, err := readImageHeader(nil, p); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil dev header err = %v", err)
	}
	// A partition too small for the fixed-offset reads is rejected before
	// any flash access: the header needs 24 bytes, the descriptor read ends
	// at 24+8+256.
	dev.failReadOff = ^uint32(0)
	small := Partition{Label: "ota_0", Offset: testOTA0Off, Size: imageHeaderSize - 1, Slot: 0}
	if _, _, _, err := readImageHeader(dev, small); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("small partition header err = %v", err)
	}
	small.Size = imageHeaderSize
	if _, _, _, err := readImageHeader(dev, small); err != nil {
		t.Fatalf("24-byte partition header err = %v", err)
	}
	if _, _, err := readAppDesc(dev, small); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("small partition desc err = %v", err)
	}
	if _, _, err := readAppDesc(dev, Partition{Offset: 0xFFFFFF00, Size: 0x1000}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("overflow partition desc err = %v", err)
	}
	if _, _, _, err := readImageHeader(dev, Partition{Offset: 0xFFFFFFF0, Size: 0x100}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("overflow partition header err = %v", err)
	}
	dev.failReadOff = testOTA0Off
	if _, err := ValidatePartition(dev, p); err == nil {
		t.Fatal("expected validate read error")
	}
}
