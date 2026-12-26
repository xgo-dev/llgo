//go:build llgo && freestanding && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Zero-overhead MemProfile hooks for freestanding targets (wasm/embedded).

//go:nosplit
func gcMProfSampleEvery() bool { return false }

//go:nosplit
func gcMProfAlloc(p unsafe.Pointer, reqSize, allocSize uintptr, noscan bool) {
	_, _, _, _ = p, reqSize, allocSize, noscan
}

//go:nosplit
func gcMProfSweep() {}

//go:nosplit
func gcSynctestSweep() {}
