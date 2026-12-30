package watchdog

import (
	"sync/atomic"
	"unsafe"
)

func Disable() {
	atomic.StoreUint32((*uint32)(unsafe.Pointer(uintptr(0x3ff480A4))), 0x50D83AA1)
	atomic.StoreUint32((*uint32)(unsafe.Pointer(uintptr(0x3ff4808C))), 0)
	atomic.StoreUint32((*uint32)(unsafe.Pointer(uintptr(0x3ff5f048))), 0)
}
