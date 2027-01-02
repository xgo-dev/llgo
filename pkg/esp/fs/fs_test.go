//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package fs

import (
	"errors"
	"strings"
	"testing"
)

// memDev is an in-memory NOR flash: writes can only clear bits, erases set
// a sector back to 0xFF, and a scripted call index can fail to exercise
// every error path (with optional partial writes/erases to simulate a torn
// flash operation).
var errFakeIO = errors.New("fake flash io error")

type memDev struct {
	data     []byte
	secSize  uint32
	calls    int
	failAt   int  // 0-based device call index that fails; -1 disables
	failKind byte // 0 any, 'r' read, 'w' write, 'e' erase
	partial  bool
	reads    int
	writes   int
	erases   int
}

func newMemDev(size, secSize uint32) *memDev {
	d := &memDev{data: make([]byte, size), secSize: secSize, failAt: -1}
	for i := range d.data {
		d.data[i] = 0xFF
	}
	return d
}

func (d *memDev) shouldFail(kind byte) bool {
	idx := d.calls
	d.calls++
	return d.failAt == idx && (d.failKind == 0 || d.failKind == kind)
}

func (d *memDev) Read(offset uint32, dst []byte) error {
	d.reads++
	if d.shouldFail('r') {
		return errFakeIO
	}
	if uint64(offset)+uint64(len(dst)) > uint64(len(d.data)) {
		return errFakeIO
	}
	copy(dst, d.data[offset:offset+uint32(len(dst))])
	return nil
}

func (d *memDev) Write(offset uint32, src []byte) error {
	d.writes++
	if d.shouldFail('w') {
		if d.partial && len(src) > 1 {
			n := len(src) / 2
			if uint64(offset)+uint64(n) <= uint64(len(d.data)) {
				for i := 0; i < n; i++ {
					d.data[offset+uint32(i)] &= src[i]
				}
			}
		}
		return errFakeIO
	}
	if uint64(offset)+uint64(len(src)) > uint64(len(d.data)) {
		return errFakeIO
	}
	for i, b := range src {
		d.data[offset+uint32(i)] &= b
	}
	return nil
}

func (d *memDev) EraseSector(sector uint32) error {
	d.erases++
	if d.shouldFail('e') {
		if d.partial {
			start := uint64(sector) * uint64(d.secSize)
			if start < uint64(len(d.data)) {
				end := start + uint64(d.secSize)/2
				if end > uint64(len(d.data)) {
					end = uint64(len(d.data))
				}
				for i := start; i < end; i++ {
					d.data[i] = 0xFF
				}
			}
		}
		return errFakeIO
	}
	start := uint64(sector) * uint64(d.secSize)
	end := start + uint64(d.secSize)
	if end > uint64(len(d.data)) {
		return errFakeIO
	}
	for i := start; i < end; i++ {
		d.data[i] = 0xFF
	}
	return nil
}

func (d *memDev) SectorSize() uint32 { return d.secSize }

func (d *memDev) clone() *memDev {
	cp := make([]byte, len(d.data))
	copy(cp, d.data)
	return &memDev{data: cp, secSize: d.secSize, failAt: -1}
}

const testSec = 4096

