//go:build llgo && !darwin && !linux && !windows && !(embedded && sched_none)

package runtime

// Fallback netpoll backend for WASI, JS/Wasm, and embedded targets.

//go:nosplit
func netpollInit() {}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	_ = fd
	return false
}

//go:nosplit
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	_, _ = fd, pd
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	_ = fd
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {}

//go:nosplit
//go:nowritebarrierrec
func netpollPollDispatch(delayNs int64, mp *mState, returnFirst bool) (*g, int, int) {
	_, _ = mp, returnFirst
	if delayNs > 0 {
		osSleepNs(delayNs)
	}
	return nil, 0, 0
}
