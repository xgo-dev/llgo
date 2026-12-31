// Package fs is a small copy-on-write filesystem for bare-metal ESP32
// SPI flash partitions.
//
// # Design
//
// The partition is divided into 4 KiB erase sectors. Sector 0 holds a
// superblock that identifies a formatted filesystem. File contents are
// stored in fixed-size data sectors (one chunk per sector), and the
// directory tree plus each file's chunk list lives in self-contained
// metadata records that occupy one sector each.
//
// Every mutation writes new sectors and then publishes them with a single
// metadata-sector write carrying a higher sequence number, so a power loss
// can only leave the old state or the new state on flash - never a mix of
// both. Superseded metadata records and unreferenced data sectors are
// erased lazily: after a commit they are simply free space, and mount
// rebuilds the free set from the live metadata alone. Old records are
// erased in ascending sequence order, which keeps the replay invariant
// ("for every path, only the latest record mentioning it is on flash")
// valid across a crash in the middle of cleanup.
//
// The write path copies the chunks it touches (copy-on-write) instead of
// rewriting a whole file: modifying one byte rewrites one 4 KiB sector.
// Unchanged chunks keep their sectors. Sparse holes are stored as chunk id
// 0 and read back as zeros.
//
// # Usage
//
//	if err := fs.FormatPartition(flash.Default(), "storage"); err != nil { ... }
//	fsys, err := fs.MountPartition(flash.Default(), "storage")
//	f, err := fsys.Open("/hello.txt", fs.O_RDWR|fs.O_CREATE|fs.O_TRUNC)
//	n, err := f.Write([]byte("hello"))
//	err = f.Close()
//	err = fsys.Mkdir("/logs")
//	entries, err := fsys.ReadDir("/")
//	err = fsys.Rename("/hello.txt", "/logs/hello.txt")
//	err = fsys.Remove("/logs/hello.txt")
//
// When no ESP-IDF partition table names a storage partition, Mount and
// Format take an explicit flash offset and size instead (both must be
// multiples of the flash sector size).
//
// # Limits and semantics
//
//   - Sectors are 4 KiB; a file uses one sector per 4084 bytes plus one
//     4 KiB metadata record for the entry, so small files cost at least
//     one data sector and one metadata sector. Directories also cost one
//     metadata record.
//   - Overwrites are copy-on-write: a write that replaces k chunks needs k
//     free data sectors plus one free metadata sector until the commit
//     completes, and the previous chunks are only reclaimed afterwards.
//     A nearly full partition therefore reports ErrNoSpace even when the
//     old version will be dropped; this headroom requirement is inherent
//     to crash-safe updates.
//   - File size is bounded by the number of chunk ids that fit in one
//     metadata sector (about 950 chunks, ~3.9 MiB, minus path bytes).
//     Paths are absolute, slash-separated, at most MaxPathLen bytes, and
//     may not contain empty, "." or ".." components.
//   - Rename supports files and empty directories; renaming a directory
//     with children returns ErrNotEmpty. Rename does not overwrite an
//     existing destination (ErrExist).
//   - All operations are serialized by one mutex on the FS. File offsets
//     are not internally synchronized, matching os.File: use a File from
//     one goroutine at a time. Operations are synchronous; there is no
//     background wear-leveling task. Allocation rotates through free
//     sectors to spread writes, and every mutation rewrites only the
//     sectors it changes.
//   - Reads verify the CRC of every data sector and metadata record they
//     touch and report ErrCorrupt on mismatch. Mount ignores invalid
//     records, which is how torn writes and half-erased records are
//     discarded.
package fs

