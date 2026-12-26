//go:build llgo && freestanding && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Zero-overhead MemProfile hooks for freestanding targets (wasm/embedded).

const gcMProfDirectMaxRate = 16384

//go:nosplit
func gcMProfRate() int { return 0 }

//go:nosplit
func gcMProfDirect() bool { return false }

//go:nosplit
func gcMProfCharge(mp *mState, charge uintptr, rate int, carryOvershoot bool) bool {
	_, _, _, _ = mp, charge, rate, carryOvershoot
	return false
}

//go:nosplit
func gcMProfSample(mp *mState, p unsafe.Pointer, reqSize, allocSize uintptr, noscan bool, rate int) {
	_, _, _, _, _, _ = mp, p, reqSize, allocSize, noscan, rate
}

//go:nosplit
func gcMProfSweep() {}

//go:nosplit
func gcSynctestSweep() {}
