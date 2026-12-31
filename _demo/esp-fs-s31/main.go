// esp-fs-s31: bare-metal ESP32-S31 flash filesystem persistence probe.
//
// The program uses a 1 MiB partition at flash offset 0x200000 (well past
// the app image at 0x10000) and runs a multi-boot sequence over pkg/esp/fs:
//
//	boot 1: format, create tree, write small and 160 KiB files, rename/remove
//	boot 2: remount, verify byte-for-byte, overwrite and rename again
//	boot 3: remount, verify, remove the large file and its directory
//	boot 4+: remount, verify the delete persisted
//
// Reset the board (or use esptool --after hard-reset) between boots.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/fs"
)

const (
	// Fallback range used when the partition table has no "storage" entry.
	partOffset = 0x200000
	partSize   = 0x100000
	partLabel  = "storage"
	bigSize    = 160 * 1024
)

// mountStorage prefers the partition table's "storage" entry and falls back
// to the fixed range when the board's partition table does not define one.
func mountStorage(dev fs.Device) (*fs.FS, error) {
	fsys, err := fs.MountPartition(dev, partLabel)
	if err == fs.ErrPartitionNotFound {
		return fs.Mount(dev, partOffset, partSize)
	}
	return fsys, err
}

func formatStorage(dev fs.Device) error {
	err := fs.FormatPartition(dev, partLabel)
	if err == fs.ErrPartitionNotFound {
		return fs.Format(dev, partOffset, partSize)
	}
	return err
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func atoi(s string) int {
	if len(s) == 0 {
		return -1
	}
	v := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return -1
		}
		v = v*10 + int(s[i]-'0')
	}
	return v
}

func patternByte(i int) byte {
	return byte(i*7 + i/251 + 0x5a)
}

