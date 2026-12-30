package ota

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// memDev is an in-memory NOR flash with the ESP flash device contract:
// erase sets a sector to 0xFF and writes can only clear bits.
type memDev struct {
	data       []byte
	sectorSize uint32
	eraseCount int
	writeCount int
	// Failures injected by tests; the offset/sector fields use sentinel
	// values that never match a real access unless set.
	failReadOff  uint32
	failWriteOff uint32
	failEraseSec int64
	afterWrite   func(d *memDev, off uint32, n int)
}

func newMemDev(size int) *memDev {
	return &memDev{
		data:         bytes.Repeat([]byte{0xFF}, size),
		sectorSize:   SectorSize4096,
		failReadOff:  ^uint32(0),
		failWriteOff: ^uint32(0),
		failEraseSec: -1,
	}
}

const SectorSize4096 = 4096

func (d *memDev) Read(offset uint32, dst []byte) error {
	if offset == d.failReadOff {
		return errors.New("injected read failure")
	}
	if uint64(offset)+uint64(len(dst)) > uint64(len(d.data)) {
		return errors.New("read out of range")
	}
	copy(dst, d.data[offset:offset+uint32(len(dst))])
	return nil
}

func (d *memDev) Write(offset uint32, src []byte) error {
	if offset == d.failWriteOff {
		return errors.New("injected write failure")
	}
	if uint64(offset)+uint64(len(src)) > uint64(len(d.data)) {
		return errors.New("write out of range")
	}
	for i, b := range src {
		d.data[int(offset)+i] &= b
	}
	d.writeCount++
	if d.afterWrite != nil {
		d.afterWrite(d, offset, len(src))
	}
	return nil
}

func (d *memDev) EraseSector(sector uint32) error {
	if int64(sector) == d.failEraseSec {
		return errors.New("injected erase failure")
	}
	off := uint64(sector) * uint64(d.sectorSize)
	if off+uint64(d.sectorSize) > uint64(len(d.data)) {
		return errors.New("erase out of range")
	}
	for i := off; i < off+uint64(d.sectorSize); i++ {
		d.data[i] = 0xFF
	}
	d.eraseCount++
	return nil
}

func (d *memDev) SectorSize() uint32 { return d.sectorSize }

// Test flash geometry: a minimal 512 KiB flash with 64 KiB-aligned app
// partitions and 4 KiB sectors.
const (
	testFlashSize    = 0x80000
	testOTADataOff   = 0x10000
	testOTADataSize  = 0x2000
	testOTA0Off      = 0x20000
	testOTA1Off      = 0x40000
	testFactoryOff   = 0x60000
	testAppPartSize  = 0x20000
	testPartTableOff = 0x8000
)

type ptEntry struct {
	ptype   uint8
	subtype uint8
	offset  uint32
	size    uint32
	label   string
}

func (e ptEntry) encode() [32]byte {
	var b [32]byte
	b[0], b[1] = 0xAA, 0x50
	b[2], b[3] = e.ptype, e.subtype
	putLe32(b[4:8], e.offset)
	putLe32(b[8:12], e.size)
	copy(b[12:28], e.label)
	return b
}

func writePartitionTable(dev *memDev, entries []ptEntry) {
	off := testPartTableOff
	for _, e := range entries {
		ent := e.encode()
		copy(dev.data[off:], ent[:])
		off += 32
	}
}

