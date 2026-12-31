//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package fs

import (
	"errors"
	"testing"
)

func readAllPath(fs *FS, path string) ([]byte, error) {
	f, err := fs.Open(path, O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []byte
	buf := make([]byte, 512)
	for {
		n, err := f.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			if errors.Is(err, ErrEOF) {
				return out, nil
			}
			return out, err
		}
		if n == 0 {
			return out, nil
		}
	}
}

func mustWriteFile(t *testing.T, fs *FS, path string, data []byte) {
	t.Helper()
	f, err := fs.Open(path, O_WRONLY|O_CREATE|O_TRUNC)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	n, err := f.Write(data)
	if err != nil || n != len(data) {
		t.Fatalf("Write(%s) = %d, %v; want %d", path, n, err, len(data))
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(%s): %v", path, err)
	}
}

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(int(seed) + i*7 + i/251)
	}
	return b
}

func TestFileOperations(t *testing.T) {
	const sectors = 32
	d, fs := newTestFS(t, sectors)

	f, err := fs.Open("/a.txt", O_WRONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open create: %v", err)
	}
	if n, err := f.Write([]byte("hello world")); err != nil || n != 11 {
		t.Fatalf("Write = %d, %v", n, err)
	}
	info, err := f.Stat()
	if err != nil || info.Name != "/a.txt" || info.Size != 11 || info.IsDir {
		t.Fatalf("File.Stat = %+v, %v", info, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := f.Close(); !errors.Is(err, ErrClosed) {
		t.Errorf("second Close = %v, want ErrClosed", err)
	}
	if _, err := f.Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Errorf("Read after Close = %v, want ErrClosed", err)
	}
	if _, err := f.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Errorf("Write after Close = %v, want ErrClosed", err)
	}
	if _, err := f.Seek(0, SeekStart); !errors.Is(err, ErrClosed) {
		t.Errorf("Seek after Close = %v, want ErrClosed", err)
	}
	if _, err := f.Stat(); !errors.Is(err, ErrClosed) {
		t.Errorf("Stat after Close = %v, want ErrClosed", err)
	}

	// Read path, seek modes, EOF and zero-length reads.
	r, err := fs.Open("/a.txt", O_RDONLY)
	if err != nil {
		t.Fatalf("Open read: %v", err)
	}
	buf := make([]byte, 5)
	if n, err := r.Read(buf); err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("Read = %d, %q, %v", n, buf, err)
	}
	if _, err := r.Write([]byte("x")); !errors.Is(err, ErrNotWritable) {
		t.Errorf("Write on read-only = %v, want ErrNotWritable", err)
	}
	if pos, err := r.Seek(6, SeekStart); err != nil || pos != 6 {
		t.Fatalf("Seek(6, Start) = %d, %v", pos, err)
	}
	rest, err := readAll(r)
	if err != nil || string(rest) != "world" {
		t.Fatalf("remaining = %q, %v", rest, err)
	}
	if _, err := r.Read(buf); !errors.Is(err, ErrEOF) {
		t.Errorf("Read at EOF = %v, want ErrEOF", err)
	}
	if n, err := r.Read(nil); err != nil || n != 0 {
		t.Errorf("Read(nil) = %d, %v; want 0, nil", n, err)
	}
	if pos, err := r.Seek(-5, SeekEnd); err != nil || pos != 6 {
		t.Fatalf("Seek(-5, End) = %d, %v", pos, err)
	}
	if pos, err := r.Seek(3, SeekCurrent); err != nil || pos != 9 {
		t.Fatalf("Seek(3, Current) = %d, %v", pos, err)
	}
	if _, err := r.Seek(-1, SeekStart); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Seek negative = %v, want ErrInvalidArg", err)
	}
	if _, err := r.Seek(0, 42); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Seek bad whence = %v, want ErrInvalidArg", err)
	}
	if _, err := r.Seek(1<<63-1, SeekCurrent); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Seek overflow = %v, want ErrInvalidArg", err)
	}
	if info, err := r.Stat(); err != nil || info.Name != "/a.txt" || info.Size != 11 {
		t.Errorf("File.Stat read handle = %+v, %v", info, err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close read: %v", err)
	}

	// Open without O_CREATE on a missing file fails; with O_CREATE it
	// keeps existing content.
	if _, err := fs.Open("/missing", O_RDONLY); !errors.Is(err, ErrNotExist) {
		t.Errorf("Open missing = %v, want ErrNotExist", err)
	}
	keep, err := fs.Open("/a.txt", O_RDONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open existing with create: %v", err)
	}
	if data, err := readAll(keep); err != nil || string(data) != "hello world" {
		t.Fatalf("content after O_CREATE = %q, %v", data, err)
	}
	keep.Close()

	// Flag validation.
	if _, err := fs.Open("/a.txt", 3); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Open access=3 = %v, want ErrInvalidArg", err)
	}
	if _, err := fs.Open("/a.txt", O_RDONLY|O_TRUNC); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Open read-only trunc = %v, want ErrInvalidArg", err)
	}
	if _, err := fs.Open("/", O_RDONLY); !errors.Is(err, ErrIsDir) {
		t.Errorf("Open(/) = %v, want ErrIsDir", err)
	}
	if _, err := fs.Open("bad", O_RDONLY); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Open(bad path) = %v, want ErrInvalidArg", err)
	}
	if _, err := fs.Open("/nodir/f", O_WRONLY|O_CREATE); !errors.Is(err, ErrNotExist) {
		t.Errorf("Open in missing dir = %v, want ErrNotExist", err)
	}
	if err := fs.Mkdir("/adir"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := fs.Open("/adir", O_RDONLY); !errors.Is(err, ErrIsDir) {
		t.Errorf("Open(dir) = %v, want ErrIsDir", err)
	}
	if _, err := fs.Open("/a.txt/x", O_WRONLY|O_CREATE); !errors.Is(err, ErrNotDir) {
		t.Errorf("Open under file = %v, want ErrNotDir", err)
	}
	if _, err := fs.Open("/a.txt", 3|O_CREATE); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Open conflicting access = %v, want ErrInvalidArg", err)
	}

	// O_TRUNC clears the file; writing then starts from zero.
	tf, err := fs.Open("/a.txt", O_WRONLY|O_TRUNC)
	if err != nil {
		t.Fatalf("Open trunc: %v", err)
	}
	if info, _ := tf.Stat(); info.Size != 0 {
		t.Fatalf("size after trunc = %d, want 0", info.Size)
	}
	if _, err := tf.Read(buf); !errors.Is(err, ErrNotReadable) {
		t.Errorf("Read on write-only = %v, want ErrNotReadable", err)
	}
	if n, err := tf.Write([]byte("hi")); err != nil || n != 2 {
		t.Fatalf("Write after trunc = %d, %v", n, err)
	}
	tf.Close()

	// O_APPEND always positions at the current end; empty writes are no-ops.
	af, err := fs.Open("/a.txt", O_WRONLY|O_APPEND)
	if err != nil {
		t.Fatalf("Open append: %v", err)
	}
	if n, err := af.Write([]byte("!")); err != nil || n != 1 {
		t.Fatalf("append Write = %d, %v", n, err)
	}
	if n, err := af.Write(nil); err != nil || n != 0 {
		t.Fatalf("append empty Write = %d, %v", n, err)
	}
	if n, err := af.Write([]byte("?")); err != nil || n != 1 {
		t.Fatalf("second append Write = %d, %v", n, err)
	}
	af.Close()

	// A truncating open on an already empty file is a no-op.
	ef, err := fs.Open("/a.txt", O_WRONLY|O_TRUNC)
	if err != nil {
		t.Fatalf("Open trunc empty: %v", err)
	}
	ef.Close()
	mustWriteFile(t, fs, "/a.txt", []byte("hi!?"))

	// Writing far past the end is rejected before any sector is touched.
	big, err := fs.Open("/a.txt", O_WRONLY)
	if err != nil {
		t.Fatalf("Open big: %v", err)
	}
	if _, err := big.Seek(1<<32, SeekStart); err != nil {
		t.Fatalf("Seek huge: %v", err)
	}
	if _, err := big.Write([]byte("x")); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Write past 4 GiB = %v, want ErrTooLarge", err)
	}
	if _, err := big.Seek(4_200_000, SeekStart); err != nil {
		t.Fatalf("Seek chunk limit: %v", err)
	}
	if _, err := big.Write([]byte("x")); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Write past chunk limit = %v, want ErrTooLarge", err)
	}
	big.Close()

	// A seek near 4 GiB must not wrap the uint32 chunk count into a short
	// list and index out of range.
	huge, err := fs.Open("/huge", O_WRONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open huge: %v", err)
	}
	for _, off := range []int64{0xFFFFFFF0, 0xFFFFFFFE} {
		if _, err := huge.Seek(off, SeekStart); err != nil {
			t.Fatalf("Seek(%#x): %v", off, err)
		}
		if _, err := huge.Write([]byte("x")); !errors.Is(err, ErrTooLarge) {
			t.Errorf("Write at %#x = %v, want ErrTooLarge", off, err)
		}
	}
	huge.Close()

	// Removing a file invalidates open handles.
	rm, err := fs.Open("/a.txt", O_RDWR)
	if err != nil {
		t.Fatalf("Open before remove: %v", err)
	}
	if err := fs.Remove("/a.txt"); err != nil {
		t.Fatalf("Remove open file: %v", err)
	}
	if _, err := rm.Read(buf); !errors.Is(err, ErrNotExist) {
		t.Errorf("Read after Remove = %v, want ErrNotExist", err)
	}
	if _, err := rm.Write([]byte("x")); !errors.Is(err, ErrNotExist) {
		t.Errorf("Write after Remove = %v, want ErrNotExist", err)
	}
	if _, err := rm.Stat(); !errors.Is(err, ErrNotExist) {
		t.Errorf("Stat after Remove = %v, want ErrNotExist", err)
	}
	if _, err := rm.Seek(0, SeekEnd); !errors.Is(err, ErrNotExist) {
		t.Errorf("Seek End after Remove = %v, want ErrNotExist", err)
	}
	if _, err := rm.Seek(0, SeekStart); err != nil {
		t.Errorf("Seek Start after Remove = %v, want nil", err)
	}
	rm.Close()

	// Persistence across remount.
	mustWriteFile(t, fs, "/persist", []byte("durable"))
	fs2 := remount(t, d, sectors)
	got, err := readAllPath(fs2, "/persist")
	if err != nil || string(got) != "durable" {
		t.Fatalf("remount content = %q, %v", got, err)
	}
}