import (
	"sync"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// Device is the raw NOR flash interface the filesystem needs. It matches
// pkg/esp/internal/flash.Device so flash.Default() and flash partitions
// can be used directly. Read and Write addresses are absolute flash byte
// offsets; EraseSector takes an absolute sector index.
type Device = flash.Device

// DefaultDevice returns the chip's internal SPI flash device. It is nil on
// host builds and on targets without a flash backend, which lets callers
// report an honest "no flash" error instead of dereferencing nil.
func DefaultDevice() Device { return flash.Default() }

// On-flash format constants.
const (
	// superMagic and the record magics are ASCII in little-endian order
	// ("FSB1", "MET1", "DAT1") so a flash dump is easy to read.
	superMagic uint32 = 0x31425346
	metaMagic  uint32 = 0x3154454D
	dataMagic  uint32 = 0x31544144

	formatVersion uint16 = 1

	superHeaderSize = 16
	superSize       = 20

	metaHeaderSize = 16
	dataHeaderSize = 12

	// Record operations. Remove has no record: erasing the live metadata
	// sector is itself the commit point (a partially erased record fails
	// its CRC and is ignored on mount, which is exactly "removed").
	opSetFile uint8 = 1
	opSetDir  uint8 = 2
	opRename  uint8 = 3
)

// MaxPathLen is the longest accepted absolute path in bytes.
const MaxPathLen = 255

// MinSectors is the smallest usable partition: the superblock plus one
// sector for metadata or file data.
const MinSectors = 2

// Sentinel errors. They are text-first *esperr.Error values (no invented
// numeric codes) and are matched with errors.Is; device I/O failures are
// wrapped around the flash package's own errors.
var (
	ErrNotFormatted      = esperr.New("esp/fs: partition not formatted")
	ErrCorrupt           = esperr.New("esp/fs: corrupt data")
	ErrInvalidArg        = esperr.New("esp/fs: invalid argument")
	ErrNotExist          = esperr.New("esp/fs: file does not exist")
	ErrExist             = esperr.New("esp/fs: file already exists")
	ErrIsDir             = esperr.New("esp/fs: is a directory")
	ErrNotDir            = esperr.New("esp/fs: not a directory")
	ErrNotEmpty          = esperr.New("esp/fs: directory not empty")
	ErrNoSpace           = esperr.New("esp/fs: no space left")
	ErrTooLarge          = esperr.New("esp/fs: metadata too large")
	ErrClosed            = esperr.New("esp/fs: file closed")
	ErrNotReadable       = esperr.New("esp/fs: file not open for reading")
	ErrNotWritable       = esperr.New("esp/fs: file not open for writing")
	ErrPartitionNotFound = esperr.New("esp/fs: partition not found")
)

// Little-endian helpers kept local for the same reason as the flash and
// nvs packages: encoding/binary pulls reflect into a bare-metal image.
func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }
func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
func putLe16(b []byte, v uint16) { b[0] = byte(v); b[1] = byte(v >> 8) }
func putLe32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

// crc32Update folds data into a running IEEE CRC-32 (the same polynomial
// and bit order as the NVS package uses).
func crc32Update(crc uint32, data []byte) uint32 {
	c := ^crc
	for _, b := range data {
		c ^= uint32(b)
		for i := 0; i < 8; i++ {
			if c&1 != 0 {
				c = (c >> 1) ^ 0xEDB88320
			} else {
				c >>= 1
			}
		}
	}
	return ^c
}

// node is the in-memory state of one directory or file. meta is the
// sector holding the metadata record that currently defines the entry;
// chunks holds one sector id per 4 KiB chunk (0 = sparse hole).
type node struct {
	path    string
	dir     bool
	size    uint32
	chunks  []uint32
	meta    uint32
	removed bool
}

// metaRecord is the decoded form of one metadata sector.
type metaRecord struct {
	seq     uint32
	sector  uint32
	op      uint8
	path    string
	newPath string
	dir     bool
	size    uint32
	chunks  []uint32
}

// FS is a mounted filesystem. Create one with Mount, MountPartition or
// Format.
type FS struct {
	mu       sync.Mutex
	dev      Device
	base     uint32 // absolute flash byte offset of the partition
	secSize  uint32
	sectors  uint32 // partition length in sectors, including the superblock
	chunkCap uint32 // payload bytes per data sector
	used     []bool // per-sector allocation bitmap
	hint     uint32 // allocation rotation cursor
	nextSeq  uint32
	nodes    map[string]*node
	recs     []*metaRecord // live metadata records, one per present path
	scratch  []byte        // one-sector I/O buffer, guarded by mu
}

// checkArgs validates a partition range and returns its sector geometry.
func checkArgs(dev Device, offset, size uint32) (secSize, sectors uint32, err error) {
	if dev == nil {
		return 0, 0, ErrInvalidArg
	}
	ss := dev.SectorSize()
	if ss < dataHeaderSize+superSize || ss > 65535 {
		// The data sector stores its payload length in a uint16 and the
		// superblock lives in one sector, so both bounds are format rules.
		return 0, 0, ErrInvalidArg
	}
	if offset%ss != 0 || size%ss != 0 {
		return 0, 0, ErrInvalidArg
	}
	n := size / ss
	if n < MinSectors {
		return 0, 0, ErrInvalidArg
	}
	if uint64(offset)+uint64(size) > 1<<32 {
		return 0, 0, ErrInvalidArg
	}
	return ss, n, nil
}

// newFS allocates the in-memory state for a partition range.
func newFS(dev Device, offset, secSize, sectors uint32) *FS {
	return &FS{
		dev:      dev,
		base:     offset,
		secSize:  secSize,
		sectors:  sectors,
		chunkCap: secSize - dataHeaderSize,
		used:     make([]bool, sectors),
		hint:     1 % sectors,
		nextSeq:  1,
		nodes:    make(map[string]*node),
		scratch:  make([]byte, secSize),
	}
}

func (fs *FS) absOff(sector uint32) uint32 {
	return fs.base + sector*fs.secSize
}