func otaTableEntries() []ptEntry {
	return []ptEntry{
		{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
		{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
		{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"},
	}
}

func factoryLayoutEntries() []ptEntry {
	return []ptEntry{
		{ptype: 1, subtype: 0, offset: testOTADataOff, size: testOTADataSize, label: "otadata"},
		{ptype: 0, subtype: appSubTypeFactory, offset: testFactoryOff, size: testAppPartSize, label: "factory"},
		{ptype: 0, subtype: appSubTypeOTA0, offset: testOTA0Off, size: testAppPartSize, label: "ota_0"},
		{ptype: 0, subtype: appSubTypeOTA1, offset: testOTA1Off, size: testAppPartSize, label: "ota_1"},
	}
}

func newOTAFlash(entries []ptEntry) *memDev {
	dev := newMemDev(testFlashSize)
	writePartitionTable(dev, entries)
	return dev
}

// otaEntryBytes builds an encoded otadata selection entry with the correct
// CRC for seq.
func otaEntryBytes(seq, state uint32) [otaSelectEntrySize]byte {
	e := otaSelectEntry{otaSeq: seq, otaState: state, crc: otaSelectCRC(seq)}
	return e.encode()
}

func writeOTASector(dev *memDev, idx int, seq, state uint32) {
	b := otaEntryBytes(seq, state)
	copy(dev.data[testOTADataOff+idx*4096:], b[:])
}

// imgSpec describes a synthetic ESP application image for tests.
type imgSpec struct {
	chipID        uint16
	spiMode       byte
	version       string
	mmuPageSize   uint8
	descSPIMode   uint8
	firstSegExtra int // bytes beyond the 256-byte app descriptor
	addRAM        bool
	addFlash      bool
	hashAppended  bool
}

func defaultImgSpec() imgSpec {
	return imgSpec{
		chipID:        5,
		spiMode:       2,
		version:       "1.0.0",
		mmuPageSize:   16,
		descSPIMode:   2,
		firstSegExtra: 1100,
		addRAM:        true,
		addFlash:      true,
		hashAppended:  true,
	}
}

type builtImage struct {
	data        []byte
	segHdrOff   []int // image offset of each segment header
	segDataOff  []int // image offset of each segment data
	checksumOff int
	hashOff     int
}

func buildImage(s imgSpec) *builtImage {
	segs := make([][]byte, 0, 3)
	addrs := make([]uint32, 0, 3)
	page := uint32(1) << s.mmuPageSize
	if s.mmuPageSize == 0 || s.mmuPageSize > 20 {
		page = 0x10000
	}

	first := make([]byte, appDescSize+s.firstSegExtra)
	desc := first[:appDescSize]
	putLe32(desc[0:4], appDescMagic)
	putLe32(desc[4:8], 0)
	copy(desc[16:48], s.version)
	copy(desc[48:80], "llgo-ota-test")
	copy(desc[80:96], "00:00:00")
	copy(desc[96:112], "Jan  1 2025")
	copy(desc[112:144], "llgo-baremetal")
	desc[144] = 0xAB
	desc[176], desc[177] = 0, 0
	desc[178], desc[179] = 0xFF, 0xFF
	desc[180] = s.mmuPageSize
	desc[181] = s.descSPIMode
	for i := appDescSize; i < len(first); i++ {
		first[i] = byte(i * 7)
	}
	segs = append(segs, first)
	// Segment 0 is flash-mapped: its data offset is 0x20 and its load
	// address must agree modulo the MMU page size.
	addrs = append(addrs, 0x3C000000+0x20)

	pos := imageHeaderSize
	addSegment := func(loadAddr uint32, data []byte) {
		pos += segmentHeaderSize + len(data)
		segs = append(segs, data)
		addrs = append(addrs, loadAddr)
	}
	pos += segmentHeaderSize + len(first)
	if s.addRAM {
		addSegment(0x3FC80000, []byte{1, 2, 3, 4, 5, 6, 7, 8})
	}
	if s.addFlash {
		dataOff := uint32(pos + segmentHeaderSize)
		loadAddr := 0x42000000 + dataOff%page
		addSegment(loadAddr, bytes.Repeat([]byte{0x5A}, 16))
	}

	// Layout: header, segments, checksum block, SHA-256.
	total := imageHeaderSize
	for _, d := range segs {
		total += segmentHeaderSize + len(d)
	}
	pad := ((total + 1 + 15) &^ 15) - total
	out := make([]byte, 0, total+pad+imageHashSize)
	var hdr [imageHeaderSize]byte
	hdr[0] = imageHeaderMagic
	hdr[1] = byte(len(segs))
	hdr[2] = s.spiMode
	hdr[3] = 0x1f
	putLe32(hdr[4:8], 0x42000000)
	hdr[8] = 0xEE
	putLe32(hdr[12:16], uint32(s.chipID))
	if s.hashAppended {
		hdr[23] = 1
	}
	out = append(out, hdr[:]...)
	b := &builtImage{}
	for i, d := range segs {
		b.segHdrOff = append(b.segHdrOff, len(out))
		var sh [segmentHeaderSize]byte
		putLe32(sh[0:4], addrs[i])
		putLe32(sh[4:8], uint32(len(d)))
		out = append(out, sh[:]...)
		b.segDataOff = append(b.segDataOff, len(out))
		out = append(out, d...)
	}
	checksum := byte(0xEF)
	for _, d := range segs {
		for _, c := range d {
			checksum ^= c
		}
	}
	b.checksumOff = len(out) + pad - 1
	out = append(out, make([]byte, pad-1)...)
	out = append(out, checksum)
	b.hashOff = len(out)
	sum := sha256.Sum256(out)
	out = append(out, sum[:]...)
	b.data = out
	return b
}

func defaultImage() *builtImage { return buildImage(defaultImgSpec()) }

// buildHTTPResponse serializes a complete HTTP/1.1 response.
func buildHTTPResponse(status string, headers []string, body []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("HTTP/1.1 " + status + "\r\n")
	for _, h := range headers {
		buf.WriteString(h + "\r\n")
	}
	buf.WriteString("\r\n")
	buf.Write(body)
	return buf.Bytes()
}

// fakeConn is a scripted Conn for the HTTP client.
type fakeConn struct {
	data        []byte
	pos         int
	readChunk   int
	readErr     error
	errWithLast bool // return readErr alongside the final data bytes
	writeBuf    []byte
	writeChunk  int
	writeErr    error
	writeZero   bool
	closeErr    error
	closed      bool
	deadlineErr error
	deadlines   []int32
}

func (c *fakeConn) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		if c.readErr != nil {
			return 0, c.readErr
		}
		return 0, esperr.ErrEOF
	}
	n := len(p)
	if c.readChunk > 0 && n > c.readChunk {
		n = c.readChunk
	}
	if rem := len(c.data) - c.pos; n > rem {
		n = rem
	}
	copy(p, c.data[c.pos:c.pos+n])
	c.pos += n
	if c.errWithLast && c.pos == len(c.data) && c.readErr != nil {
		return n, c.readErr
	}
	return n, nil
}

func (c *fakeConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	if c.writeZero {
		return 0, nil
	}
	n := len(p)
	if c.writeChunk > 0 && n > c.writeChunk {
		n = c.writeChunk
	}
	c.writeBuf = append(c.writeBuf, p[:n]...)
	return n, nil
}

func (c *fakeConn) Close() error {
	c.closed = true
	return c.closeErr
}

func (c *fakeConn) SetDeadline(ms int32) error {
	c.deadlines = append(c.deadlines, ms)
	return c.deadlineErr
}

// overrideDial replaces dialConn for one test and restores it afterwards.
func overrideDial(t *testing.T, fn func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error)) {
	t.Helper()
	old := dialConn
	dialConn = fn
	t.Cleanup(func() { dialConn = old })
}

// serveConn returns a dialConn that hands out the given connections in
// order and records each dial.
type dialRecord struct {
	scheme  string
	host    string
	port    int
	timeout int32
	tlsCfg  *TLSConfig
}

func queueDial(t *testing.T, conns ...Conn) *[]dialRecord {
	t.Helper()
	recs := &[]dialRecord{}
	overrideDial(t, func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
		*recs = append(*recs, dialRecord{scheme, host, port, timeoutMs, cfg})
		if len(*recs) > len(conns) {
			return nil, errors.New("unexpected extra dial")
		}
		return conns[len(*recs)-1], nil
	})
	return recs
}

// sliceReader is an in-memory byteReader that reports esperr.ErrEOF at the
// end, matching the pkg/esp transport contract (bytes.Reader reports io.EOF).
type sliceReader struct {
	data []byte
	pos  int
}

func newSliceReader(b []byte) *sliceReader { return &sliceReader{data: b} }

func (r *sliceReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, esperr.ErrEOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