func readAll(f *File) ([]byte, error) {
	var out []byte
	buf := make([]byte, 64)
	for {
		n, err := f.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			if errors.Is(err, ErrEOF) {
				return out, nil
			}
			return out, err
		}
	}
}

func TestChunkedAndSparseFiles(t *testing.T) {
	const sectors = 64
	d, fs := newTestFS(t, sectors)
	cap := uint32(testSec - dataHeaderSize)

	// File spanning 3 chunks written in one call.
	data := pattern(int(2*cap+100), 1)
	mustWriteFile(t, fs, "/big", data)
	got, err := readAllPath(fs, "/big")
	if err != nil || string(got) != string(data) {
		t.Fatalf("big read mismatch: len=%d err=%v", len(got), err)
	}
	nd := fs.nodes["/big"]
	if nd == nil || len(nd.chunks) != 3 || nd.size != uint32(len(data)) {
		t.Fatalf("big node = %+v", nd)
	}
	c0, c1, c2 := nd.chunks[0], nd.chunks[1], nd.chunks[2]
	if c0 == 0 || c1 == 0 || c2 == 0 || c0 == c1 || c1 == c2 {
		t.Fatalf("chunks not distinct non-zero: %v", nd.chunks)
	}

	// Partial overwrite in the middle chunk only rewrites that chunk.
	want := append([]byte(nil), data...)
	off := int(cap) + 10
	copy(want[off:off+5], []byte("PATCH"))
	f, err := fs.Open("/big", O_RDWR)
	if err != nil {
		t.Fatalf("Open big: %v", err)
	}
	if pos, err := f.Seek(int64(off), SeekStart); err != nil || pos != int64(off) {
		t.Fatalf("Seek = %d, %v", pos, err)
	}
	if n, err := f.Write([]byte("PATCH")); err != nil || n != 5 {
		t.Fatalf("patch Write = %d, %v", n, err)
	}
	f.Close()
	got, err = readAllPath(fs, "/big")
	if err != nil || string(got) != string(want) {
		t.Fatalf("patched content mismatch: err=%v", err)
	}
	nd = fs.nodes["/big"]
	if nd.chunks[0] != c0 || nd.chunks[2] != c2 {
		t.Errorf("untouched chunks rewritten: before [%d %d %d], after %v", c0, c1, c2, nd.chunks)
	}
	if nd.chunks[1] == c1 {
		t.Errorf("patched chunk %d was not copied to a new sector", c1)
	}

	// Append across a chunk boundary.
	extra := pattern(5000, 9)
	ap, err := fs.Open("/big", O_WRONLY|O_APPEND)
	if err != nil {
		t.Fatalf("Open append: %v", err)
	}
	if n, err := ap.Write(extra); err != nil || n != len(extra) {
		t.Fatalf("append Write = %d, %v", n, err)
	}
	ap.Close()
	want = append(want, extra...)
	got, err = readAllPath(fs, "/big")
	if err != nil || string(got) != string(want) {
		t.Fatalf("append content mismatch: err=%v len=%d want=%d", err, len(got), len(want))
	}
	fs2 := remount(t, d, sectors)
	got, err = readAllPath(fs2, "/big")
	if err != nil || string(got) != string(want) {
		t.Fatalf("remount big mismatch: err=%v", err)
	}
	fs = fs2

	// Sparse file: a write past the end leaves zero-filled hole chunks
	// (chunk id 0).
	sp, err := fs.Open("/sparse", O_RDWR|O_CREATE|O_TRUNC)
	if err != nil {
		t.Fatalf("Open sparse: %v", err)
	}
	sparseOff := int64(2*cap + 5)
	if pos, err := sp.Seek(sparseOff, SeekStart); err != nil || pos != sparseOff {
		t.Fatalf("Seek sparse = %d, %v", pos, err)
	}
	if _, err := sp.Write([]byte("tail")); err != nil {
		t.Fatalf("Write sparse: %v", err)
	}
	sp.Close()
	sn := fs.nodes["/sparse"]
	if sn.size != uint32(sparseOff)+4 || len(sn.chunks) != 3 {
		t.Fatalf("sparse node = %+v", sn)
	}
	if sn.chunks[0] != 0 || sn.chunks[1] != 0 || sn.chunks[2] == 0 {
		t.Fatalf("sparse chunks = %v, want holes then data", sn.chunks)
	}
	all, err := readAllPath(fs, "/sparse")
	if err != nil || len(all) != int(sparseOff)+4 {
		t.Fatalf("sparse read len=%d err=%v", len(all), err)
	}
	for i := 0; i < int(sparseOff); i++ {
		if all[i] != 0 {
			t.Fatalf("sparse byte %d = %#x, want 0", i, all[i])
		}
	}
	if string(all[sparseOff:]) != "tail" {
		t.Fatalf("sparse tail = %q", all[sparseOff:])
	}

	// Writing into a hole allocates that chunk and keeps surrounding zeros.
	hp, err := fs.Open("/sparse", O_RDWR)
	if err != nil {
		t.Fatalf("Open sparse rw: %v", err)
	}
	holeOff := int64(cap) + 10
	if _, err := hp.Seek(holeOff, SeekStart); err != nil {
		t.Fatalf("Seek hole: %v", err)
	}
	if _, err := hp.Write([]byte("X")); err != nil {
		t.Fatalf("Write hole: %v", err)
	}
	hp.Close()
	sn = fs.nodes["/sparse"]
	if sn.chunks[1] == 0 {
		t.Fatal("hole chunk not allocated on write")
	}
	all, err = readAllPath(fs, "/sparse")
	if err != nil || all[holeOff] != 'X' || all[holeOff-1] != 0 || all[holeOff+1] != 0 {
		t.Fatalf("hole write wrong: err=%v", err)
	}
	fs2 = remount(t, d, sectors)
	all2, err := readAllPath(fs2, "/sparse")
	if err != nil || string(all2) != string(all) {
		t.Fatalf("remount sparse mismatch: err=%v", err)
	}
	fs = fs2

	// Growing the last chunk (old chunk has a short payload).
	gr, err := fs.Open("/grow", O_WRONLY|O_CREATE|O_TRUNC)
	if err != nil {
		t.Fatalf("Open grow: %v", err)
	}
	if _, err := gr.Write(pattern(int(cap), 3)); err != nil {
		t.Fatalf("Write grow: %v", err)
	}
	if _, err := gr.Write([]byte("0123456789")); err != nil {
		t.Fatalf("Append grow: %v", err)
	}
	gr.Close()
	gn := fs.nodes["/grow"]
	if gn.size != cap+10 || len(gn.chunks) != 2 || gn.chunks[1] == 0 {
		t.Fatalf("grow node = %+v", gn)
	}
	got, err = readAllPath(fs, "/grow")
	if err != nil || len(got) != int(cap)+10 || string(got[cap:]) != "0123456789" {
		t.Fatalf("grow content wrong: len=%d err=%v", len(got), err)
	}

	// Truncating frees all chunks.
	tf, err := fs.Open("/grow", O_WRONLY|O_TRUNC)
	if err != nil {
		t.Fatalf("Open trunc: %v", err)
	}
	tf.Close()
	gn = fs.nodes["/grow"]
	if gn.size != 0 || len(gn.chunks) != 0 {
		t.Fatalf("truncated node = %+v", gn)
	}
}

