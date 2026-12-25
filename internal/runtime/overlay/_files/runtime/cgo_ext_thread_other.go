//go:build llgo && !darwin && !linux && !(windows && amd64) && !(embedded && sched_none)

package runtime

import "unsafe"

// Fallback external-thread cleanup registration for single-threaded Wasm,
// bare-metal embedded, and non-amd64 Windows targets.

//go:nosplit
func rtExtThreadRegisterKey(mpRaw unsafe.Pointer) { _ = mpRaw }
