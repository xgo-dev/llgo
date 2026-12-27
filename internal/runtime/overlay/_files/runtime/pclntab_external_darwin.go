//go:build llgo && darwin && !freestanding

package runtime

import "unsafe"

const (
	darwinExtORdOnly   int32  = 0x0
	darwinExtONonBlock int32  = 0x4
	darwinExtOCloExec  int32  = 0x1000000
	darwinExtSIFMT     uint16 = 0xf000
	darwinExtSIFREG    uint16 = 0x8000
)

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtOpen C.open
func darwinExtOpen(path *byte, flags int32, __llgo_va_list ...any) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtRead C.read
func darwinExtRead(fd int32, buf unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinExtClose C.close
func darwinExtClose(fd int32) int32

func rtExtExePath(dst *byte, capLen int) int {
	if dst == nil || capLen <= 1 {
		return -1
	}
	sz := uint32(capLen)
	if darwinNSGetExecutablePath(unsafe.Pointer(dst), &sz) != 0 {
		return -1
	}
	n := 0
	for n < capLen && *(*byte)(unsafe.Add(unsafe.Pointer(dst), uintptr(n))) != 0 {
		n++
	}
	if n == 0 || n >= capLen {
		return -1
	}
	return n
}

func rtExtOpenNonBlock(path *byte) int32 {
	return darwinExtOpen(path, darwinExtORdOnly|darwinExtONonBlock|darwinExtOCloExec, int32(0))
}

func rtExtRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	return darwinExtRead(fd, buf, n)
}

func rtExtClose(fd int32) {
	_ = darwinExtClose(fd)
}

// rtExtFstatRegMeta verifies fd refers to a regular file and returns its byte
// size, permission mode, and owner UID. macOS 64-bit struct stat is 144 bytes
// with st_mode (uint16) at offset 4, st_uid (uint32) at offset 16, and st_size
// (int64) at offset 96 on both arm64 and amd64 ($INODE64).
func rtExtFstatRegMeta(fd int32) (int64, uint32, uint32, bool) {
	var st [144]byte
	if darwinExtFstat(fd, unsafe.Pointer(&st[0])) != 0 {
		return 0, 0, 0, false
	}
	mode := *(*uint16)(unsafe.Pointer(&st[4]))
	if mode&darwinExtSIFMT != darwinExtSIFREG {
		return 0, 0, 0, false
	}
	uid := *(*uint32)(unsafe.Pointer(&st[16]))
	sz := *(*int64)(unsafe.Pointer(&st[96]))
	return sz, uint32(mode), uid, true
}

const (
	darwinMachOMagic64 uint32 = 0xfeedfacf
	darwinMachOLCUUID  uint32 = 0x1b
)

type darwinExtReader struct {
	fd  int32
	pos uintptr
	end uintptr
	buf [4096]byte
}

func (r *darwinExtReader) read(dst unsafe.Pointer, n uintptr) bool {
	var copied uintptr
	for copied < n {
		if r.pos == r.end {
			got := rtExtRead(r.fd, unsafe.Pointer(&r.buf[0]), uintptr(len(r.buf)))
			if got <= 0 {
				return false
			}
			r.pos = 0
			r.end = uintptr(got)
		}
		avail := r.end - r.pos
		take := n - copied
		if take > avail {
			take = avail
		}
		memmove(unsafe.Add(dst, copied), unsafe.Add(unsafe.Pointer(&r.buf[0]), r.pos), take)
		r.pos += take
		copied += take
	}
	return true
}

func (r *darwinExtReader) skip(n uintptr) bool {
	for n > 0 {
		if r.pos == r.end {
			got := rtExtRead(r.fd, unsafe.Pointer(&r.buf[0]), uintptr(len(r.buf)))
			if got <= 0 {
				return false
			}
			r.pos = 0
			r.end = uintptr(got)
		}
		avail := r.end - r.pos
		take := n
		if take > avail {
			take = avail
		}
		r.pos += take
		n -= take
	}
	return true
}

// rtExtReadBinaryBuildID reads the 16-byte Mach-O LC_UUID from the executable
// header and load commands (typically a single 4 KiB read, zero full-file hash).
func rtExtReadBinaryBuildID(fd int32, fpKind uint32, out *[32]byte) bool {
	if fpKind != extPCLNFPMachOUUID {
		return false
	}
	var r darwinExtReader
	r.fd = fd
	var hdr [32]byte
	if !r.read(unsafe.Pointer(&hdr[0]), 32) {
		return false
	}
	hBase := uintptr(unsafe.Pointer(&hdr[0]))
	if extReadU32LE(hBase+0) != darwinMachOMagic64 {
		return false
	}
	ncmds := extReadU32LE(hBase + 16)
	sizeofcmds := extReadU32LE(hBase + 20)
	if ncmds == 0 || ncmds > 4096 || sizeofcmds < 24 || sizeofcmds > 1<<20 {
		return false
	}
	var consumed uint32
	for i := uint32(0); i < ncmds && consumed+8 <= sizeofcmds; i++ {
		var lc [8]byte
		if !r.read(unsafe.Pointer(&lc[0]), 8) {
			return false
		}
		lBase := uintptr(unsafe.Pointer(&lc[0]))
		cmd := extReadU32LE(lBase + 0)
		cmdsize := extReadU32LE(lBase + 4)
		if cmdsize < 8 || cmdsize > sizeofcmds-consumed {
			return false
		}
		consumed += cmdsize
		if cmd == darwinMachOLCUUID && cmdsize == 24 {
			if !r.read(unsafe.Pointer(out), 16) {
				return false
			}
			memclrNoHeapPointers(unsafe.Add(unsafe.Pointer(out), 16), 16)
			return true
		}
		if !r.skip(uintptr(cmdsize - 8)) {
			return false
		}
	}
	return false
}