func (fs *FS) eraseSector(sector uint32) error {
	return fs.dev.EraseSector(fs.base/fs.secSize + sector)
}

// Format erases a partition and writes an empty filesystem superblock.
// offset and size are absolute flash bytes and must be sector aligned.
func Format(dev Device, offset, size uint32) error {
	ss, n, err := checkArgs(dev, offset, size)
	if err != nil {
		return err
	}
	for s := uint32(0); s < n; s++ {
		if err := dev.EraseSector(offset/ss + s); err != nil {
			return esperr.Wrap("esp/fs: format", err)
		}
	}
	var sb [superSize]byte
	putLe32(sb[0:4], superMagic)
	putLe16(sb[4:6], formatVersion)
	putLe16(sb[6:8], 0)
	putLe32(sb[8:12], ss)
	putLe32(sb[12:16], size)
	c := crc32Update(0xFFFFFFFF, sb[0:16])
	putLe32(sb[16:20], ^c)
	if err := dev.Write(offset, sb[:]); err != nil {
		return esperr.Wrap("esp/fs: format", err)
	}
	return nil
}

// readSuperblock checks sector 0 of a partition.
func readSuperblock(dev Device, offset, size, secSize uint32) error {
	var sb [superSize]byte
	if err := dev.Read(offset, sb[:]); err != nil {
		return esperr.Wrap("esp/fs: mount", err)
	}
	if le32(sb[0:4]) != superMagic {
		return ErrNotFormatted
	}
	if le16(sb[4:6]) != formatVersion || le16(sb[6:8]) != 0 ||
		le32(sb[8:12]) != secSize || le32(sb[12:16]) != size {
		return esperr.Wrap("esp/fs: mount", ErrCorrupt)
	}
	c := crc32Update(0xFFFFFFFF, sb[0:16])
	if ^c != le32(sb[16:20]) {
		return esperr.Wrap("esp/fs: mount", ErrCorrupt)
	}
	return nil
}

// Mount reads the superblock and replays the metadata records into an
// in-memory tree. Stale records and unreferenced data sectors become free
// space; stale records are erased in ascending sequence order.
func Mount(dev Device, offset, size uint32) (*FS, error) {
	ss, n, err := checkArgs(dev, offset, size)
	if err != nil {
		return nil, err
	}
	if err := readSuperblock(dev, offset, size, ss); err != nil {
		return nil, err
	}
	fs := newFS(dev, offset, ss, n)
	fs.used[0] = true

	var recs []*metaRecord
	var hdr [metaHeaderSize]byte
	for s := uint32(1); s < n; s++ {
		if err := dev.Read(fs.absOff(s), hdr[:]); err != nil {
			return nil, esperr.Wrap("esp/fs: scan", err)
		}
		if le32(hdr[0:4]) != metaMagic {
			continue
		}
		if err := dev.Read(fs.absOff(s), fs.scratch); err != nil {
			return nil, esperr.Wrap("esp/fs: scan", err)
		}
		rec, ok := parseMeta(fs.scratch, s, ss, n)
		if !ok {
			// Torn or corrupt record: its sector stays free and the
			// next commit will erase it before reuse.
			continue
		}
		recs = append(recs, rec)
	}
	sortRecs(recs)

	var maxSeq uint32
	for _, rec := range recs {
		if rec.seq > maxSeq {
			maxSeq = rec.seq
		}
		fs.applyRecord(rec)
	}
	// parseMeta rejects 0xFFFFFFFF, so maxSeq is at most 0xFFFFFFFE and
	// nextSeq lands at most on the reserved value; writeMeta renumbers
	// there instead of wrapping.
	fs.nextSeq = maxSeq + 1

	// Only the records owning a path in the final tree are live; mark
	// their sectors and the chunks of live files as used.
	live := make(map[uint32]bool)
	for _, nd := range fs.nodes {
		live[nd.meta] = true
	}
	allRec := make(map[uint32]bool)
	for _, rec := range recs {
		allRec[rec.sector] = true
		if live[rec.sector] {
			fs.used[rec.sector] = true
		}
	}
	// A chunk sector must be referenced by at most one file and must not
	// be a metadata record: normal operation never creates either shape,
	// so rejecting it on mount keeps corrupt metadata from aliasing or
	// erasing live file data.
	chunkSeen := make(map[uint32]bool)
	for _, nd := range fs.nodes {
		if nd.dir {
			continue
		}
		for _, c := range nd.chunks {
			if c == 0 {
				continue
			}
			if allRec[c] || chunkSeen[c] {
				return nil, esperr.Wrap("esp/fs: mount", ErrCorrupt)
			}
			chunkSeen[c] = true
			fs.used[c] = true
		}
	}
	fs.recs = recs
	if err := fs.cleanupMeta(); err != nil {
		return nil, err
	}
	return fs, nil
}

