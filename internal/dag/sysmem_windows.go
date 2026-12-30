//go:build windows

package dag

import (
	"syscall"
	"unsafe"
)

type winMemoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

var procGlobalMemoryStatusEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func detectHostMemoryLimitBytes() int64 {
	var st winMemoryStatusEx
	st.length = uint32(unsafe.Sizeof(st))
	r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st)))
	if r1 == 0 || st.totalPhys == 0 || st.totalPhys > (1<<62) {
		return 0
	}
	return int64(st.totalPhys)
}