func writeSmall(fsys *fs.FS, path, content string) error {
	f, err := fsys.Open(path, fs.O_WRONLY|fs.O_CREATE|fs.O_TRUNC)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func readSmall(fsys *fs.FS, path string) (string, error) {
	f, err := fsys.Open(path, fs.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var out []byte
	buf := make([]byte, 256)
	for {
		n, err := f.Read(buf)
		out = append(out, buf[:n]...)
		if err == fs.ErrEOF {
			return string(out), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func writeBig(fsys *fs.FS, path string) error {
	f, err := fsys.Open(path, fs.O_WRONLY|fs.O_CREATE|fs.O_TRUNC)
	if err != nil {
		return err
	}
	buf := make([]byte, 4096)
	for off := 0; off < bigSize; off += len(buf) {
		n := len(buf)
		if off+n > bigSize {
			n = bigSize - off
		}
		for i := 0; i < n; i++ {
			buf[i] = patternByte(off + i)
		}
		if _, err := f.Write(buf[:n]); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

func verifyBig(fsys *fs.FS, path string) error {
	f, err := fsys.Open(path, fs.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 4096)
	off := 0
	for {
		n, err := f.Read(buf)
		for i := 0; i < n; i++ {
			if buf[i] != patternByte(off+i) {
				return fs.ErrCorrupt
			}
		}
		off += n
		if err == fs.ErrEOF {
			if off != bigSize {
				return fs.ErrCorrupt
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func expectMissing(fsys *fs.FS, path string) bool {
	_, err := fsys.Stat(path)
	return err == fs.ErrNotExist
}

func main() {
	println("esp-fs-s31: flash filesystem persistence probe")
	dev := fs.DefaultDevice()
	if dev == nil {
		println("FAIL: no flash device")
		return
	}
	println("partition: label=storage (fallback offset=0x200000 size=0x100000)")

	fsys, err := mountStorage(dev)
	if err == fs.ErrNotFormatted {
		println("partition not formatted: formatting")
		if err := formatStorage(dev); err != nil {
			println("FAIL Format: " + err.Error())
			return
		}
		fsys, err = mountStorage(dev)
	}
	if err != nil {
		println("FAIL Mount: " + err.Error())
		return
	}

	boot := 0
	if content, err := readSmall(fsys, "/boot.count"); err == nil {
		boot = atoi(content)
	} else if err != fs.ErrNotExist {
		println("FAIL read boot.count: " + err.Error())
		return
	}
	boot++
	if err := writeSmall(fsys, "/boot.count", itoa(boot)); err != nil {
		println("FAIL write boot.count: " + err.Error())
		return
	}
	println("boot=" + itoa(boot))

	switch boot {
	case 1:
		boot1(fsys)
	case 2:
		boot2(fsys)
	case 3:
		boot3(fsys)
	default:
		boot4(fsys, boot)
	}
}

func boot1(fsys *fs.FS) {
	if err := fsys.Mkdir("/dir"); err != nil {
		println("FAIL Mkdir /dir: " + err.Error())
		return
	}
	if err := fsys.Mkdir("/dir/sub"); err != nil {
		println("FAIL Mkdir /dir/sub: " + err.Error())
		return
	}
	if err := writeSmall(fsys, "/dir/hello.txt", "hello llgo fs\n"); err != nil {
		println("FAIL write hello.txt: " + err.Error())
		return
	}
	if err := writeBig(fsys, "/dir/sub/big.bin"); err != nil {
		println("FAIL write big.bin: " + err.Error())
		return
	}
	if err := verifyBig(fsys, "/dir/sub/big.bin"); err != nil {
		println("FAIL verify big.bin: " + err.Error())
		return
	}
	if err := writeSmall(fsys, "/tmp.txt", "remove me"); err != nil {
		println("FAIL write tmp.txt: " + err.Error())
		return
	}
	if err := fsys.Remove("/tmp.txt"); err != nil {
		println("FAIL Remove tmp.txt: " + err.Error())
		return
	}
	if err := fsys.Rename("/dir/hello.txt", "/dir/hi.txt"); err != nil {
		println("FAIL Rename: " + err.Error())
		return
	}
	if content, err := readSmall(fsys, "/dir/hi.txt"); err != nil {
		println("FAIL read hi.txt: " + err.Error())
		return
	} else if content != "hello llgo fs\n" {
		println("FAIL read hi.txt: wrong content")
		return
	}
	if !expectMissing(fsys, "/tmp.txt") || !expectMissing(fsys, "/dir/hello.txt") {
		println("FAIL removed/renamed path still exists")
		return
	}
	entries, err := fsys.ReadDir("/dir")
	if err != nil || len(entries) != 2 || entries[0].Name != "hi.txt" || !entries[1].IsDir {
		println("FAIL ReadDir /dir")
		return
	}
	info, err := fsys.Stat("/dir/sub/big.bin")
	if err != nil || info.Size != bigSize || info.IsDir {
		println("FAIL Stat big.bin")
		return
	}
	println("BOOT1 PASS: wrote small file + " + itoa(bigSize) + "B big file, renamed/removed")
}

func boot2(fsys *fs.FS) {
	content, err := readSmall(fsys, "/dir/hi.txt")
	if err != nil {
		println("FAIL boot2 read hi.txt: " + err.Error())
		return
	}
	if content != "hello llgo fs\n" {
		println("FAIL boot2 read hi.txt: wrong content")
		return
	}
	if err := verifyBig(fsys, "/dir/sub/big.bin"); err != nil {
		println("FAIL boot2 verify big.bin: " + err.Error())
		return
	}
	if !expectMissing(fsys, "/tmp.txt") {
		println("FAIL boot2 tmp.txt came back")
		return
	}
	if err := writeSmall(fsys, "/dir/hi.txt", "second boot\n"); err != nil {
		println("FAIL boot2 overwrite hi.txt: " + err.Error())
		return
	}
	if err := writeSmall(fsys, "/dir/gone.txt", "bye"); err != nil {
		println("FAIL boot2 write gone.txt: " + err.Error())
		return
	}
	if err := fsys.Remove("/dir/gone.txt"); err != nil {
		println("FAIL boot2 Remove gone.txt: " + err.Error())
		return
	}
	if err := fsys.Rename("/dir/hi.txt", "/dir/final.txt"); err != nil {
		println("FAIL boot2 Rename: " + err.Error())
		return
	}
	if content, err := readSmall(fsys, "/dir/final.txt"); err != nil {
		println("FAIL boot2 read final.txt: " + err.Error())
		return
	} else if content != "second boot\n" {
		println("FAIL boot2 read final.txt: wrong content")
		return
	}
	if !expectMissing(fsys, "/dir/hi.txt") || !expectMissing(fsys, "/dir/gone.txt") {
		println("FAIL boot2 old paths still exist")
		return
	}
	println("BOOT2 PASS: remounted, verified 160KiB file, overwrote + renamed")
}

func boot3(fsys *fs.FS) {
	content, err := readSmall(fsys, "/dir/final.txt")
	if err != nil {
		println("FAIL boot3 read final.txt: " + err.Error())
		return
	}
	if content != "second boot\n" {
		println("FAIL boot3 read final.txt: wrong content")
		return
	}
	if err := verifyBig(fsys, "/dir/sub/big.bin"); err != nil {
		println("FAIL boot3 verify big.bin: " + err.Error())
		return
	}
	if !expectMissing(fsys, "/dir/hi.txt") || !expectMissing(fsys, "/dir/gone.txt") {
		println("FAIL boot3 removed files came back")
		return
	}
	if err := fsys.Remove("/dir/sub/big.bin"); err != nil {
		println("FAIL boot3 Remove big.bin: " + err.Error())
		return
	}
	if err := fsys.Remove("/dir/sub"); err != nil {
		println("FAIL boot3 Remove /dir/sub: " + err.Error())
		return
	}
	if !expectMissing(fsys, "/dir/sub/big.bin") || !expectMissing(fsys, "/dir/sub") {
		println("FAIL boot3 delete did not stick")
		return
	}
	println("BOOT3 PASS: remounted, verified updated tree, removed big file + dir")
}

func boot4(fsys *fs.FS, boot int) {
	content, err := readSmall(fsys, "/dir/final.txt")
	if err != nil {
		println("FAIL boot4 read final.txt: " + err.Error())
		return
	}
	if content != "second boot\n" {
		println("FAIL boot4 read final.txt: wrong content")
		return
	}
	if !expectMissing(fsys, "/dir/sub") || !expectMissing(fsys, "/dir/sub/big.bin") ||
		!expectMissing(fsys, "/dir/hi.txt") || !expectMissing(fsys, "/tmp.txt") {
		println("FAIL boot4 removed paths came back")
		return
	}
	entries, err := fsys.ReadDir("/dir")
	if err != nil || len(entries) != 1 || entries[0].Name != "final.txt" {
		println("FAIL boot4 ReadDir /dir")
		return
	}
	println("BOOT4 PASS: delete persisted across reset (boot=" + itoa(boot) + ")")
	println("esp-fs-s31: done")
}
