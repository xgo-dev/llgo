//go:build llgo && !windows && !freestanding

package runtime

// Non-Windows poll lifecycle hooks delegate directly to the shared netpoll
// state machine with zero extra per-descriptor bookkeeping.

//go:nosplit
func netpollCloseCtx(ctx uintptr) { rtPollClose(ctx) }

//go:nosplit
func netpollResetCtx(ctx uintptr, mode int) int { return rtPollReset(ctx, mode) }

//go:nosplit
func netpollWaitCanceled(ctx uintptr, mode int) { rtPollWaitCanceled(ctx, mode) }