func TestDirectoryOperations(t *testing.T) {
	const sectors = 48
	d, fs := newTestFS(t, sectors)

	if err := fs.Mkdir("/dir"); err != nil {
		t.Fatalf("Mkdir /dir: %v", err)
	}
	if err := fs.Mkdir("/dir/sub"); err != nil {
		t.Fatalf("Mkdir /dir/sub: %v", err)
	}
	if err := fs.Mkdir("/dir"); !errors.Is(err, ErrExist) {
		t.Errorf("Mkdir existing = %v, want ErrExist", err)
	}
	if err := fs.Mkdir("/"); !errors.Is(err, ErrExist) {
		t.Errorf("Mkdir(/) = %v, want ErrExist", err)
	}
	if err := fs.Mkdir("/missing/dir"); !errors.Is(err, ErrNotExist) {
		t.Errorf("Mkdir missing parent = %v, want ErrNotExist", err)
	}
	if err := fs.Mkdir("bad"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Mkdir bad path = %v, want ErrInvalidArg", err)
	}
	mustWriteFile(t, fs, "/dir/z.txt", []byte("zz"))
	mustWriteFile(t, fs, "/dir/a.txt", []byte("aaa"))
	if err := fs.Mkdir("/dir/a.txt/x"); !errors.Is(err, ErrNotDir) {
		t.Errorf("Mkdir under file = %v, want ErrNotDir", err)
	}

	entries, err := fs.ReadDir("/dir")
	if err != nil {
		t.Fatalf("ReadDir /dir: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("ReadDir /dir = %+v, want 3 entries", entries)
	}
	wantNames := []string{"a.txt", "sub", "z.txt"}
	for i, e := range entries {
		if e.Name != wantNames[i] {
			t.Errorf("entry[%d].Name = %q, want %q", i, e.Name, wantNames[i])
		}
	}
	if entries[0].IsDir || entries[0].Size != 3 || !entries[1].IsDir || entries[2].Size != 2 {
		t.Errorf("entries metadata wrong: %+v", entries)
	}
	rootEntries, err := fs.ReadDir("/")
	if err != nil || len(rootEntries) != 1 || rootEntries[0].Name != "dir" || !rootEntries[0].IsDir {
		t.Fatalf("ReadDir / = %+v, %v", rootEntries, err)
	}
	if _, err := fs.ReadDir("/missing"); !errors.Is(err, ErrNotExist) {
		t.Errorf("ReadDir missing = %v, want ErrNotExist", err)
	}
	if _, err := fs.ReadDir("/dir/a.txt"); !errors.Is(err, ErrNotDir) {
		t.Errorf("ReadDir file = %v, want ErrNotDir", err)
	}
	if _, err := fs.ReadDir("bad"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("ReadDir bad path = %v, want ErrInvalidArg", err)
	}

	// Stat.
	if info, err := fs.Stat("/dir"); err != nil || !info.IsDir || info.Name != "/dir" {
		t.Errorf("Stat /dir = %+v, %v", info, err)
	}
	if info, err := fs.Stat("/dir/a.txt"); err != nil || info.IsDir || info.Size != 3 {
		t.Errorf("Stat /dir/a.txt = %+v, %v", info, err)
	}
	if _, err := fs.Stat("/nope"); !errors.Is(err, ErrNotExist) {
		t.Errorf("Stat missing = %v, want ErrNotExist", err)
	}
	if _, err := fs.Stat("bad"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Stat bad = %v, want ErrInvalidArg", err)
	}

	// Remove rules.
	if err := fs.Remove("/nope"); !errors.Is(err, ErrNotExist) {
		t.Errorf("Remove missing = %v, want ErrNotExist", err)
	}
	if err := fs.Remove("/"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Remove(/) = %v, want ErrInvalidArg", err)
	}
	if err := fs.Remove("bad"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Remove bad = %v, want ErrInvalidArg", err)
	}
	if err := fs.Remove("/dir"); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Remove non-empty dir = %v, want ErrNotEmpty", err)
	}

	// Rename rules and success paths.
	if err := fs.Rename("/nope", "/x"); !errors.Is(err, ErrNotExist) {
		t.Errorf("Rename missing = %v, want ErrNotExist", err)
	}
	if err := fs.Rename("/dir/a.txt", "/dir/z.txt"); !errors.Is(err, ErrExist) {
		t.Errorf("Rename onto existing = %v, want ErrExist", err)
	}
	if err := fs.Rename("/dir/a.txt", "/dir/a.txt"); err != nil {
		t.Errorf("Rename same path = %v, want nil", err)
	}
	if err := fs.Rename("/", "/x"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Rename root = %v, want ErrInvalidArg", err)
	}
	if err := fs.Rename("/dir/a.txt", "/"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Rename to root = %v, want ErrInvalidArg", err)
	}
	if err := fs.Rename("bad", "/x"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Rename bad old = %v, want ErrInvalidArg", err)
	}
	if err := fs.Rename("/dir/a.txt", "bad"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Rename bad new = %v, want ErrInvalidArg", err)
	}
	if err := fs.Rename("/dir", "/other"); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Rename non-empty dir = %v, want ErrNotEmpty", err)
	}
	if err := fs.Rename("/dir/sub", "/dir/sub/inner"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Rename dir into itself = %v, want ErrInvalidArg", err)
	}
	if err := fs.Rename("/dir/a.txt", "/missing/a.txt"); !errors.Is(err, ErrNotExist) {
		t.Errorf("Rename missing parent = %v, want ErrNotExist", err)
	}
	if err := fs.Rename("/dir/a.txt", "/dir/z.txt/x"); !errors.Is(err, ErrNotDir) {
		t.Errorf("Rename parent is file = %v, want ErrNotDir", err)
	}
	if err := fs.Rename("/dir/a.txt", "/renamed.txt"); err != nil {
		t.Fatalf("Rename file: %v", err)
	}
	if _, err := fs.Stat("/dir/a.txt"); !errors.Is(err, ErrNotExist) {
		t.Errorf("old path still exists after rename: %v", err)
	}
	got, err := readAllPath(fs, "/renamed.txt")
	if err != nil || string(got) != "aaa" {
		t.Fatalf("renamed content = %q, %v", got, err)
	}
	// Rename an empty directory.
	if err := fs.Rename("/dir/sub", "/dir/sub2"); err != nil {
		t.Fatalf("Rename empty dir: %v", err)
	}
	if info, err := fs.Stat("/dir/sub2"); err != nil || !info.IsDir {
		t.Errorf("renamed dir = %+v, %v", info, err)
	}
	// Remove file and empty dir, then remount.
	if err := fs.Remove("/dir/z.txt"); err != nil {
		t.Fatalf("Remove file: %v", err)
	}
	if err := fs.Remove("/dir/sub2"); err != nil {
		t.Fatalf("Remove empty dir: %v", err)
	}
	mustWriteFile(t, fs, "/dir/extra", []byte("e"))
	if err := fs.Remove("/dir"); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Remove dir with remaining file = %v, want ErrNotEmpty", err)
	}
	if err := fs.Remove("/dir/extra"); err != nil {
		t.Fatalf("Remove /dir/extra: %v", err)
	}
	if err := fs.Remove("/dir"); err != nil {
		t.Fatalf("Remove empty dir: %v", err)
	}
	fs2 := remount(t, d, sectors)
	if _, err := fs2.Stat("/dir/z.txt"); !errors.Is(err, ErrNotExist) {
		t.Errorf("removed file came back: %v", err)
	}
	got, err = readAllPath(fs2, "/renamed.txt")
	if err != nil || string(got) != "aaa" {
		t.Fatalf("remount renamed = %q, %v", got, err)
	}
}

