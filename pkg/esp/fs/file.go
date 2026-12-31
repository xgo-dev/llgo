package fs

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// Open flags (the subset of os.OpenFile flags the filesystem supports).
const (
	// O_RDONLY opens for reading (the default when no access mode is set).
	O_RDONLY = 0
	// O_WRONLY opens for writing.
	O_WRONLY = 1
	// O_RDWR opens for reading and writing.
	O_RDWR = 2
	// O_CREATE creates the file when it does not exist.
	O_CREATE = 4
	// O_TRUNC truncates an existing file to zero length on open.
	O_TRUNC = 8
	// O_APPEND positions every Write at the current end of the file.
	O_APPEND = 16
)

// Seek whence values.
const (
	SeekStart   = 0
	SeekCurrent = 1
	SeekEnd     = 2
)

// ErrEOF is returned by Read at end of file; it is the family's EOF
// sentinel (esperr.ErrEOF), matched with errors.Is.
var ErrEOF = esperr.ErrEOF

// File is an open file handle. The handle pins the inode-like node in the
// in-memory tree; the node is updated in place by writes, renames and
// truncation, and marked removed by Remove. Like os.File, concurrent use
// of one File is not safe, while different Files are serialized by the
// filesystem mutex.
type File struct {
	fs     *FS
	node   *node
	flags  int
	pos    int64
	closed bool
}

// Open opens path with the given flags. With O_CREATE a missing file is
// created as an empty file in the same call (its metadata record is
// committed before Open returns). Opening a directory returns ErrIsDir;
// use Stat/ReadDir for directories.
func (fs *FS) Open(path string, flag int) (*File, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	if path == "/" {
		return nil, ErrIsDir
	}
	access := flag & 3
	if access != O_RDONLY && access != O_WRONLY && access != O_RDWR {
		return nil, ErrInvalidArg
	}
	writable := access != O_RDONLY
	if flag&O_TRUNC != 0 && !writable {
		return nil, ErrInvalidArg
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	nd := fs.nodes[path]
	if nd == nil {
		if flag&O_CREATE == 0 {
			return nil, ErrNotExist
		}
		if err := fs.checkParentDir(path); err != nil {
			return nil, err
		}
		rec := &metaRecord{seq: fs.nextSeq, op: opSetFile, path: path}
		if err := fs.writeMeta(rec); err != nil {
			return nil, err
		}
		nd = &node{path: path, meta: rec.sector}
		fs.nodes[path] = nd
		if err := fs.cleanupMeta(); err != nil {
			return nil, err
		}
	} else {
		if nd.dir {
			return nil, ErrIsDir
		}
		if flag&O_TRUNC != 0 && nd.size != 0 {
			if _, err := fs.commitFile(nd, nd.path, 0, nil, nd.chunks); err != nil {
				return nil, err
			}
		}
	}

	pos := int64(0)
	if flag&O_APPEND != 0 {
		pos = int64(nd.size)
	}
	return &File{fs: fs, node: nd, flags: flag, pos: pos}, nil
}

// Read reads up to len(p) bytes from the current offset and advances it.
// It returns ErrEOF when the offset is at or past the end of the file. A
// short read without error means len(p) was satisfied or the file ended
// during the call; the next call returns ErrEOF.
func (f *File) Read(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return 0, ErrClosed
	}
	if f.flags&3 == O_WRONLY {
		return 0, ErrNotReadable
	}
	if len(p) == 0 {
		return 0, nil
	}
	nd := f.node
	if nd.removed {
		return 0, ErrNotExist
	}
	if f.pos < 0 || f.pos >= int64(nd.size) {
		return 0, ErrEOF
	}
	cap := f.fs.chunkCap
	total := 0
	for len(p) > 0 && uint64(f.pos) < uint64(nd.size) {
		idx := uint32(uint64(f.pos) / uint64(cap))
		off := uint32(uint64(f.pos) % uint64(cap))
		chunkLen := nd.size - idx*cap
		if chunkLen > cap {
			chunkLen = cap
		}
		want := int(chunkLen - off)
		if want > len(p) {
			want = len(p)
		}
		if int(idx) >= len(nd.chunks) {
			return total, ErrCorrupt
		}
		sector := nd.chunks[idx]
		if sector == 0 {
			for i := 0; i < want; i++ {
				p[i] = 0
			}
		} else {
			n, err := f.fs.readDataRange(sector, off, p[:want])
			if err != nil {
				return total, err
			}
			if n != want {
				return total, ErrCorrupt
			}
		}
		total += want
		f.pos += int64(want)
		p = p[want:]
	}
	return total, nil
}

// readDataRange validates the data sector in fs.scratch and copies the
// [off, off+len(dst)) slice of its payload into dst.
func (fs *FS) readDataRange(sector uint32, off uint32, dst []byte) (int, error) {
	n, err := fs.readDataCheck(sector)
	if err != nil {
		return 0, err
	}
	if off >= n {
		return 0, nil
	}
	avail := n - off
	if uint32(len(dst)) > avail {
		dst = dst[:avail]
	}
	copy(dst, fs.scratch[dataHeaderSize+off:dataHeaderSize+off+uint32(len(dst))])
	return len(dst), nil
}

// readDataInto validates the data sector in fs.scratch and copies its
// payload prefix of len(dst) bytes into dst.
func (fs *FS) readDataInto(sector uint32, dst []byte) error {
	n, err := fs.readDataCheck(sector)
	if err != nil {
		return err
	}
	if int(n) < len(dst) {
		return ErrCorrupt
	}
	copy(dst, fs.scratch[dataHeaderSize:dataHeaderSize+len(dst)])
	return nil
}

