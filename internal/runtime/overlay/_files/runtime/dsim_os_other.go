//go:build llgo && llgo_dsim && !darwin && !linux && !windows && !embedded && !wasm

package runtime

// Fallback raw futex stubs for non-Darwin/Linux/Windows hosted OS targets.

//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	_, _, _ = addr, val, timeoutNs
}

//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWake(addr *uint32, count int32) {
	_, _ = addr, count
}