func TestNoSpaceAndReuse(t *testing.T) {
	// 8 sectors = superblock + 7 usable sectors. Empty files cost one
	// metadata sector each.
	const sectors = 8
	d, fs := newTestFS(t, sectors)
	for i := 0; i < 7; i++ {
		name := "/f" + string(rune('0'+i))
		f, err := fs.Open(name, O_WRONLY|O_CREATE)
		if err != nil {
			t.Fatalf("Open %s: %v", name, err)
		}
		f.Close()
	}
	if _, err := fs.Open("/full", O_WRONLY|O_CREATE); !errors.Is(err, ErrNoSpace) {
		t.Errorf("Open when full = %v, want ErrNoSpace", err)
	}
	if _, err := fs.Stat("/full"); !errors.Is(err, ErrNotExist) {
		t.Errorf("failed create left an entry: %v", err)
	}
	if err := fs.Remove("/f3"); err != nil {
		t.Fatalf("Remove /f3: %v", err)
	}
	f, err := fs.Open("/full", O_WRONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open after freeing a sector: %v", err)
	}
	f.Close()
	fs2 := remount(t, d, sectors)
	if _, err := fs2.Stat("/full"); err != nil {
		t.Errorf("remount /full = %v", err)
	}

	// A multi-chunk overwrite that does not fit fails without changing
	// the file or leaking sectors.
	const s2 = 6
	_, fs3 := newTestFS(t, s2)
	mustWriteFile(t, fs3, "/f", []byte("abc"))
	cap := int(testSec - dataHeaderSize)
	// Free sectors: 6 - 1 superblock - 1 meta - 1 data = 3. Writing three
	// chunks needs 3 data + 1 meta = 4.
	f2, err := fs3.Open("/f", O_WRONLY)
	if err != nil {
		t.Fatalf("Open /f: %v", err)
	}
	if _, err := f2.Write(pattern(3*cap, 5)); !errors.Is(err, ErrNoSpace) {
		t.Errorf("3-chunk write = %v, want ErrNoSpace", err)
	}
	f2.Close()
	got, err := readAllPath(fs3, "/f")
	if err != nil || string(got) != "abc" {
		t.Fatalf("failed write changed file: %q, %v", got, err)
	}
	// The failed write must have returned its allocated sectors: two
	// chunks need 2 data + 1 meta = 3 free and must now succeed.
	f3, err := fs3.Open("/f", O_WRONLY)
	if err != nil {
		t.Fatalf("Open /f again: %v", err)
	}
	if _, err := f3.Write(pattern(2*cap, 6)); err != nil {
		t.Fatalf("2-chunk write after rollback: %v", err)
	}
	f3.Close()
	got, err = readAllPath(fs3, "/f")
	if err != nil || len(got) != 2*cap {
		t.Fatalf("2-chunk content len=%d err=%v", len(got), err)
	}
}

