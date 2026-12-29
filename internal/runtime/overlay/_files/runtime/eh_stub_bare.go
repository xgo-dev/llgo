//go:build llgo && embedded && sched_none

package runtime

import "unsafe"

// Minimal single-goroutine EH state accessors for bare-metal -scheduler=none
// targets (Cortex-M, RISC-V 32, AArch64-none, AVR).

var (
	ehBareSlot  unsafe.Pointer
	ehBarePanic unsafe.Pointer
)

//go:nosplit
//go:nowritebarrierrec
func ehGetSlot() unsafe.Pointer { return ehBareSlot }

//go:nosplit
//go:nowritebarrierrec
func ehSetSlot(p unsafe.Pointer) { ehBareSlot = p }

//go:nosplit
//go:nowritebarrierrec
func ehGetPanic() unsafe.Pointer { return ehBarePanic }

//go:nosplit
//go:nowritebarrierrec
func ehSetPanic(p unsafe.Pointer) { ehBarePanic = p }

//go:nosplit
//go:nowritebarrierrec
func ehTryPauseStepResume(ex *llgoFSException) bool {
	_ = ex
	return false
}

//go:nosplit
func ehHasWorkAndSchedule() {}
