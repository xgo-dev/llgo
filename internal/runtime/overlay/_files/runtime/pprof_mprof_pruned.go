//go:build llgo && !freestanding && llgo_mprof_pruned

package runtime

import (
	"internal/profilerecord"
	"unsafe"
)

// Compile-time pruned MemProfile hooks selected when whole-program IPA proves
// runtime.MemProfile and runtime.pprof_memProfileInternal are unreachable in
// closed-world executable builds. Emits zero static gcMProf* tables and lets
// LLVM fold all allocation, TLAB flush, and sweep profiling guards to zero
// instructions while keeping runtime.MemProfileRate readable and writable.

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

func rtMemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	_, _ = p, inuseZero
	return 0, true
}

func rtPprofMemProfileInternal(p []profilerecord.MemProfileRecord, inuseZero bool) (n int, ok bool) {
	_, _ = p, inuseZero
	return 0, true
}