func TestCorruptionDetection(t *testing.T) {
	const sectors = 32
	d, fs := newTestFS(t, sectors)
	mustWriteFile(t, fs, "/f", []byte("hello"))
	nd := fs.nodes["/f"]
	chunk := nd.chunks[0]
	base := d.clone()

	// Data sector header corruption variants all fail CRC/magic checks.
	muts := []struct {
		name string
		off  int
		val  byte
	}{
		{"magic", 0, 0x00},
		{"reserved", 6, 0x01},
		{"len", 5, 0xFF},
		{"crc", 8, 0x00},
	}
	for _, m := range muts {
		cd := base.clone()
		pos := int(chunk)*testSec + m.off
		cd.data[pos] ^= 0xFF
		if m.name == "reserved" {
			cd.data[pos] = m.val
		}
		cd.data[pos] ^= 0x5A // ensure a different byte
		fs2 := remount(t, cd, sectors)
		if _, err := readAllPath(fs2, "/f"); !errors.Is(err, ErrCorrupt) {
			t.Errorf("read with %s corrupted = %v, want ErrCorrupt", m.name, err)
		}
	}

	// Valid data sector with a shorter payload than the file size claims:
	// reading past its payload fails, and writing into the chunk fails in
	// readDataInto.
	short := base.clone()
	writeRawSector(short, chunk, rawData([]byte("hi")))
	fs2 := remount(t, short, sectors)
	f, err := fs2.Open("/f", O_RDONLY)
	if err != nil {
		t.Fatalf("Open short: %v", err)
	}
	b2 := make([]byte, 2)
	if n, err := f.Read(b2); err != nil || n != 2 || string(b2) != "hi" {
		t.Fatalf("Read short prefix = %d, %q, %v", n, b2, err)
	}
	if _, err := f.Seek(2, SeekStart); err != nil {
		t.Fatalf("Seek short: %v", err)
	}
	if _, err := f.Read(make([]byte, 1)); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Read past short payload = %v, want ErrCorrupt", err)
	}
	f.Close()
	wf, err := fs2.Open("/f", O_WRONLY)
	if err != nil {
		t.Fatalf("Open short write: %v", err)
	}
	if _, err := wf.Write([]byte("x")); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Write over short chunk = %v, want ErrCorrupt", err)
	}
	wf.Close()

	// Data sector whose payload is shorter than the chunk's logical length
	// also makes a full-chunk read fail.
	short0 := base.clone()
	writeRawSector(short0, chunk, rawData(nil))
	fs3 := remount(t, short0, sectors)
	if _, err := readAllPath(fs3, "/f"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("read empty-payload chunk = %v, want ErrCorrupt", err)
	}

	// Corrupting the live metadata record loses that entry on mount but
	// leaves other files intact.
	d2, fs4 := newTestFS(t, sectors)
	mustWriteFile(t, fs4, "/a", []byte("one"))
	mustWriteFile(t, fs4, "/b", []byte("two"))
	metaSector := fs4.nodes["/a"].meta
	cd := d2.clone()
	cd.data[int(metaSector)*testSec+metaHeaderSize+2] ^= 0xFF
	fs5 := remount(t, cd, sectors)
	if _, err := fs5.Stat("/a"); !errors.Is(err, ErrNotExist) {
		t.Errorf("corrupt meta entry still present: %v", err)
	}
	got, err := readAllPath(fs5, "/b")
	if err != nil || string(got) != "two" {
		t.Fatalf("unrelated file damaged: %q, %v", got, err)
	}

	// A metadata record referencing an out-of-range chunk is rejected on
	// mount rather than trusted.
	d3 := newMemDev(sectors*testSec, testSec)
	if err := Format(d3, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	writeRawSector(d3, 1, rawMeta(t, sectors, &metaRecord{seq: 1, op: opSetFile, path: "/bad", size: 3, chunks: []uint32{sectors + 5}}))
	fs6 := remount(t, d3, sectors)
	if _, err := fs6.Stat("/bad"); !errors.Is(err, ErrNotExist) {
		t.Errorf("record with out-of-range chunk accepted: %v", err)
	}

	// Two files referencing the same chunk sector are rejected on mount.
	d4 := newMemDev(sectors*testSec, testSec)
	if err := Format(d4, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	writeRawSector(d4, 1, rawMeta(t, sectors, &metaRecord{seq: 1, op: opSetFile, path: "/a", size: 3, chunks: []uint32{5}}))
	writeRawSector(d4, 2, rawMeta(t, sectors, &metaRecord{seq: 2, op: opSetFile, path: "/b", size: 3, chunks: []uint32{5}}))
	writeRawSector(d4, 5, rawData([]byte("abc")))
	if _, err := Mount(d4, 0, sectors*testSec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Mount(duplicate chunk reference) = %v, want ErrCorrupt", err)
	}

	// A file chunk pointing at a metadata sector is rejected on mount.
	d5 := newMemDev(sectors*testSec, testSec)
	if err := Format(d5, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	writeRawSector(d5, 1, rawMeta(t, sectors, &metaRecord{seq: 1, op: opSetFile, path: "/a", size: 3, chunks: []uint32{2}}))
	writeRawSector(d5, 2, rawMeta(t, sectors, &metaRecord{seq: 2, op: opSetDir, path: "/b"}))
	if _, err := Mount(d5, 0, sectors*testSec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Mount(chunk aliases metadata) = %v, want ErrCorrupt", err)
	}
}

func checkReadable(t *testing.T, fs *FS) {
	t.Helper()
	for p, nd := range fs.nodes {
		if nd.dir {
			continue
		}
		if _, err := readAllPath(fs, p); err != nil {
			t.Fatalf("file %s unreadable after recovery: %v", p, err)
		}
	}
}

// runCrashScenario injects a failure at every device call of op (both
// clean and torn writes/erases), then remounts and checks that the tree is
// a valid committed state (old, new, or a documented intermediate), that
// all files read back cleanly, and that the recovered filesystem can
// still allocate and persist a new file.
func runCrashScenario(t *testing.T, name string, sectors uint32,
	setup func(*FS), op func(*FS) error,
	valid func(*FS) bool, isOld func(*FS) bool, isNew func(*FS) bool) {
	t.Helper()
	base := newMemDev(sectors*testSec, testSec)
	if err := Format(base, 0, sectors*testSec); err != nil {
		t.Fatalf("%s: Format: %v", name, err)
	}
	fs0, err := Mount(base, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("%s: Mount: %v", name, err)
	}
	if setup != nil {
		setup(fs0)
	}
	base = base.clone()

	sawOld, sawNew := false, false
	for _, partial := range []bool{false, true} {
		for skip := 0; skip < 500; skip++ {
			d := base.clone()
			fs, err := Mount(d, 0, sectors*testSec)
			if err != nil {
				t.Fatalf("%s: Mount: %v", name, err)
			}
			d.failAt = d.calls + skip
			d.partial = partial
			opErr := op(fs)
			d.failAt = -1
			if opErr == nil {
				rm := remount(t, d, sectors)
				if !valid(rm) || !isNew(rm) {
					t.Fatalf("%s partial=%v skip=%d: op succeeded but state is not new", name, partial, skip)
				}
				sawNew = true
				break
			}
			rm, merr := Mount(d, 0, sectors*testSec)
			if merr != nil {
				t.Fatalf("%s partial=%v skip=%d: op error %v, remount failed: %v", name, partial, skip, opErr, merr)
			}
			if !valid(rm) {
				t.Fatalf("%s partial=%v skip=%d: recovered state invalid (op error %v)", name, partial, skip, opErr)
			}
			if isOld(rm) {
				sawOld = true
			}
			if isNew(rm) {
				sawNew = true
			}
			checkReadable(t, rm)

			// The recovered filesystem must still be able to allocate and
			// persist a new file without clobbering the recovered tree.
			pf, perr := rm.Open("/post", O_WRONLY|O_CREATE|O_TRUNC)
			if perr != nil {
				t.Fatalf("%s partial=%v skip=%d: create after recovery: %v", name, partial, skip, perr)
			}
			if _, perr := pf.Write([]byte("ok")); perr != nil {
				t.Fatalf("%s partial=%v skip=%d: write after recovery: %v", name, partial, skip, perr)
			}
			pf.Close()
			rm2 := remount(t, d, sectors)
			got, gerr := readAllPath(rm2, "/post")
			if gerr != nil || string(got) != "ok" {
				t.Fatalf("%s partial=%v skip=%d: /post after recovery = %q, %v", name, partial, skip, got, gerr)
			}
			checkReadable(t, rm2)
		}
	}
	if !sawOld || !sawNew {
		t.Fatalf("%s: sawOld=%v sawNew=%v, want both", name, sawOld, sawNew)
	}
}

func TestCrashSafety(t *testing.T) {
	const sectors = 32
	cap := int(testSec - dataHeaderSize)
	eq := func(fs *FS, path, want string) bool {
		got, err := readAllPath(fs, path)
		return err == nil && string(got) == want
	}
	missing := func(fs *FS, path string) bool {
		_, err := fs.Stat(path)
		return errors.Is(err, ErrNotExist)
	}

	t.Run("overwrite", func(t *testing.T) {
		runCrashScenario(t, "overwrite", sectors,
			func(fs *FS) {
				mustWriteFile(t, fs, "/f", []byte("OLD"))
				mustWriteFile(t, fs, "/keep", []byte("keep"))
			},
			func(fs *FS) error {
				f, err := fs.Open("/f", O_WRONLY)
				if err != nil {
					return err
				}
				if _, err := f.Write([]byte("NEW")); err != nil {
					f.Close()
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool {
				return eq(fs, "/keep", "keep") && (eq(fs, "/f", "OLD") || eq(fs, "/f", "NEW"))
			},
			func(fs *FS) bool { return eq(fs, "/f", "OLD") && eq(fs, "/keep", "keep") },
			func(fs *FS) bool { return eq(fs, "/f", "NEW") && eq(fs, "/keep", "keep") },
		)
	})

	t.Run("append", func(t *testing.T) {
		runCrashScenario(t, "append", sectors,
			func(fs *FS) { mustWriteFile(t, fs, "/f", []byte("abc")) },
			func(fs *FS) error {
				f, err := fs.Open("/f", O_WRONLY|O_APPEND)
				if err != nil {
					return err
				}
				if _, err := f.Write([]byte("def")); err != nil {
					f.Close()
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool { return eq(fs, "/f", "abc") || eq(fs, "/f", "abcdef") },
			func(fs *FS) bool { return eq(fs, "/f", "abc") },
			func(fs *FS) bool { return eq(fs, "/f", "abcdef") },
		)
	})

	t.Run("create", func(t *testing.T) {
		runCrashScenario(t, "create", sectors,
			func(fs *FS) { mustWriteFile(t, fs, "/keep", []byte("keep")) },
			func(fs *FS) error {
				f, err := fs.Open("/new", O_WRONLY|O_CREATE)
				if err != nil {
					return err
				}
				if _, err := f.Write([]byte("hi")); err != nil {
					f.Close()
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool {
				if !eq(fs, "/keep", "keep") {
					return false
				}
				if missing(fs, "/new") {
					return true
				}
				return eq(fs, "/new", "") || eq(fs, "/new", "hi")
			},
			func(fs *FS) bool { return missing(fs, "/new") },
			func(fs *FS) bool { return eq(fs, "/new", "hi") },
		)
	})

	t.Run("mkdir", func(t *testing.T) {
		runCrashScenario(t, "mkdir", sectors,
			nil,
			func(fs *FS) error { return fs.Mkdir("/d") },
			func(fs *FS) bool {
				if missing(fs, "/d") {
					return true
				}
				info, err := fs.Stat("/d")
				return err == nil && info.IsDir
			},
			func(fs *FS) bool { return missing(fs, "/d") },
			func(fs *FS) bool {
				info, err := fs.Stat("/d")
				return err == nil && info.IsDir
			},
		)
	})

	t.Run("rename", func(t *testing.T) {
		runCrashScenario(t, "rename", sectors,
			func(fs *FS) {
				mustWriteFile(t, fs, "/f", []byte("abc"))
				mustWriteFile(t, fs, "/keep", []byte("keep"))
			},
			func(fs *FS) error { return fs.Rename("/f", "/g") },
			func(fs *FS) bool {
				if !eq(fs, "/keep", "keep") {
					return false
				}
				old := eq(fs, "/f", "abc") && missing(fs, "/g")
				new := missing(fs, "/f") && eq(fs, "/g", "abc")
				return old || new
			},
			func(fs *FS) bool { return eq(fs, "/f", "abc") && missing(fs, "/g") && eq(fs, "/keep", "keep") },
			func(fs *FS) bool { return missing(fs, "/f") && eq(fs, "/g", "abc") && eq(fs, "/keep", "keep") },
		)
	})

	t.Run("remove", func(t *testing.T) {
		runCrashScenario(t, "remove", sectors,
			func(fs *FS) {
				mustWriteFile(t, fs, "/f", []byte("abc"))
				mustWriteFile(t, fs, "/keep", []byte("keep"))
			},
			func(fs *FS) error { return fs.Remove("/f") },
			func(fs *FS) bool {
				return eq(fs, "/keep", "keep") && (eq(fs, "/f", "abc") || missing(fs, "/f"))
			},
			func(fs *FS) bool { return eq(fs, "/f", "abc") && eq(fs, "/keep", "keep") },
			func(fs *FS) bool { return missing(fs, "/f") && eq(fs, "/keep", "keep") },
		)
	})

	t.Run("truncate", func(t *testing.T) {
		runCrashScenario(t, "truncate", sectors,
			func(fs *FS) { mustWriteFile(t, fs, "/f", []byte("abc")) },
			func(fs *FS) error {
				f, err := fs.Open("/f", O_WRONLY|O_TRUNC)
				if err != nil {
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool { return eq(fs, "/f", "abc") || eq(fs, "/f", "") },
			func(fs *FS) bool { return eq(fs, "/f", "abc") },
			func(fs *FS) bool { return eq(fs, "/f", "") },
		)
	})

	t.Run("overwrite-multichunk", func(t *testing.T) {
		oldData := pattern(2*cap+50, 11)
		newData := pattern(2*cap+50, 29)
		runCrashScenario(t, "overwrite-multichunk", sectors,
			func(fs *FS) {
				mustWriteFile(t, fs, "/f", oldData)
				mustWriteFile(t, fs, "/keep", []byte("keep"))
			},
			func(fs *FS) error {
				f, err := fs.Open("/f", O_WRONLY)
				if err != nil {
					return err
				}
				if _, err := f.Write(newData); err != nil {
					f.Close()
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool {
				if !eq(fs, "/keep", "keep") {
					return false
				}
				return eq(fs, "/f", string(oldData)) || eq(fs, "/f", string(newData))
			},
			func(fs *FS) bool { return eq(fs, "/f", string(oldData)) && eq(fs, "/keep", "keep") },
			func(fs *FS) bool { return eq(fs, "/f", string(newData)) && eq(fs, "/keep", "keep") },
		)
	})

	t.Run("append-multichunk", func(t *testing.T) {
		first := pattern(cap, 3)
		second := pattern(cap, 17)
		runCrashScenario(t, "append-multichunk", sectors,
			func(fs *FS) { mustWriteFile(t, fs, "/f", first) },
			func(fs *FS) error {
				f, err := fs.Open("/f", O_WRONLY|O_APPEND)
				if err != nil {
					return err
				}
				if _, err := f.Write(second); err != nil {
					f.Close()
					return err
				}
				return f.Close()
			},
			func(fs *FS) bool {
				return eq(fs, "/f", string(first)) || eq(fs, "/f", string(first)+string(second))
			},
			func(fs *FS) bool { return eq(fs, "/f", string(first)) },
			func(fs *FS) bool { return eq(fs, "/f", string(first)+string(second)) },
		)
	})

	t.Run("rename-dir", func(t *testing.T) {
		runCrashScenario(t, "rename-dir", sectors,
			func(fs *FS) { fs.Mkdir("/d") },
			func(fs *FS) error { return fs.Rename("/d", "/e") },
			func(fs *FS) bool {
				_, errD := fs.Stat("/d")
				_, errE := fs.Stat("/e")
				old := errD == nil && errors.Is(errE, ErrNotExist)
				new := errors.Is(errD, ErrNotExist) && errE == nil
				return old || new
			},
			func(fs *FS) bool {
				_, errD := fs.Stat("/d")
				_, errE := fs.Stat("/e")
				return errD == nil && errors.Is(errE, ErrNotExist)
			},
			func(fs *FS) bool {
				_, errD := fs.Stat("/d")
				_, errE := fs.Stat("/e")
				return errors.Is(errD, ErrNotExist) && errE == nil
			},
		)
	})

	t.Run("remove-dir", func(t *testing.T) {
		runCrashScenario(t, "remove-dir", sectors,
			func(fs *FS) { fs.Mkdir("/d") },
			func(fs *FS) error { return fs.Remove("/d") },
			func(fs *FS) bool {
				_, err := fs.Stat("/d")
				return err == nil || errors.Is(err, ErrNotExist)
			},
			func(fs *FS) bool {
				_, err := fs.Stat("/d")
				return err == nil
			},
			func(fs *FS) bool {
				_, err := fs.Stat("/d")
				return errors.Is(err, ErrNotExist)
			},
		)
	})
}

func TestWriteErrorInjection(t *testing.T) {
	const sectors = 24
	cap := int(testSec - dataHeaderSize)
	base := newMemDev(sectors*testSec, testSec)
	if err := Format(base, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs0, err := Mount(base, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	mustWriteFile(t, fs0, "/f", []byte("abc"))
	base = base.clone()

	// Every device call of a 2-chunk write can fail; the old file must
	// survive and the FS must stay usable.
	for skip := 0; skip < 200; skip++ {
		d := base.clone()
		fs, err := Mount(d, 0, sectors*testSec)
		if err != nil {
			t.Fatalf("Mount: %v", err)
		}
		d.failAt = d.calls + skip
		f, err := fs.Open("/f", O_WRONLY)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		_, werr := f.Write(pattern(2*cap, 7))
		f.Close()
		d.failAt = -1
		if werr == nil {
			// Past the end of the operation: the write committed.
			rm := remount(t, d, sectors)
			got, gerr := readAllPath(rm, "/f")
			if gerr != nil || len(got) != 2*cap {
				t.Fatalf("skip=%d: committed write unreadable: len=%d err=%v", skip, len(got), gerr)
			}
			break
		}
		rm := remount(t, d, sectors)
		got, gerr := readAllPath(rm, "/f")
		if gerr != nil {
			t.Fatalf("skip=%d: old file unreadable: %v", skip, gerr)
		}
		if string(got) != "abc" && len(got) != 2*cap {
			t.Fatalf("skip=%d: unexpected recovered content len=%d", skip, len(got))
		}
		if len(got) == 2*cap {
			// The metadata write committed and a later cleanup failed. The
			// live chunks must stay reserved in this mounted FS so later
			// allocations cannot overwrite them.
			for _, c := range fs.nodes["/f"].chunks {
				if !fs.used[c] {
					t.Fatalf("skip=%d: cleanup failure freed live chunk %d", skip, c)
				}
			}
		}
		// A subsequent write must succeed and persist.
		wf, err := rm.Open("/f", O_WRONLY)
		if err != nil {
			t.Fatalf("skip=%d: Open after failure: %v", skip, err)
		}
		if _, err := wf.Write([]byte("ok")); err != nil {
			t.Fatalf("skip=%d: Write after failure: %v", skip, err)
		}
		wf.Close()
		rm2 := remount(t, d, sectors)
		got, gerr = readAllPath(rm2, "/f")
		if gerr != nil || len(got) < 2 || string(got[:2]) != "ok" {
			t.Fatalf("skip=%d: write after recovery = %q, %v", skip, got, gerr)
		}
	}
}

func TestRemoveAfterCleanupFailure(t *testing.T) {
	const sectors = 24
	cap := int(testSec - dataHeaderSize)
	base := newMemDev(sectors*testSec, testSec)
	if err := Format(base, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs0, err := Mount(base, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	mustWriteFile(t, fs0, "/f", []byte("abc"))
	base = base.clone()

	// Find the device call that fails cleanup after the metadata write
	// committed, leaving stale older records on flash.
	for skip := 0; skip < 200; skip++ {
		d := base.clone()
		fs, err := Mount(d, 0, sectors*testSec)
		if err != nil {
			t.Fatalf("Mount: %v", err)
		}
		d.failAt = d.calls + skip
		f, err := fs.Open("/f", O_WRONLY)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		_, werr := f.Write(pattern(2*cap, 7))
		f.Close()
		d.failAt = -1
		if werr == nil {
			break
		}
		// Probe a clone so the remount's cleanup does not erase the stale
		// records left by the failed cleanup in d.
		probe := d.clone()
		rm := remount(t, probe, sectors)
		got, gerr := readAllPath(rm, "/f")
		if gerr != nil || len(got) != 2*cap {
			continue
		}
		// Remove must clear the stale records before erasing the current
		// one, so the deleted path cannot come back on replay.
		if err := fs.Remove("/f"); err != nil {
			t.Fatalf("skip=%d: Remove: %v", skip, err)
		}
		rm2 := remount(t, d, sectors)
		if _, gerr := readAllPath(rm2, "/f"); !errors.Is(gerr, ErrNotExist) {
			t.Fatalf("skip=%d: /f after Remove = %v, want ErrNotExist", skip, gerr)
		}
		return
	}
	t.Fatal("no cleanup-failure point found")
}

func TestWearSpreadAndOffsetPartition(t *testing.T) {
	// Allocation rotates through free sectors so repeated overwrites do
	// not hammer the same sectors.
	const sectors = 16
	_, fs := newTestFS(t, sectors)
	mustWriteFile(t, fs, "/f", []byte("x"))
	metaSeen := map[uint32]bool{}
	chunkSeen := map[uint32]bool{}
	for i := 0; i < 12; i++ {
		mustWriteFile(t, fs, "/f", []byte("x"))
		nd := fs.nodes["/f"]
		metaSeen[nd.meta] = true
		chunkSeen[nd.chunks[0]] = true
	}
	if len(metaSeen) < 2 || len(chunkSeen) < 2 {
		t.Errorf("allocator did not rotate: meta=%v chunks=%v", metaSeen, chunkSeen)
	}
	used := 0
	for _, u := range fs.used {
		if u {
			used++
		}
	}
	if used != 3 {
		t.Errorf("used sectors = %d, want 3 (superblock+meta+chunk)", used)
	}

	// Format and mount a partition at a non-zero offset; bytes outside the
	// partition must stay untouched.
	const total = 48
	d := newMemDev(total*testSec, testSec)
	for i := range d.data {
		d.data[i] = 0xA5
	}
	const off = 8 * testSec
	const size = 16 * testSec
	if err := Format(d, off, size); err != nil {
		t.Fatalf("Format(offset): %v", err)
	}
	fs2, err := Mount(d, off, size)
	if err != nil {
		t.Fatalf("Mount(offset): %v", err)
	}
	mustWriteFile(t, fs2, "/p", []byte("partition"))
	fs3, err := Mount(d, off, size)
	if err != nil {
		t.Fatalf("remount offset: %v", err)
	}
	got, err := readAllPath(fs3, "/p")
	if err != nil || string(got) != "partition" {
		t.Fatalf("offset partition content = %q, %v", got, err)
	}
	for i := 0; i < int(off); i++ {
		if d.data[i] != 0xA5 {
			t.Fatalf("byte %d before partition modified", i)
		}
	}
	for i := int(off + size); i < len(d.data); i++ {
		if d.data[i] != 0xA5 {
			t.Fatalf("byte %d after partition modified", i)
		}
	}
}

func TestOpenFlagsAndSmallEdges(t *testing.T) {
	const sectors = 16
	_, fs := newTestFS(t, sectors)

	// O_CREATE|O_RDONLY creates the file and returns a readable handle.
	f, err := fs.Open("/ro", O_RDONLY|O_CREATE)
	if err != nil {
		t.Fatalf("Open create read-only: %v", err)
	}
	if data, err := readAll(f); err != nil || len(data) != 0 {
		t.Fatalf("empty read = %q, %v", data, err)
	}
	if _, err := f.Write([]byte("x")); !errors.Is(err, ErrNotWritable) {
		t.Errorf("Write on O_RDONLY|O_CREATE = %v, want ErrNotWritable", err)
	}
	f.Close()

	// Opening a directory with O_CREATE still reports ErrIsDir.
	if err := fs.Mkdir("/d"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := fs.Open("/d", O_RDONLY|O_CREATE); !errors.Is(err, ErrIsDir) {
		t.Errorf("Open dir with O_CREATE = %v, want ErrIsDir", err)
	}

	// File.Stat on a renamed open handle follows the new name.
	wf, err := fs.Open("/ro", O_RDWR)
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	if _, err := wf.Write([]byte("abc")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := fs.Rename("/ro", "/moved"); err != nil {
		t.Fatalf("Rename open file: %v", err)
	}
	if info, err := wf.Stat(); err != nil || info.Name != "/moved" || info.Size != 3 {
		t.Errorf("Stat after rename = %+v, %v", info, err)
	}
	if pos, err := wf.Seek(0, SeekStart); err != nil || pos != 0 {
		t.Errorf("Seek after rename = %d, %v", pos, err)
	}
	buf := make([]byte, 3)
	if n, err := wf.Read(buf); err != nil || n != 3 || string(buf) != "abc" {
		t.Errorf("Read after rename = %d, %q, %v", n, buf, err)
	}
	wf.Close()

	// Writing with an out-of-range negative position is rejected.
	nf, err := fs.Open("/moved", O_WRONLY)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	nf.pos = -1
	if _, err := nf.Write([]byte("x")); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("Write at negative pos = %v, want ErrInvalidArg", err)
	}
	nf.Close()

	// File whose size says more chunks than the chunk list holds.
	mustWriteFile(t, fs, "/trunc", []byte("hello"))
	nd := fs.nodes["/trunc"]
	nd.chunks = nil // corrupt the in-memory view to hit the bounds check
	rf, err := fs.Open("/trunc", O_RDONLY)
	if err != nil {
		t.Fatalf("Open trunc: %v", err)
	}
	if _, err := rf.Read(make([]byte, 1)); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Read with short chunk list = %v, want ErrCorrupt", err)
	}
	rf.Close()
}

func TestParseMetaExtraShapes(t *testing.T) {
	const sectors = 16
	// A sparse file with chunk id 0 parses and mounts as holes.
	d := newMemDev(sectors*testSec, testSec)
	if err := Format(d, 0, sectors*testSec); err != nil {
		t.Fatalf("Format: %v", err)
	}
	cap := uint32(testSec - dataHeaderSize)
	writeRawSector(d, 1, rawMeta(t, sectors, &metaRecord{
		seq: 1, op: opSetFile, path: "/hole", size: 2*cap + 1, chunks: []uint32{0, 0, 0},
	}))
	fs, err := Mount(d, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	got, err := readAllPath(fs, "/hole")
	if err != nil || len(got) != int(2*cap+1) {
		t.Fatalf("hole read len=%d err=%v", len(got), err)
	}
	for _, b := range got {
		if b != 0 {
			t.Fatalf("hole byte %#x, want 0", b)
		}
	}
	// Duplicate sequence numbers order deterministically by sector.
	writeRawSector(d, 2, rawMeta(t, sectors, &metaRecord{seq: 2, op: opSetDir, path: "/x"}))
	writeRawSector(d, 3, rawMeta(t, sectors, &metaRecord{seq: 2, op: opSetDir, path: "/y"}))
	fs2, err := Mount(d, 0, sectors*testSec)
	if err != nil {
		t.Fatalf("Mount dup seq: %v", err)
	}
	if _, err := fs2.Stat("/x"); err != nil {
		t.Errorf("Stat /x: %v", err)
	}
	if _, err := fs2.Stat("/y"); err != nil {
		t.Errorf("Stat /y: %v", err)
	}
	// A path longer than MaxPathLen is rejected by the parser.
	long := make([]byte, 2+MaxPathLen)
	putLe16(long[0:2], MaxPathLen)
	for i := 0; i < MaxPathLen; i++ {
		long[2+i] = 'p'
	}
	long[2] = '/'
	buf := make([]byte, testSec)
	for i := range buf {
		buf[i] = 0xFF
	}
	putLe32(buf[0:4], metaMagic)
	putLe32(buf[4:8], 3)
	putLe16(buf[8:10], uint16(len(long)))
	buf[10] = opSetDir
	c := crc32Update(0xFFFFFFFF, buf[0:12])
	c = crc32Update(c, long)
	putLe32(buf[12:16], ^c)
	copy(buf[metaHeaderSize:], long)
	if _, ok := parseMeta(buf, 1, testSec, sectors); ok {
		t.Error("parseMeta accepted over-long path")
	}
}
