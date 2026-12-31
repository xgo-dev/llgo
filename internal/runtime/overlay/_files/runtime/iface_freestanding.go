//go:build llgo && freestanding

package runtime

import "unsafe"

func convT(rtti, src unsafe.Pointer) unsafe.Pointer {
	var sz uintptr
	noscan := false
	if rtti != nil {
		t := (*rtABIType)(rtti)
		sz = t.size
		noscan = t.ptrBytes == 0
	}
	if noscan && sz > 0 && src != nil {
		p := gcAllocNoScanUninit(sz)
		memmove(p, src, sz)
		return p
	}
	p := gcAllocObject(sz, noscan)
	if sz > 0 && src != nil {
		memmove(p, src, sz)
	}
	return p
}
