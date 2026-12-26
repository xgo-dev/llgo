//go:build llgo && linux && (amd64 || arm64) && !freestanding

package runtime

import "unsafe"

const (
	linuxExtATFdCwd   uintptr = ^uintptr(99) // -100
	linuxExtORdOnly   uintptr = 0x0
	linuxExtONonBlock uintptr = 0x800
	linuxExtOCloExec  uintptr = 0x80000
	linuxExtSIFMT     uint32  = 0xf000
	linuxExtSIFREG    uint32  = 0x8000
)

var linuxProcSelfExe = [15]byte{'/', 'p', 'r', 'o', 'c', '/', 's', 'e', 'l', 'f', '/', 'e', 'x', 'e', 0}

func rtExtExePath(dst *byte, capLen int) int {
	if dst == nil || capLen <= 1 {
		return -1
	}
	r := rawSyscall5(sysNrExtReadlinkat, linuxExtATFdCwd, uintptr(unsafe.Pointer(&linuxProcSelfExe[0])), uintptr(unsafe.Pointer(dst)), uintptr(capLen-1), 0)
	if linuxSyscallErr(r) || r == 0 || int(r) >= capLen {
		return -1
	}
	*(*byte)(unsafe.Add(unsafe.Pointer(dst), r)) = 0
	return int(r)
}

func rtExtOpenNonBlock(path *byte) int32 {
	r := rawSyscall5(sysNrExtOpenat, linuxExtATFdCwd, uintptr(unsafe.Pointer(path)), linuxExtORdOnly|linuxExtONonBlock|linuxExtOCloExec, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int32(r)
}

func rtExtRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	r := rawSyscall5(sysNrExtRead, uintptr(fd), uintptr(buf), n, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int(r)
}

func rtExtClose(fd int32) {
	rawSyscall5(sysNrClose, uintptr(fd), 0, 0, 0, 0)
}

func rtExtFstatRegMeta(fd int32) (int64, uint32, uint32, bool) {
	var st [144]byte
	r := rawSyscall5(sysNrExtFstat, uintptr(fd), uintptr(unsafe.Pointer(&st[0])), 0, 0, 0)
	if linuxSyscallErr(r) {
		return 0, 0, 0, false
	}
	mode := *(*uint32)(unsafe.Pointer(&st[linuxExtStatModeOff]))
	if mode&linuxExtSIFMT != linuxExtSIFREG {
		return 0, 0, 0, false
	}
	uid := *(*uint32)(unsafe.Pointer(&st[linuxExtStatUIDOff]))
	sz := *(*int64)(unsafe.Pointer(&st[linuxExtStatSizeOff]))
	return sz, mode, uid, true
}

func rtExtPread(fd int32, buf unsafe.Pointer, n uintptr, off uint64) int {
	r := rawSyscall5(sysNrExtPread64, uintptr(fd), uintptr(buf), n, uintptr(off), 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int(r)
}

func rtExtPreadFull(fd int32, dst unsafe.Pointer, total uintptr, off uint64) bool {
	var got uintptr
	for got < total {
		n := rtExtPread(fd, unsafe.Add(dst, got), total-got, off+uint64(got))
		if n <= 0 {
			return false
		}
		got += uintptr(n)
	}
	return true
}

// rtExtReadBinaryBuildID reads the ELF NT_GNU_BUILD_ID from PT_NOTE program
// headers using pread64 in O(1) I/O without scanning the full executable.
func rtExtReadBinaryBuildID(fd int32, fpKind uint32, out *[32]byte) bool {
	if fpKind != extPCLNFPELFBuildID {
		return false
	}
	var ehdr [64]byte
	if !rtExtPreadFull(fd, unsafe.Pointer(&ehdr[0]), 64, 0) {
		return false
	}
	if ehdr[0] != 0x7f || ehdr[1] != 'E' || ehdr[2] != 'L' || ehdr[3] != 'F' || ehdr[4] != 2 || ehdr[5] != 1 {
		return false
	}
	eBase := uintptr(unsafe.Pointer(&ehdr[0]))
	phoff := extReadU64LE(eBase + 32)
	phentsize := uint32(ehdr[54]) | uint32(ehdr[55])<<8
	phnum := uint32(ehdr[56]) | uint32(ehdr[57])<<8
	if phentsize != 56 || phnum == 0 || phnum > 256 || phoff < 64 {
		return false
	}
	for i := uint32(0); i < phnum; i++ {
		var phdr [56]byte
		if !rtExtPreadFull(fd, unsafe.Pointer(&phdr[0]), 56, phoff+uint64(i)*56) {
			return false
		}
		pBase := uintptr(unsafe.Pointer(&phdr[0]))
		if extReadU32LE(pBase+0) != 4 { // PT_NOTE
			continue
		}
		pOff := extReadU64LE(pBase + 8)
		pFilesz := extReadU64LE(pBase + 32)
		pAlign := extReadU64LE(pBase + 48)
		if pFilesz < 16 || pFilesz > 65536 {
			continue
		}
		if linuxExtractGNUBuildIDNote(fd, pOff, pFilesz, pAlign, out) {
			return true
		}
	}
	return false
}

func linuxExtractGNUBuildIDNote(fd int32, noteOff, noteSize, pAlign uint64, out *[32]byte) bool {
	align := uint64(4)
	if pAlign == 8 {
		align = 8
	}
	var pos uint64
	for pos+16 <= noteSize {
		var nhdr [16]byte
		if !rtExtPreadFull(fd, unsafe.Pointer(&nhdr[0]), 16, noteOff+pos) {
			return false
		}
		nBase := uintptr(unsafe.Pointer(&nhdr[0]))
		nameSize := uint64(extReadU32LE(nBase + 0))
		descSize := uint64(extReadU32LE(nBase + 4))
		noteType := extReadU32LE(nBase + 8)
		if nameSize == 4 && noteType == 3 && descSize > 0 && descSize <= 128 &&
			pos+16+descSize <= noteSize &&
			nhdr[12] == 'G' && nhdr[13] == 'N' && nhdr[14] == 'U' && nhdr[15] == 0 {
			var desc [128]byte
			if !rtExtPreadFull(fd, unsafe.Pointer(&desc[0]), uintptr(descSize), noteOff+pos+16) {
				return false
			}
			var h rtSHA256
			h.init()
			prefix := [13]byte{'G', 'N', 'U', '_', 'B', 'U', 'I', 'L', 'D', '_', 'I', 'D', 0}
			h.writePtr(unsafe.Pointer(&prefix[0]), 13)
			h.writePtr(unsafe.Pointer(&desc[0]), uintptr(descSize))
			*out = h.sum()
			return true
		}
		nameAligned := (nameSize + 3) &^ 3
		descAligned := (descSize + 3) &^ 3
		if nameAligned > noteSize-pos-12 || descAligned > noteSize-pos-12-nameAligned {
			break
		}
		notesz := 12 + nameAligned + descAligned
		if pos+notesz >= noteSize {
			break
		}
		nextOff := noteOff + pos + notesz
		if aligned := (nextOff + align - 1) &^ (align - 1); aligned > nextOff {
			notesz += aligned - nextOff
		}
		if pos+notesz >= noteSize {
			break
		}
		pos += notesz
	}
	return false
}
