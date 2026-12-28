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
//go:noescape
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

// osSymbolNameViewForPC returns a zero-allocation view into the immutable OS
// symbol string table for non-escaping Callers filtering.
func osSymbolNameViewForPC(pc uintptr) (name string, entry uintptr) {
	if pc == 0 {
		return "", 0
	}
	var info darwinDlInfo
	if darwinDladdr(unsafe.Pointer(pc), &info) == 0 {
		return "", 0
	}
	if info.sname != nil {
		n := 0
		for *(*byte)(unsafe.Add(unsafe.Pointer(info.sname), n)) != 0 {
			n++
		}
		if n > 0 {
			name = unsafe.String(info.sname, n)
		}
	}
	return name, uintptr(info.saddr)
}
