//go:build llgo && (!freestanding || wasm)

package runtime

// Hosted and WebAssembly-only internal/poll and os signal hooks.

//go:linkname pollSemacquire internal/poll.runtime_Semacquire
//go:nosplit
func pollSemacquire(sema *uint32) { rtSemaAcquire(sema, false) }

//go:linkname pollSemrelease internal/poll.runtime_Semrelease
func pollSemrelease(sema *uint32) { rtSemaRelease(sema, false) }

//go:linkname pollWait internal/poll.runtime_pollWait
//go:nosplit
func pollWait(ctx uintptr, mode int) int { return rtPollWait(ctx, mode) }

//go:linkname osIgnoreSIGSYS os.ignoreSIGSYS
func osIgnoreSIGSYS() {}

//go:linkname osRestoreSIGSYS os.restoreSIGSYS
func osRestoreSIGSYS() {}
