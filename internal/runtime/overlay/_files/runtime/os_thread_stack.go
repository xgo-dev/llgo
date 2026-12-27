//go:build llgo

package runtime

var rtWorkerStackSizeOverride uint64

// rtSetWorkerStackSize sets the process-wide stack size override (in bytes)
// for runtime-created OS worker threads. Zero preserves each OS default.
//
//go:nosplit
func rtSetWorkerStackSize(sz uint64) {
	rtAtomicStore64(&rtWorkerStackSizeOverride, sz)
}

// rtEffectiveWorkerStackSize returns the active worker-thread stack size,
// aligning any non-zero override up to a 16 KiB page-safe minimum boundary.
//
//go:nosplit
func rtEffectiveWorkerStackSize(defaultSize uintptr) uintptr {
	ov := uintptr(rtAtomicLoad64(&rtWorkerStackSizeOverride))
	if ov == 0 {
		return defaultSize
	}
	const align = uintptr(16 << 10)
	if ov < align {
		return align
	}
	return (ov + align - 1) &^ (align - 1)
}