// Write writes p at the current offset and advances it, extending the file
// when needed. It is copy-on-write: each 4 KiB chunk touched is rewritten
// into a freshly erased sector and published with one metadata write, so
// when Write returns nil the new bytes are durable. A write past the end
// leaves a sparse hole that reads back as zeros. With O_APPEND every call
// starts at the current file size.
//
// When the metadata record is written but the follow-up cleanup of stale
// records fails, Write returns that error with n = 0 even though the new
// data is already committed: the file holds the new bytes on the next read
// or remount, and a retry writes the same bytes again.
func (f *File) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return 0, ErrClosed
	}
	access := f.flags & 3
	if access == O_RDONLY {
		return 0, ErrNotWritable
	}
	nd := f.node
	if nd.removed {
		return 0, ErrNotExist
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.flags&O_APPEND != 0 {
		f.pos = int64(nd.size)
	}
	if f.pos < 0 {
		return 0, ErrInvalidArg
	}
	end := uint64(f.pos) + uint64(len(p))
	if end > 0xFFFFFFFF {
		return 0, ErrTooLarge
	}
	cap := f.fs.chunkCap
	newSize := nd.size
	if uint32(end) > newSize {
		newSize = uint32(end)
	}
	newCount := chunkCount(newSize, cap)

	// Refuse before writing any data sector when the new chunk list
	// cannot fit in one metadata sector.
	avail := int(f.fs.secSize) - metaHeaderSize - (2 + len(nd.path) + 4 + 2)
	if avail < 0 || newCount > 0xFFFF || int(newCount) > avail/4 {
		return 0, ErrTooLarge
	}

	newChunks := make([]uint32, newCount)
	copy(newChunks, nd.chunks)

	first := uint32(uint64(f.pos) / uint64(cap))
	last := uint32((end - 1) / uint64(cap))
	chunkBuf := make([]byte, cap)
	var allocated []uint32
	var replaced []uint32

	for idx := first; idx <= last; idx++ {
		var oldSector uint32
		if idx < uint32(len(nd.chunks)) {
			oldSector = nd.chunks[idx]
		}
		var oldLen uint32
		if oldSector != 0 {
			chunkStart := uint64(idx) * uint64(cap)
			if chunkStart < uint64(nd.size) {
				remain := nd.size - uint32(chunkStart)
				if remain > cap {
					remain = cap
				}
				oldLen = remain
			}
			if oldLen > 0 {
				if err := f.fs.readDataInto(oldSector, chunkBuf[:oldLen]); err != nil {
					f.rollbackWrite(allocated)
					return 0, err
				}
			}
		}
		// Bytes beyond the old chunk content are zero (hole growth or a
		// fresh chunk).
		for i := oldLen; i < cap; i++ {
			chunkBuf[i] = 0
		}
		chunkStart := uint64(idx) * uint64(cap)
		lo := uint64(f.pos)
		if chunkStart > lo {
			lo = chunkStart
		}
		hi := end
		if chunkStart+uint64(cap) < hi {
			hi = chunkStart + uint64(cap)
		}
		copy(chunkBuf[lo-chunkStart:hi-chunkStart], p[lo-uint64(f.pos):hi-uint64(f.pos)])

		newLen := uint32(cap)
		if chunkStart+uint64(cap) > uint64(newSize) {
			newLen = uint32(uint64(newSize) - chunkStart)
		}
		sector, err := f.fs.allocSector()
		if err != nil {
			f.rollbackWrite(allocated)
			return 0, err
		}
		if err := f.fs.writeDataFresh(sector, chunkBuf[:newLen]); err != nil {
			f.fs.used[sector] = false
			f.rollbackWrite(allocated)
			return 0, err
		}
		allocated = append(allocated, sector)
		newChunks[idx] = sector
		if oldSector != 0 {
			replaced = append(replaced, oldSector)
		}
	}

	committed, err := f.fs.commitFile(nd, nd.path, newSize, newChunks, replaced)
	if err != nil {
		if !committed {
			f.rollbackWrite(allocated)
		}
		return 0, err
	}
	f.pos += int64(len(p))
	return len(p), nil
}

// rollbackWrite returns the data sectors allocated by a failed Write to
// the free pool; they were never referenced by a committed record.
func (f *File) rollbackWrite(sectors []uint32) {
	for _, s := range sectors {
		f.fs.used[s] = false
	}
}

// Seek sets the offset for the next Read or Write.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return 0, ErrClosed
	}
	var base int64
	switch whence {
	case SeekStart:
		base = 0
	case SeekCurrent:
		base = f.pos
	case SeekEnd:
		if f.node.removed {
			return 0, ErrNotExist
		}
		base = int64(f.node.size)
	default:
		return 0, ErrInvalidArg
	}
	np := base + offset
	if np < 0 || (offset > 0 && np < base) {
		return 0, ErrInvalidArg
	}
	f.pos = np
	return np, nil
}

// Stat reports metadata for the open file.
func (f *File) Stat() (FileInfo, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return FileInfo{}, ErrClosed
	}
	if f.node.removed {
		return FileInfo{}, ErrNotExist
	}
	return infoOf(f.node), nil
}

// Close releases the handle. The file's data and metadata were already
// durable at the end of the last Write; Close has no flush to perform.
// Closing an already closed handle returns ErrClosed.
func (f *File) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return ErrClosed
	}
	f.closed = true
	return nil
}
