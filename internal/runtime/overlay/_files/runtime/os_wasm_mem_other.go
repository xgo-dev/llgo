//go:build llgo && !wasm && !darwin && !linux && !windows && !wasip1 && !embedded

package runtime

import "unsafe"

var fsFallbackHeap [256 << 10]byte
var fsFallbackOff uintptr

//go:nosplit
func wasmAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	aligned := (size + 15) &^ 15
	if aligned < size || aligned > uintptr(len(fsFallbackHeap))-fsFallbackOff {
		return nil
	}
	p := unsafe.Pointer(&fsFallbackHeap[fsFallbackOff])
	fsFallbackOff += aligned
	return p
}