func newTestFS(t *testing.T, sectors uint32) (*memDev, *FS) {
	t.Helper()
	d := newMemDev(sectors*testSec, testSec)
	if err := Format(d, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs, err := Mount(d, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	return d, fs
}

func remount(t *testing.T, d *memDev, sectors uint32) *FS {
	t.Helper()
	fs, err := Mount(d, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("remount: %v", err)
	}
	return fs
}

func writeRawSector(d *memDev, sector uint32, buf []byte) {
	off := int(sector) * int(d.secSize)
	for i := 0; i < int(d.secSize); i++ {
		d.data[off+i] = 0xFF
	}
	copy(d.data[off:], buf)
}

func rawMeta(t *testing.T, sectors uint32, rec *metaRecord) []byte {
	t.Helper()
	dummy := newFS(newMemDev(sectors*testSec, testSec), 0, testSec, sectors)
	n, err := dummy.encodeMeta(rec)
	if err != nil {
		t.Fatalf("encodeMeta: %v", err)
	}
	out := make([]byte, testSec)
	for i := range out {
		out[i] = 0xFF
	}
	copy(out, dummy.scratch[:n])
	return out
}

func rawData(payload []byte) []byte {
	buf := make([]byte, testSec)
	for i := range buf {
		buf[i] = 0xFF
	}
	putLe32(buf[0:4], dataMagic)
	putLe16(buf[4:6], uint16(len(payload)))
	putLe16(buf[6:8], 0)
	c := crc32Update(0xFFFFFFFF, buf[0:8])
	c = crc32Update(c, payload)
	putLe32(buf[8:12], ^c)
	copy(buf[dataHeaderSize:], payload)
	return buf
}

func TestFormatAndMount(t *testing.T) {
	if DefaultDevice() != nil {
		t.Error("DefaultDevice() on host = non-nil, want nil")
	}
	d := newMemDev(64*testSec, testSec)

	// Unformatted flash reports the dedicated sentinel.
	if _, err := Mount(d, 0, 16*testSec); !errors.Is(err, ErrNotFormatted) {
		t.Fatalf("Mount(unformatted) = %v, want ErrNotFormatted", err)
	}

	// Argument validation.
	if err := Format(nil, 0, 16*testSec); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(nil) = %v, want ErrInvalidArg", err)
	}
	if err := Format(d, 100, 16*testSec); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(unaligned offset) = %v, want ErrInvalidArg", err)
	}
	if err := Format(d, 0, 100); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(unaligned size) = %v, want ErrInvalidArg", err)
	}
	if err := Format(d, 0, testSec); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(too small) = %v, want ErrInvalidArg", err)
	}
	if err := Format(d, 0xFFFFF000, 0x2000); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(overflow) = %v, want ErrInvalidArg", err)
	}
	if err := Format(newMemDev(64*testSec, 16), 0, 16*16); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(tiny sector) = %v, want ErrInvalidArg", err)
	}
	if err := Format(newMemDev(64*testSec, 70000), 0, 16*70000); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Format(huge sector) = %v, want ErrInvalidArg", err)
	}
	if _, err := Mount(nil, 0, 16*testSec); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Mount(nil) = %v, want ErrInvalidArg", err)
	}

	// Every erase and the superblock write can fail.
	const sectors = 8
	for skip := 0; skip <= int(sectors); skip++ {
		fd := newMemDev(32*testSec, testSec)
		fd.failAt = skip
		if err := Format(fd, 0, sectors*testSec); err == nil {
			t.Errorf("Format with failAt=%d succeeded, want error", skip)
		} else if !errors.Is(err, errFakeIO) {
			t.Errorf("Format with failAt=%d = %v, want wrapped io error", skip, err)
		}
	}
	fd := newMemDev(32*testSec, testSec)
	fd.failAt = sectors + 1
	if err := Format(fd, 0, sectors*testSec); err != nil {
		t.Errorf("Format with failAt past end = %v, want nil", err)
	}

	if err := Format(d, 0, 16*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs, err := Mount(d, 0, 16*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if entries, err := fs.ReadDir("/"); err != nil || len(entries) != 0 {
		t.Fatalf("ReadDir(/) = %v, %v; want empty", entries, err)
	}
	info, err := fs.Stat("/")
	if err != nil || !info.IsDir || info.Name != "/" || info.Size != 0 {
		t.Fatalf("Stat(/) = %+v, %v", info, err)
	}

	// Superblock corruption variants.
	for _, tc := range []struct {
		name string
		mut  func(b []byte)
		want error
	}{
		{"magic", func(b []byte) { b[0] ^= 0xFF }, ErrNotFormatted},
		{"version", func(b []byte) { b[4]++ }, ErrCorrupt},
		{"reserved", func(b []byte) { b[6] = 1 }, ErrCorrupt},
		{"secsize", func(b []byte) { b[8]++ }, ErrCorrupt},
		{"size", func(b []byte) { b[12]++ }, ErrCorrupt},
		{"crc", func(b []byte) { b[16]++ }, ErrCorrupt},
	} {
		cd := d.clone()
		tc.mut(cd.data)
		if _, err := Mount(cd, 0, 16*testSec); !errors.Is(err, tc.want) {
			t.Errorf("Mount(superblock %s corrupted) = %v, want %v", tc.name, err, tc.want)
		}
	}

	// Mount fails cleanly on device read errors at any read call.
	formatted := d.clone()
	totalCalls := int(1 + 15) // superblock + one header read per data sector
	for skip := 0; skip < totalCalls; skip++ {
		rd := formatted.clone()
		rd.failAt = skip
		if _, err := Mount(rd, 0, 16*testSec); err == nil {
			t.Errorf("Mount with read failAt=%d succeeded, want error", skip)
		}
	}
	rd := formatted.clone()
	rd.failAt = totalCalls
	if _, err := Mount(rd, 0, 16*testSec); err != nil {
		t.Errorf("Mount with read failAt past end = %v, want nil", err)
	}
}

func putPartEntry(d *memDev, idx int, ptype, subtype uint8, offset, size uint32, label string) {
	off := uint32(0x8000) + uint32(idx)*32
	var e [32]byte
	e[0] = 0xAA
	e[1] = 0x50
	e[2] = ptype
	e[3] = subtype
	putLe32(e[4:8], offset)
	putLe32(e[8:12], size)
	copy(e[12:28], label)
	putLe32(e[28:32], 0)
	copy(d.data[off:off+32], e[:])
}

func TestPartitionLookup(t *testing.T) {
	const total = 0x80000
	d := newMemDev(total, testSec)
	putPartEntry(d, 0, 1, 0x02, 0x9000, 0x6000, "nvs")
	putPartEntry(d, 1, 1, 0x83, 0x40000, 0x10000, "storage")

	if err := FormatPartition(d, "storage"); err != nil {
		t.Fatalf("FormatPartition: %v", err)
	}
	fs, err := MountPartition(d, "storage")
	if err != nil {
		t.Fatalf("MountPartition: %v", err)
	}
	f, err := fs.Open("/x", O_WRONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := f.Write([]byte("partition data")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	fs2, err := MountPartition(d, "storage")
	if err != nil {
		t.Fatalf("MountPartition remount: %v", err)
	}
	got, err := readAllPath(fs2, "/x")
	if err != nil || string(got) != "partition data" {
		t.Fatalf("read back = %q, %v; want partition data", got, err)
	}

	if _, err := MountPartition(d, "missing"); !errors.Is(err, ErrPartitionNotFound) {
		t.Errorf("MountPartition(missing) = %v, want ErrPartitionNotFound", err)
	}
	if err := FormatPartition(d, "missing"); !errors.Is(err, ErrPartitionNotFound) {
		t.Errorf("FormatPartition(missing) = %v, want ErrPartitionNotFound", err)
	}
	if _, err := MountPartition(d, ""); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("MountPartition(empty label) = %v, want ErrInvalidArg", err)
	}
	if _, err := MountPartition(nil, "storage"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("MountPartition(nil dev) = %v, want ErrInvalidArg", err)
	}
	if err := FormatPartition(nil, "storage"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("FormatPartition(nil dev) = %v, want ErrInvalidArg", err)
	}

	// Partition table read failure is wrapped, not reported as "missing".
	rd := newMemDev(total, testSec)
	putPartEntry(rd, 0, 1, 0x83, 0x40000, 0x10000, "storage")
	rd.failAt = 0
	if _, err := MountPartition(rd, "storage"); err == nil || errors.Is(err, ErrPartitionNotFound) {
		t.Errorf("MountPartition(read failure) = %v, want wrapped io error", err)
	}

	// A partition whose offset is not sector aligned is rejected.
	ud := newMemDev(total, testSec)
	putPartEntry(ud, 0, 1, 0x83, 0x40010, 0x10000, "storage")
	if _, err := MountPartition(ud, "storage"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("MountPartition(unaligned) = %v, want ErrInvalidArg", err)
	}
}

func TestPathHelpers(t *testing.T) {
	valid := []string{"/", "/a", "/a/b", "/a-b_c.d", "/x/y/z"}
	for _, p := range valid {
		if err := validatePath(p); err != nil {
			t.Errorf("validatePath(%q) = %v, want nil", p, err)
		}
	}
	invalid := []string{"", "a", "a/b", "/a/", "//a", "/a//b", "/a/./b", "/a/../b", "/.", "/..", "/a\x00b", "/" + strings.Repeat("x", MaxPathLen)}
	for _, p := range invalid {
		if err := validatePath(p); !errors.Is(err, ErrInvalidArg) {
			t.Errorf("validatePath(%q) = %v, want ErrInvalidArg", p, err)
		}
	}

	if parent, base, ok := parentPath("/a/b"); !ok || parent != "/a" || base != "b" {
		t.Errorf("parentPath(/a/b) = %q, %q, %v", parent, base, ok)
	}
	if parent, base, ok := parentPath("/a"); !ok || parent != "/" || base != "a" {
		t.Errorf("parentPath(/a) = %q, %q, %v", parent, base, ok)
	}
	for _, p := range []string{"/", "", "a/b"} {
		if _, _, ok := parentPath(p); ok {
			t.Errorf("parentPath(%q) ok = true, want false", p)
		}
	}

	if base, ok := childOf("/", "/a"); !ok || base != "a" {
		t.Errorf("childOf(/, /a) = %q, %v", base, ok)
	}
	if _, ok := childOf("/", "/a/b"); ok {
		t.Error("childOf(/, /a/b) ok = true, want false")
	}
	if _, ok := childOf("/", "x"); ok {
		t.Error("childOf(/, x) ok = true, want false")
	}
	if base, ok := childOf("/d", "/d/e"); !ok || base != "e" {
		t.Errorf("childOf(/d, /d/e) = %q, %v", base, ok)
	}
	for _, p := range []string{"/d", "/d/e/f", "/x/e", "/dd/e"} {
		if _, ok := childOf("/d", p); ok {
			t.Errorf("childOf(/d, %q) ok = true, want false", p)
		}
	}

	if !underDir("/a", "/a/b") || !underDir("/a", "/a/b/c") {
		t.Error("underDir missed a descendant")
	}
	if underDir("/a", "/a") || underDir("/a", "/ab") || underDir("/a", "/b/c") {
		t.Error("underDir accepted a non-descendant")
	}
	if !underDir("/", "/a") || underDir("/", "/") {
		t.Error("underDir root branch wrong")
	}
}

func TestParseMetaRejectsBadRecords(t *testing.T) {
	const sectors = 16
	good := rawMeta(t, sectors, &metaRecord{
		seq: 5, op: opSetFile, path: "/f", size: 3, chunks: []uint32{3},
	})
	if rec, ok := parseMeta(good, 1, testSec, sectors); !ok || rec.path != "/f" || rec.size != 3 || len(rec.chunks) != 1 {
		t.Fatalf("parseMeta(good file) = %+v, %v", rec, ok)
	}
	goodDir := rawMeta(t, sectors, &metaRecord{seq: 6, op: opSetDir, path: "/d"})
	if rec, ok := parseMeta(goodDir, 1, testSec, sectors); !ok || !rec.dir {
		t.Fatalf("parseMeta(good dir) = %+v, %v", rec, ok)
	}
	goodRename := rawMeta(t, sectors, &metaRecord{
		seq: 7, op: opRename, path: "/a", newPath: "/b", size: 2, chunks: []uint32{4},
	})
	if rec, ok := parseMeta(goodRename, 1, testSec, sectors); !ok || rec.newPath != "/b" || rec.size != 2 {
		t.Fatalf("parseMeta(good rename file) = %+v, %v", rec, ok)
	}
	goodRenameDir := rawMeta(t, sectors, &metaRecord{
		seq: 8, op: opRename, path: "/d", newPath: "/e", dir: true,
	})
	if rec, ok := parseMeta(goodRenameDir, 1, testSec, sectors); !ok || !rec.dir {
		t.Fatalf("parseMeta(good rename dir) = %+v, %v", rec, ok)
	}

	// Structural rejections before CRC validation.
	if _, ok := parseMeta(make([]byte, 4), 1, testSec, sectors); ok {
		t.Error("short buffer accepted")
	}
	badMagic := append([]byte(nil), good...)
	badMagic[0] ^= 0xFF
	if _, ok := parseMeta(badMagic, 1, testSec, sectors); ok {
		t.Error("bad magic accepted")
	}
	badReserved := append([]byte(nil), good...)
	badReserved[11] = 1
	if _, ok := parseMeta(badReserved, 1, testSec, sectors); ok {
		t.Error("nonzero reserved byte accepted")
	}
	badLen := append([]byte(nil), good...)
	putLe16(badLen[8:10], 65535)
	if _, ok := parseMeta(badLen, 1, testSec, sectors); ok {
		t.Error("oversized payload length accepted")
	}
	badCRC := append([]byte(nil), good...)
	badCRC[12] ^= 1
	if _, ok := parseMeta(badCRC, 1, testSec, sectors); ok {
		t.Error("bad CRC accepted")
	}

	// Well-formed CRC but bad payloads. buildPayload wraps payload with a
	// valid header/CRC for the given op.
	buildPayload := func(op uint8, payload []byte) []byte {
		buf := make([]byte, testSec)
		for i := range buf {
			buf[i] = 0xFF
		}
		putLe32(buf[0:4], metaMagic)
		putLe32(buf[4:8], 9)
		putLe16(buf[8:10], uint16(len(payload)))
		buf[10] = op
		c := crc32Update(0xFFFFFFFF, buf[0:12])
		c = crc32Update(c, payload)
		putLe32(buf[12:16], ^c)
		copy(buf[metaHeaderSize:], payload)
		return buf
	}
	pathPayload := func(path string) []byte {
		b := make([]byte, 0, 2+len(path))
		b = append(b, byte(len(path)), byte(len(path)>>8))
		b = append(b, path...)
		return b
	}

	cases := []struct {
		name string
		op   uint8
		buf  []byte
	}{
		{"bad op", 99, buildPayload(99, pathPayload("/a"))},
		{"empty path", opSetFile, buildPayload(opSetFile, []byte{0, 0})},
		{"short path len", opSetFile, buildPayload(opSetFile, []byte{2, 0, 'a'})},
		{"root path", opSetFile, buildPayload(opSetFile, pathPayload("/"))},
		{"rename to root", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/")...)
			b = append(b, 2) // dir kind
			return buildPayload(opRename, b)
		}()},
		{"file max size zero chunks", opSetFile, func() []byte {
			b := append(pathPayload("/f"), 0xFF, 0xFF, 0xFF, 0xFF)
			b = append(b, 0, 0)
			return buildPayload(opSetFile, b)
		}()},
		{"invalid path", opSetFile, buildPayload(opSetFile, pathPayload("rel"))},
		{"long path", opSetDir, buildPayload(opSetDir, pathPayload("/"+strings.Repeat("a", MaxPathLen)))},
		{"dir trailing bytes", opSetDir, buildPayload(opSetDir, append(pathPayload("/d"), 0))},
		{"file missing size", opSetFile, buildPayload(opSetFile, pathPayload("/f"))},
		{"file chunk count mismatch", opSetFile, func() []byte {
			b := append(pathPayload("/f"), 3, 0, 0, 0) // size 3
			b = append(b, 2, 0)                        // 2 chunks, want 1
			b = append(b, 3, 0, 0, 0, 4, 0, 0, 0)
			return buildPayload(opSetFile, b)
		}()},
		{"file chunk out of range", opSetFile, func() []byte {
			b := append(pathPayload("/f"), 3, 0, 0, 0)
			b = append(b, 1, 0)
			b = append(b, byte(sectors), 0, 0, 0)
			return buildPayload(opSetFile, b)
		}()},
		{"file chunks truncated", opSetFile, func() []byte {
			b := append(pathPayload("/f"), 3, 0, 0, 0)
			b = append(b, 1, 0)
			return buildPayload(opSetFile, b)
		}()},
		{"rename missing new path", opRename, buildPayload(opRename, pathPayload("/a"))},
		{"rename same path", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/a")...)
			return buildPayload(opRename, append(b, 2))
		}()},
		{"rename missing kind", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/b")...)
			return buildPayload(opRename, b)
		}()},
		{"rename bad kind", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/b")...)
			return buildPayload(opRename, append(b, 3))
		}()},
		{"rename file truncated", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/b")...)
			b = append(b, 1)
			return buildPayload(opRename, b)
		}()},
		{"rename trailing bytes", opRename, func() []byte {
			b := append(pathPayload("/a"), pathPayload("/b")...)
			b = append(b, 2, 0)
			return buildPayload(opRename, b)
		}()},
	}
	for _, tc := range cases {
		if _, ok := parseMeta(tc.buf, 1, testSec, sectors); ok {
			t.Errorf("parseMeta(%s) accepted, want reject", tc.name)
		}
	}
}

