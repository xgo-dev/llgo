//go:build llgo && freestanding && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Zero-overhead MemProfile hooks for freestanding targets (wasm/embedded).

// MemProfileRate is zero in freestanding runtime units (profiling disabled),
// keeping the symbol link-compatible with user-package inline TLAB bump checks.
var MemProfileRate int

const gcMProfDirectMaxRate = 16384

//go:nosplit
func gcMProfEnabled() bool { return false }

//go:nosplit
func gcMProfClearTLABCharged(mp *mState, bin int) { _, _ = mp, bin }

//go:nosplit
func gcMProfRate() int { return 0 }

//go:nosplit
func gcMProfDirect() bool { return false }

//go:nosplit
func gcMProfSize(reqSize, allocSize uintptr, noscan bool) uintptr {
	_, _ = reqSize, noscan
	return allocSize
}

//go:nosplit
func gcMProfTLABScale(bytes uintptr, bin int) uintptr {
	_ = bin
	return bytes
}

//go:nosplit
func gcMProfCharge(mp *mState, charge uintptr, rate int, carryOvershoot bool) bool {
	_, _, _, _ = mp, charge, rate, carryOvershoot
	return false
}

//go:nosplit
func gcMProfSample(mp *mState, p unsafe.Pointer, size uintptr, rate, extraSkip int) {
	_, _, _, _, _ = mp, p, size, rate, extraSkip
}

//go:nosplit
func gcMProfSweep() {}
