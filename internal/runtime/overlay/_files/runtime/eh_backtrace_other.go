//go:build llgo && !darwin && !linux && !windows

package runtime

// Fallback backtrace stubs for targets without native stack unwinding
// (WebAssembly, bare-metal embedded, and secondary OSes).

//go:nosplit
func ehBacktraceSupported() bool { return false }

//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _ = skip, pcs, entries, maxFrames, maxEntries
	return 0
}

//go:nosplit
func ehBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _, _ = skip, pcs, entries, fps, maxFrames, maxEntries
	return 0
}

//go:nosplit
func ehBacktraceUnwindWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _, _ = skip, pcs, entries, fps, maxFrames, maxEntries
	return 0
}