// MountPartition finds the data partition with the given label in the
// ESP-IDF partition table at 0x8000 and mounts it.
func MountPartition(dev Device, label string) (*FS, error) {
	p, err := findPartition(dev, label)
	if err != nil {
		return nil, err
	}
	return Mount(dev, p.Offset, p.Size)
}

// FormatPartition formats the data partition with the given label.
func FormatPartition(dev Device, label string) error {
	p, err := findPartition(dev, label)
	if err != nil {
		return err
	}
	return Format(dev, p.Offset, p.Size)
}

func findPartition(dev Device, label string) (flash.Partition, error) {
	if dev == nil || label == "" {
		return flash.Partition{}, ErrInvalidArg
	}
	p, ok, err := flash.FindPartition(dev, flash.PartTypeData, 0xFF, label)
	if err != nil {
		return flash.Partition{}, esperr.Wrap("esp/fs: read partition table", err)
	}
	if !ok {
		return flash.Partition{}, ErrPartitionNotFound
	}
	return p, nil
}

// applyRecord folds one decoded metadata record into the in-memory tree.
// Records are applied in ascending seq order; every record's effect on
// each path it names is absolute (set or absent), so replay needs no
// other history.
func (fs *FS) applyRecord(rec *metaRecord) {
	switch rec.op {
	case opSetFile:
		fs.nodes[rec.path] = &node{
			path:   rec.path,
			size:   rec.size,
			chunks: append([]uint32(nil), rec.chunks...),
			meta:   rec.sector,
		}
	case opSetDir:
		fs.nodes[rec.path] = &node{path: rec.path, dir: true, meta: rec.sector}
	case opRename:
		delete(fs.nodes, rec.path)
		fs.nodes[rec.newPath] = &node{
			path:   rec.newPath,
			dir:    rec.dir,
			size:   rec.size,
			chunks: append([]uint32(nil), rec.chunks...),
			meta:   rec.sector,
		}
	}
}

// sortRecs orders records by (seq, sector) ascending. Insertion sort:
// the record count is bounded by the number of sectors and keeping the
// stdlib sort package out avoids dragging reflect into the image.
func sortRecs(recs []*metaRecord) {
	for i := 1; i < len(recs); i++ {
		r := recs[i]
		j := i - 1
		for j >= 0 && (recs[j].seq > r.seq || (recs[j].seq == r.seq && recs[j].sector > r.sector)) {
			recs[j+1] = recs[j]
			j--
		}
		recs[j+1] = r
	}
}

// encodeMeta serializes rec into fs.scratch and returns the byte length.
// The header CRC covers the fixed fields and the payload, so a torn
// metadata sector write fails validation on mount.
func (fs *FS) encodeMeta(rec *metaRecord) (int, error) {
	buf := fs.scratch
	p := metaHeaderSize
	limit := len(buf)
	need := func(n int) bool { return p+n <= limit }

	if len(rec.path) > MaxPathLen || !need(2+len(rec.path)) {
		return 0, ErrTooLarge
	}
	putLe16(buf[p:], uint16(len(rec.path)))
	p += 2
	copy(buf[p:], rec.path)
	p += len(rec.path)

	switch rec.op {
	case opSetFile:
		if len(rec.chunks) > 0xFFFF || !need(4+2+4*len(rec.chunks)) {
			return 0, ErrTooLarge
		}
		putLe32(buf[p:], rec.size)
		p += 4
		putLe16(buf[p:], uint16(len(rec.chunks)))
		p += 2
		for _, c := range rec.chunks {
			putLe32(buf[p:], c)
			p += 4
		}
	case opSetDir:
		// Path only.
	case opRename:
		if len(rec.newPath) > MaxPathLen || !need(2+len(rec.newPath)+1) {
			return 0, ErrTooLarge
		}
		putLe16(buf[p:], uint16(len(rec.newPath)))
		p += 2
		copy(buf[p:], rec.newPath)
		p += len(rec.newPath)
		if rec.dir {
			buf[p] = 2
			p++
		} else {
			buf[p] = 1
			p++
			if len(rec.chunks) > 0xFFFF || !need(4+2+4*len(rec.chunks)) {
				return 0, ErrTooLarge
			}
			putLe32(buf[p:], rec.size)
			p += 4
			putLe16(buf[p:], uint16(len(rec.chunks)))
			p += 2
			for _, c := range rec.chunks {
				putLe32(buf[p:], c)
				p += 4
			}
		}
	default:
		return 0, ErrInvalidArg
	}

	putLe32(buf[0:4], metaMagic)
	putLe32(buf[4:8], rec.seq)
	putLe16(buf[8:10], uint16(p-metaHeaderSize))
	buf[10] = rec.op
	buf[11] = 0
	c := crc32Update(0xFFFFFFFF, buf[0:12])
	c = crc32Update(c, buf[metaHeaderSize:p])
	putLe32(buf[12:16], ^c)
	return p, nil
}