func TestEncodeMetaLimits(t *testing.T) {
	d := newMemDev(16*testSec, testSec)
	fs := newFS(d, 0, testSec, 16)

	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: 99}); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("encodeMeta(bad op) = %v, want ErrInvalidArg", err)
	}
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opSetDir, path: "/" + strings.Repeat("x", MaxPathLen)}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("encodeMeta(long path) = %v, want ErrTooLarge", err)
	}
	huge := make([]uint32, 2000)
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opSetFile, path: "/f", chunks: huge}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("encodeMeta(huge file) = %v, want ErrTooLarge", err)
	}
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opRename, path: "/a", newPath: "/" + strings.Repeat("x", MaxPathLen)}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("encodeMeta(long rename target) = %v, want ErrTooLarge", err)
	}
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opRename, path: "/a", newPath: "/b", chunks: huge}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("encodeMeta(huge rename file) = %v, want ErrTooLarge", err)
	}
	// A file whose chunks do not fit the sector is refused.
	maxChunks := (testSec - metaHeaderSize - (2 + 2 + 4 + 2)) / 4
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opSetFile, path: "/f", chunks: make([]uint32, maxChunks)}); err != nil {
		t.Errorf("encodeMeta(max chunks) = %v, want nil", err)
	}
	if _, err := fs.encodeMeta(&metaRecord{seq: 1, op: opSetFile, path: "/f", chunks: make([]uint32, maxChunks+1)}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("encodeMeta(max+1 chunks) = %v, want ErrTooLarge", err)
	}
}

