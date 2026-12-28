//go:build llgo && (darwin || linux) && arm64

package runtime

import "unsafe"

// rtArm64FaultTrampoline is emitted as module-level DWARF-CFI assembly
// alongside runtime.rtPanicFault on Darwin and Linux arm64. It saves the
// faulting instruction's x19..x30 and d8..d15 registers while placing
// faultPC+4 in DWARF return column 16, allowing Apple libunwind and Linux
// libgcc_s to unwind frameless, stack-allocating, callee-saving, and framed
// arm64 leaves natively before calling runtime.rtPanicFault via x2.
//
//go:linkname rtArm64FaultTrampoline runtime.rtArm64FaultTrampoline
func rtArm64FaultTrampoline()

//go:nosplit
func rtFaultArm64TrampolineCodePtr() uintptr {
	fn := rtArm64FaultTrampoline
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
//go:nowritebarrierrec
func rtIsFaultTrampolinePC(retPC, entry uintptr) bool {
	tramp := rtFaultArm64TrampolineCodePtr()
	if tramp == 0 {
		return false
	}
	return entry == tramp || (retPC > tramp && retPC <= tramp+128)
}