// parseMeta decodes and validates a metadata sector. It returns false for
// anything that is not a complete, well-formed record; mount treats such
// sectors as free.
func parseMeta(buf []byte, sector, secSize, sectors uint32) (*metaRecord, bool) {
	if len(buf) < metaHeaderSize || le32(buf[0:4]) != metaMagic {
		return nil, false
	}
	seq := le32(buf[4:8])
	if seq == 0 || seq == 0xFFFFFFFF {
		// 0 is reserved for "never written" and 0xFFFFFFFF for the
		// exhausted sequence (writeMeta renumbers before using it).
		return nil, false
	}
	plen := int(le16(buf[8:10]))
	op := buf[10]
	if buf[11] != 0 || metaHeaderSize+plen > len(buf) {
		return nil, false
	}
	payload := buf[metaHeaderSize : metaHeaderSize+plen]
	c := crc32Update(0xFFFFFFFF, buf[0:12])
	c = crc32Update(c, payload)
	if ^c != le32(buf[12:16]) {
		return nil, false
	}
	rec := &metaRecord{seq: seq, sector: sector, op: op}
	p := 0
	readPath := func() (string, bool) {
		if p+2 > len(payload) {
			return "", false
		}
		n := int(le16(payload[p : p+2]))
		p += 2
		if n == 0 || n > MaxPathLen || p+n > len(payload) {
			return "", false
		}
		s := string(payload[p : p+n])
		p += n
		if validatePath(s) != nil {
			return "", false
		}
		return s, true
	}
	readChunks := func() bool {
		if p+4+2 > len(payload) {
			return false
		}
		rec.size = le32(payload[p : p+4])
		p += 4
		n := int(le16(payload[p : p+2]))
		p += 2
		if n != 0 && p+4*n > len(payload) {
			return false
		}
		cap := secSize - dataHeaderSize
		want := chunkCount(rec.size, cap)
		if uint32(n) != want {
			return false
		}
		if n > 0 {
			rec.chunks = make([]uint32, n)
			for i := 0; i < n; i++ {
				c := le32(payload[p : p+4])
				p += 4
				if c >= sectors {
					return false
				}
				rec.chunks[i] = c
			}
		}
		return true
	}

	path, ok := readPath()
	if !ok || path == "/" {
		return nil, false
	}
	rec.path = path
	switch op {
	case opSetFile:
		if !readChunks() {
			return nil, false
		}
	case opSetDir:
		rec.dir = true
	case opRename:
		np, ok := readPath()
		if !ok || np == path || np == "/" {
			return nil, false
		}
		rec.newPath = np
		if p >= len(payload) {
			return nil, false
		}
		kind := payload[p]
		p++
		switch kind {
		case 1:
			if !readChunks() {
				return nil, false
			}
		case 2:
			rec.dir = true
		default:
			return nil, false
		}
	default:
		return nil, false
	}
	if p != len(payload) {
		return nil, false
	}
	return rec, true
}

// chunkCount returns how many chunks a file of size bytes occupies.
func chunkCount(size, cap uint32) uint32 {
	if size == 0 {
		return 0
	}
	return uint32((uint64(size) + uint64(cap) - 1) / uint64(cap))
}

// allocSector returns a free sector and marks it used. The cursor rotates
// so repeated updates spread across the free pool instead of always
// rewriting the lowest-numbered sectors.
func (fs *FS) allocSector() (uint32, error) {
	n := fs.sectors
	for i := uint32(0); i < n; i++ {
		s := (fs.hint + i) % n
		if s == 0 || fs.used[s] {
			continue
		}
		fs.used[s] = true
		fs.hint = s + 1
		if fs.hint >= n {
			fs.hint = 0
		}
		return s, nil
	}
	return 0, ErrNoSpace
}

// writeFresh erases a sector and writes data at its start.
func (fs *FS) writeFresh(sector uint32, data []byte) error {
	if err := fs.eraseSector(sector); err != nil {
		return esperr.Wrap("esp/fs: erase", err)
	}
	if len(data) > 0 {
		if err := fs.dev.Write(fs.absOff(sector), data); err != nil {
			return esperr.Wrap("esp/fs: write", err)
		}
	}
	return nil
}

// writeMeta encodes rec, allocates a sector, and writes it. It assigns
// rec.seq = fs.nextSeq (renumbering first when the sequence reached the
// reserved 0xFFFFFFFF). On success the sequence number is consumed and
// the record is appended to fs.recs; the caller then updates the
// in-memory tree and runs cleanupMeta.
func (fs *FS) writeMeta(rec *metaRecord) error {
	if fs.nextSeq >= 0xFFFFFFFF {
		if err := fs.renumber(); err != nil {
			return err
		}
	}
	rec.seq = fs.nextSeq
	plen, err := fs.encodeMeta(rec)
	if err != nil {
		return err
	}
	sector, err := fs.allocSector()
	if err != nil {
		return err
	}
	if err := fs.writeFresh(sector, fs.scratch[:plen]); err != nil {
		fs.used[sector] = false
		return err
	}
	rec.sector = sector
	fs.recs = append(fs.recs, rec)
	fs.nextSeq++ // at most 0xFFFFFFFF; writeMeta renumbers at that value
	return nil
}

