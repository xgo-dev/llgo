//go:build llgo && darwin && !freestanding

package runtime

import "unsafe"

type darwinDlInfo struct {
	fname *byte
	fbase unsafe.Pointer
	sname *byte
	saddr unsafe.Pointer
}

//llgo:nonblocking
//go:linkname darwinDladdr C.dladdr
func darwinDladdr(addr unsafe.Pointer, info *darwinDlInfo) int32

func osSymbolForPC(pc uintptr) (name string, entry uintptr) {
	if pc == 0 {
		return "", 0
	}
	var info darwinDlInfo
	if darwinDladdr(unsafe.Pointer(pc), &info) == 0 {
		return "", 0
	}
	if info.sname != nil {
		name = rtCStringToGo(info.sname)
	}
	return name, uintptr(info.saddr)
}