func TestMountIgnoresCorruptMetaAndCleansStale(t *testing.T) {
	const sectors = 12
	d := newMemDev(sectors*testSec, testSec)
	if err := Format(d, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	// Sector 1: valid set /a (seq 1), sector 2: valid set /a (seq 2),
	// sector 3: meta magic with garbage (invalid), sector 4: valid dir /d.
	writeRawSector(d, 1, rawMeta(t, sectors, &metaRecord{seq: 1, op: opSetFile, path: "/a", size: 2, chunks: []uint32{5}}))
	writeRawSector(d, 2, rawMeta(t, sectors, &metaRecord{seq: 2, op: opSetFile, path: "/a", size: 3, chunks: []uint32{6}}))
	bad := make([]byte, testSec)
	for i := range bad {
		bad[i] = 0xFF
	}
	putLe32(bad[0:4], metaMagic)
	copy(bad[metaHeaderSize:], []byte("garbage"))
	writeRawSector(d, 3, bad)
	writeRawSector(d, 4, rawMeta(t, sectors, &metaRecord{seq: 3, op: opSetDir, path: "/d"}))
	writeRawSector(d, 6, rawData([]byte("new")))

	// Mount replays seq 1 then seq 2 for /a (latest wins), ignores the
	// corrupt record in sector 3, and erases the stale seq-1 record.
	fsProbe, err := Mount(d.clone(), 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if info, err := fsProbe.Stat("/a"); err != nil || info.Size != 3 {
		t.Fatalf("Stat(/a) = %+v, %v; want size 3", info, err)
	}
	if _, err := fsProbe.Stat("/d"); err != nil {
		t.Fatalf("Stat(/d) = %v, want nil", err)
	}

	// Find the cleanup erase call index, then make Mount fail on it.
	failIdx := -1
	for idx := 0; idx < 60; idx++ {
		trial := d.clone()
		trial.failKind = 'e'
		trial.failAt = idx
		if _, err := Mount(trial, 0, sectors*testSec); err != nil && errors.Is(err, errFakeIO) {
			failIdx = idx
			break
		}
	}
	if failIdx < 0 {
		t.Fatal("did not find the cleanup erase call")
	}
	cd := d.clone()
	cd.failKind = 'e'
	cd.failAt = failIdx
	if _, err := Mount(cd, 0, sectors*testSec); err == nil {
		t.Fatal("Mount with cleanup erase failure succeeded, want error")
	}
	// Retry after the failed erase: the stale record is still intact and
	// cleanup succeeds, yielding the same state.
	cd.failAt = -1
	fsRetry, err := Mount(cd, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("retry Mount: %v", err)
	}
	if info, err := fsRetry.Stat("/a"); err != nil || info.Size != 3 {
		t.Fatalf("retry Stat(/a) = %+v, %v", info, err)
	}
	// The stale sector 1 is now erased on flash.
	for i := 0; i < 16; i++ {
		if cd.data[1*testSec+i] != 0xFF {
			t.Fatalf("stale record sector 1 not erased at byte %d", i)
		}
	}
}

func TestParseMetaReservedSeq(t *testing.T) {
	sectors := uint32(8)
	for _, seq := range []uint32{0, 0xFFFFFFFF} {
		d := newMemDev(32*testSec, testSec)
		if err := Format(d, 0, 8*testSec); err != nil {
			t.Fatal(err)
		}
		rec := &metaRecord{seq: seq, op: opSetDir, path: "/r"}
		writeRawSector(d, 2, rawMeta(t, sectors, rec))
		fs, err := Mount(d, 0, 8*testSec)
		if err != nil {
			t.Fatalf("Mount(seq=%#x): %v", seq, err)
		}
		if _, err := fs.Stat("/r"); !errors.Is(err, ErrNotExist) {
			t.Fatalf("seq=%#x record accepted: %v", seq, err)
		}
		if fs.nextSeq != 1 {
			t.Fatalf("seq=%#x nextSeq = %d, want 1", seq, fs.nextSeq)
		}
	}
}

func TestSeqWrapRenumbers(t *testing.T) {
	d := newMemDev(32*testSec, testSec)
	if err := Format(d, 0, 16*testSec); err != nil {
		t.Fatal(err)
	}
	fs, err := Mount(d, 0, 16*testSec)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fs.Open("/a", O_RDWR|O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Mkdir("/d"); err != nil {
		t.Fatal(err)
	}

	// Drive the sequence to the reserved value: the next metadata write
	// (Mkdir /e gets 0xFFFFFFFE) leaves nextSeq at 0xFFFFFFFF, and the
	// write after that must renumber instead of wrapping to 1.
	fs.nextSeq = 0xFFFFFFFE
	if err := fs.Mkdir("/e"); err != nil {
		t.Fatal(err)
	}
	if fs.nextSeq != 0xFFFFFFFF {
		t.Fatalf("nextSeq = %#x, want 0xFFFFFFFF", fs.nextSeq)
	}
	if err := fs.Mkdir("/f"); err != nil {
		t.Fatalf("write at the reserved seq: %v", err)
	}
	// After renumbering every live record has a small sequence.
	for _, rec := range fs.recs {
		if rec.seq >= 0xFFFFFFFF {
			t.Fatalf("record %q still has seq %#x", rec.path, rec.seq)
		}
	}
	if fs.nextSeq > 16 {
		t.Fatalf("nextSeq after renumber = %d", fs.nextSeq)
	}

	// The old high-sequence copies must be gone: a remount replays the
	// renumbered records and sees the same tree and contents.
	fs2, err := Mount(d, 0, 16*testSec)
	if err != nil {
		t.Fatalf("remount: %v", err)
	}
	for _, p := range []string{"/a", "/d", "/e", "/f"} {
		if _, err := fs2.Stat(p); err != nil {
			t.Fatalf("after remount Stat(%q): %v", p, err)
		}
	}
	rf, err := fs2.Open("/a", O_RDONLY)
	if err != nil {
		t.Fatalf("after remount Open(/a): %v", err)
	}
	rbuf := make([]byte, 8)
	rn, err := rf.Read(rbuf)
	rf.Close()
	if err != nil || string(rbuf[:rn]) != "hello" {
		t.Fatalf("after remount /a = %q, %v", rbuf[:rn], err)
	}

	// A failed renumber leaves the sequence at the reserved value and the
	// tree intact; retrying after the I/O error succeeds.
	fs2.nextSeq = 0xFFFFFFFF
	d.failAt = d.calls
	if err := fs2.Mkdir("/g"); err == nil {
		t.Fatal("expected renumber write failure")
	}
	if fs2.nextSeq != 0xFFFFFFFF {
		t.Fatalf("nextSeq after failed renumber = %#x", fs2.nextSeq)
	}
	if _, err := fs2.Stat("/g"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("/g exists after failed write: %v", err)
	}
	d.failAt = -1
	if err := fs2.Mkdir("/g"); err != nil {
		t.Fatalf("retry after failed renumber: %v", err)
	}
	fs3, err := Mount(d, 0, 16*testSec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs3.Stat("/g"); err != nil {
		t.Fatalf("after retry remount: %v", err)
	}
}