// renumber rewrites every live metadata record with a fresh sequence
// number starting at 1, then erases the superseded copies. It runs when
// the 32-bit sequence reaches the reserved value 0xFFFFFFFF: a new record
// numbered 1 would otherwise replay before the existing 0xFFFFFFFx
// records and be overridden by them. Each rewritten record carries the
// same content as the live entry it replaces, so a power loss at any
// point still replays to the same tree.
func (fs *FS) renumber() error {
	if err := fs.cleanupMeta(); err != nil {
		return err
	}
	paths := make([]string, 0, len(fs.nodes))
	for p := range fs.nodes {
		paths = append(paths, p)
	}
	// Insertion sort: the path count is bounded by the metadata sectors
	// and only a deterministic order is needed.
	for i := 1; i < len(paths); i++ {
		for j := i; j > 0 && paths[j] < paths[j-1]; j-- {
			paths[j], paths[j-1] = paths[j-1], paths[j]
		}
	}
	saved := fs.nextSeq
	fs.nextSeq = 1
	for _, p := range paths {
		nd := fs.nodes[p]
		rec := &metaRecord{op: opSetFile, path: p}
		if nd.dir {
			rec.op = opSetDir
		} else {
			rec.size = nd.size
			rec.chunks = nd.chunks
		}
		if err := fs.writeMeta(rec); err != nil {
			// The records already rewritten carry the same content, so
			// the flash still replays to the same tree; restore the high
			// sequence so later commits cannot be shadowed by the old
			// copies that are still on flash.
			fs.nextSeq = saved
			return err
		}
		nd.meta = rec.sector
	}
	return fs.cleanupMeta()
}

// cleanupMeta erases every metadata record that is no longer the owner of
// a path. Records are erased in ascending sequence order: after erasing a
// record, every remaining record that still mentions a path is newer than
// it, so replay of the surviving records yields the same final tree. A
// crash at any point therefore leaves a valid older-or-equal snapshot.
func (fs *FS) cleanupMeta() error {
	needed := make(map[uint32]bool)
	for _, nd := range fs.nodes {
		needed[nd.meta] = true
	}
	var stale, keep []*metaRecord
	for _, rec := range fs.recs {
		if needed[rec.sector] {
			fs.used[rec.sector] = true
			keep = append(keep, rec)
		} else {
			stale = append(stale, rec)
		}
	}
	sortRecs(stale)
	for i, rec := range stale {
		if err := fs.eraseSector(rec.sector); err != nil {
			// The record is still valid on flash; keep it marked used so
			// no allocation overwrites it until a later cleanup succeeds.
			for _, r := range stale[i:] {
				fs.used[r.sector] = true
				keep = append(keep, r)
			}
			fs.recs = keep
			return esperr.Wrap("esp/fs: cleanup", err)
		}
		fs.used[rec.sector] = false
	}
	fs.recs = keep
	return nil
}

// writeDataFresh writes a data sector holding payload (at most chunkCap
// bytes). The CRC covers the header length fields and the payload.
func (fs *FS) writeDataFresh(sector uint32, payload []byte) error {
	if uint32(len(payload)) > fs.chunkCap {
		return ErrInvalidArg
	}
	buf := fs.scratch
	putLe32(buf[0:4], dataMagic)
	putLe16(buf[4:6], uint16(len(payload)))
	putLe16(buf[6:8], 0)
	c := crc32Update(0xFFFFFFFF, buf[0:8])
	c = crc32Update(c, payload)
	putLe32(buf[8:12], ^c)
	copy(buf[dataHeaderSize:], payload)
	return fs.writeFresh(sector, buf[:dataHeaderSize+uint32(len(payload))])
}

// readDataCheck reads a data sector into fs.scratch, validates its CRC,
// and returns the payload length. The payload stays in fs.scratch.
func (fs *FS) readDataCheck(sector uint32) (uint32, error) {
	buf := fs.scratch
	if err := fs.dev.Read(fs.absOff(sector), buf); err != nil {
		return 0, esperr.Wrap("esp/fs: read", err)
	}
	if le32(buf[0:4]) != dataMagic {
		return 0, ErrCorrupt
	}
	n := uint32(le16(buf[4:6]))
	if le16(buf[6:8]) != 0 || n > fs.chunkCap {
		return 0, ErrCorrupt
	}
	c := crc32Update(0xFFFFFFFF, buf[0:8])
	c = crc32Update(c, buf[dataHeaderSize:dataHeaderSize+n])
	if ^c != le32(buf[8:12]) {
		return 0, ErrCorrupt
	}
	return n, nil
}

