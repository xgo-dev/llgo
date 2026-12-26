//go:build llgo && freestanding && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Zero-overhead MemProfile hooks for freestanding targets (wasm/embedded).

//go:nosplit
func gcMProfRate() int { return 0 }

//go:nosplit
func gcMProfSampleEvery() bool { return false }

//go:nosplit
func gcMProfCharge(mp *mState, p unsafe.Pointer, reqSize, allocSize, charge uintptr, noscan bool, rate int) {
	_, _, _, _, _, _, _ = mp, p, reqSize, allocSize, charge, noscan, rate
}

//go:nosplit
func gcMProfSample(mp *mState, p unsafe.Pointer, reqSize, allocSize uintptr, noscan bool, rate int) {
	_, _, _, _, _, _ = mp, p, reqSize, allocSize, noscan, rate
}

//go:nosplit
func gcMProfSweep() {}

//go:nosplit
func gcSynctestSweep() {}
