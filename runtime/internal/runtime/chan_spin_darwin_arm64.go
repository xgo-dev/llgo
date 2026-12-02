//go:build llgo && darwin && arm64

package runtime

import _ "unsafe"

//go:linkname chanSignalSpinAsm llgo.asm
func chanSignalSpinAsm(instruction string)

// On Apple Silicon, YIELD is a 1-cycle no-op (~0.3ns/iter), whereas ISB
// pauses the pipeline cleanly (~9ns/iter) without burning issue bandwidth.
// 5120 iterations covers ~47us for queue-head waiters that hold a spin slot.
// A reused waiter backs off to the initial short spin on repeated misses.
const chanSignalSpinLimit = 5120

func chanSignalSpinHint() {
	chanSignalSpinAsm("isb")
}