// commitFile publishes a new version of a file entry with one metadata
// write, then frees the replaced chunk sectors and cleans stale records.
// chunks includes unchanged chunks (same sector ids); replaced lists only
// the old sectors this operation superseded.
//
// committed reports whether the new metadata record is on flash: it is
// true even when the error comes from the cleanup step that follows, so
// the caller must not roll back the chunks it allocated in that case (the
// new record already references them).
func (fs *FS) commitFile(nd *node, path string, size uint32, chunks []uint32, replaced []uint32) (committed bool, err error) {
	rec := &metaRecord{
		seq:    fs.nextSeq,
		op:     opSetFile,
		path:   path,
		size:   size,
		chunks: chunks,
	}
	if err := fs.writeMeta(rec); err != nil {
		return false, err
	}
	nd.path = path
	nd.dir = false
	nd.size = size
	nd.chunks = chunks
	nd.meta = rec.sector
	for _, c := range replaced {
		if c != 0 {
			fs.used[c] = false
		}
	}
	if err := fs.cleanupMeta(); err != nil {
		return true, err
	}
	return true, nil
}

// releaseChunks frees all chunk sectors of a file node.
func (fs *FS) releaseChunks(chunks []uint32) {
	for _, c := range chunks {
		if c != 0 {
			fs.used[c] = false
		}
	}
}

func (fs *FS) removeRec(sector uint32) {
	for i, rec := range fs.recs {
		if rec.sector == sector {
			fs.recs = append(fs.recs[:i], fs.recs[i+1:]...)
			return
		}
	}
}

// validatePath checks the absolute, slash-separated path grammar: no
// empty, "." or ".." components, no NUL, bounded length. Rejecting rather
// than cleaning keeps every stored path unambiguous.
func validatePath(p string) error {
	if len(p) == 0 || len(p) > MaxPathLen || p[0] != '/' {
		return ErrInvalidArg
	}
	if p == "/" {
		return nil
	}
	if p[len(p)-1] == '/' {
		return ErrInvalidArg
	}
	start := 1
	for i := 1; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			if p[i] == 0 {
				return ErrInvalidArg
			}
			continue
		}
		comp := p[start:i]
		if len(comp) == 0 || comp == "." || comp == ".." {
			return ErrInvalidArg
		}
		start = i + 1
	}
	return nil
}

// parentPath splits an absolute path into its parent directory and base
// name. For "/a" it returns ("/", "a"); the root has no parent.
func parentPath(p string) (parent, base string, ok bool) {
	if p == "/" || len(p) == 0 || p[0] != '/' {
		return "", "", false
	}
	i := len(p) - 1
	for i > 0 && p[i] != '/' {
		i--
	}
	base = p[i+1:]
	if i == 0 {
		parent = "/"
	} else {
		parent = p[:i]
	}
	return parent, base, true
}

// childOf reports whether p is a direct child of dir and returns its base
// name.
func childOf(dir, p string) (string, bool) {
	if dir == "/" {
		if len(p) < 2 || p[0] != '/' {
			return "", false
		}
		for i := 1; i < len(p); i++ {
			if p[i] == '/' {
				return "", false
			}
		}
		return p[1:], true
	}
	n := len(dir)
	if len(p) <= n+1 || p[:n] != dir || p[n] != '/' {
		return "", false
	}
	base := p[n+1:]
	for i := 0; i < len(base); i++ {
		if base[i] == '/' {
			return "", false
		}
	}
	return base, true
}

// underDir reports whether p is strictly inside dir.
func underDir(dir, p string) bool {
	if dir == "/" {
		return len(p) > 1 && p[0] == '/'
	}
	n := len(dir)
	return len(p) > n+1 && p[:n] == dir && p[n] == '/'
}

func (fs *FS) hasChildren(dir string) bool {
	for p := range fs.nodes {
		if _, ok := childOf(dir, p); ok {
			return true
		}
	}
	return false
}

// checkParentDir verifies that path's parent is an existing directory.
// The root "/" is implicit and always a directory.
func (fs *FS) checkParentDir(path string) error {
	parent, _, ok := parentPath(path)
	if !ok {
		return ErrInvalidArg
	}
	if parent == "/" {
		return nil
	}
	pn := fs.nodes[parent]
	if pn == nil {
		return ErrNotExist
	}
	if !pn.dir {
		return ErrNotDir
	}
	return nil
}

// FileInfo describes a file or directory.
type FileInfo struct {
	Name  string
	Size  int64
	IsDir bool
}

// DirEntry is one entry returned by ReadDir.
type DirEntry struct {
	Name  string
	Size  int64
	IsDir bool
}

