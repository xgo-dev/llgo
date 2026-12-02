//go:build llgo && darwin && arm64

package runtime

import _ "unsafe"

//go:linkname chanSignalSpinAsm llgo.asm
func chanSignalSpinAsm(instruction string)

// On Apple Silicon, YIELD is a 1-cycle no-op (~0.3ns/iter), whereas ISB
// pauses the pipeline cleanly (~9ns/iter) without burning issue bandwidth.
// 256 iterations covers ~2.3us of adaptive spinning for fast cross-core
// handoffs while preventing multi-tens-of-microsecond CPU burn before kernel
// sleep; exponential miss backoff further decays cold channels to fastSpin.
const chanSignalSpinLimit = 256

func chanSignalSpinHint() {
	chanSignalSpinAsm("isb")
}