func infoOf(nd *node) FileInfo {
	return FileInfo{Name: nd.path, Size: int64(nd.size), IsDir: nd.dir}
}

// Stat reports metadata for path. The root always exists and is a
// directory.
func (fs *FS) Stat(path string) (FileInfo, error) {
	if err := validatePath(path); err != nil {
		return FileInfo{}, err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if path == "/" {
		return FileInfo{Name: "/", IsDir: true}, nil
	}
	nd := fs.nodes[path]
	if nd == nil {
		return FileInfo{}, ErrNotExist
	}
	return infoOf(nd), nil
}

// Mkdir creates a directory. The parent must already exist; "/" is
// implicit and cannot be created again.
func (fs *FS) Mkdir(path string) error {
	if err := validatePath(path); err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if path == "/" || fs.nodes[path] != nil {
		return ErrExist
	}
	if err := fs.checkParentDir(path); err != nil {
		return err
	}
	rec := &metaRecord{seq: fs.nextSeq, op: opSetDir, path: path}
	if err := fs.writeMeta(rec); err != nil {
		return err
	}
	fs.nodes[path] = &node{path: path, dir: true, meta: rec.sector}
	return fs.cleanupMeta()
}

// Remove deletes a file or an empty directory. Erasing the entry's live
// metadata sector is the commit point; its data chunks become free. Stale
// records are cleaned before the erase (so no older record can resurrect
// the path on replay), which also means no stale record is left behind
// when Remove succeeds.
func (fs *FS) Remove(path string) error {
	if err := validatePath(path); err != nil {
		return err
	}
	if path == "/" {
		return ErrInvalidArg
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	nd := fs.nodes[path]
	if nd == nil {
		return ErrNotExist
	}
	if nd.dir && fs.hasChildren(path) {
		return ErrNotEmpty
	}
	// Erase any stale older records while this node still owns its current
	// record; otherwise erasing the current record could let an old record
	// resurrect the path on replay.
	if err := fs.cleanupMeta(); err != nil {
		return err
	}
	if err := fs.eraseSector(nd.meta); err != nil {
		return esperr.Wrap("esp/fs: remove", err)
	}
	fs.removeRec(nd.meta)
	fs.used[nd.meta] = false
	delete(fs.nodes, path)
	nd.removed = true
	if !nd.dir {
		fs.releaseChunks(nd.chunks)
	}
	return nil
}

// Rename moves a file or an empty directory. The destination must not
// exist and its parent must be an existing directory. The rename is
// published by one self-contained metadata record carrying the moved
// entry's chunk list, so replay never depends on the old record.
func (fs *FS) Rename(oldpath, newpath string) error {
	if err := validatePath(oldpath); err != nil {
		return err
	}
	if err := validatePath(newpath); err != nil {
		return err
	}
	if oldpath == "/" || newpath == "/" {
		return ErrInvalidArg
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	nd := fs.nodes[oldpath]
	if nd == nil {
		return ErrNotExist
	}
	if oldpath == newpath {
		return nil
	}
	if fs.nodes[newpath] != nil {
		return ErrExist
	}
	if nd.dir {
		if fs.hasChildren(oldpath) {
			return ErrNotEmpty
		}
		if underDir(oldpath, newpath) {
			return ErrInvalidArg
		}
	}
	if err := fs.checkParentDir(newpath); err != nil {
		return err
	}
	rec := &metaRecord{
		seq:     fs.nextSeq,
		op:      opRename,
		path:    oldpath,
		newPath: newpath,
		dir:     nd.dir,
		size:    nd.size,
		chunks:  nd.chunks,
	}
	if err := fs.writeMeta(rec); err != nil {
		return err
	}
	delete(fs.nodes, oldpath)
	nd.path = newpath
	nd.meta = rec.sector
	fs.nodes[newpath] = nd
	return fs.cleanupMeta()
}

// ReadDir lists the direct children of a directory, sorted by name.
func (fs *FS) ReadDir(path string) ([]DirEntry, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if path != "/" {
		nd := fs.nodes[path]
		if nd == nil {
			return nil, ErrNotExist
		}
		if !nd.dir {
			return nil, ErrNotDir
		}
	}
	var entries []DirEntry
	for p, nd := range fs.nodes {
		base, ok := childOf(path, p)
		if !ok {
			continue
		}
		entries = append(entries, DirEntry{Name: base, Size: int64(nd.size), IsDir: nd.dir})
	}
	sortEntries(entries)
	return entries, nil
}

func sortEntries(entries []DirEntry) {
	for i := 1; i < len(entries); i++ {
		e := entries[i]
		j := i - 1
		for j >= 0 && entries[j].Name > e.Name {
			entries[j+1] = entries[j]
			j--
		}
		entries[j+1] = e
	}
}
