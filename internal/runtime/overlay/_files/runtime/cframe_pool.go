//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Unified coroutine frame (cframe) pool entrypoints.
// Both runtime leaf suspend frames (coroPoolAlloc/coroPoolFree) and compiler-
// generated coroutine frames (coroAllocFrame/coroFreeFrame) share the single
// per-M lock-free size-classed slab pool in alloc.go with O(1) lock-free alloc
// and free and zero dual-pool range lookup overhead.

const cframeFlagCFrame uint32 = 1 << 0

// coroPoolAlloc allocates a zeroed coroutine frame from the unified per-M
// lock-free cframe pool.
//
//go:nosplit
func coroPoolAlloc(size uintptr) unsafe.Pointer {
	return coroAllocFrame(size)
}

// coroPoolFree reclaims a coroutine frame back to the unified per-M lock-free
// cframe pool. Safe and idempotent on nil or already-freed frames.
//
//go:nosplit
func coroPoolFree(frame unsafe.Pointer) {
	coroFreeFrame(frame)
}

// cframePoolLookupSize returns the payload size of a coroutine frame allocated
// from the unified cframe pool, or 0 if frame is not pool-owned.
//
//go:nosplit
func cframePoolLookupSize(frame unsafe.Pointer) uintptr {
	return cframeLookupSize(frame)
}

// coroPoolStats exports unified cframe pool telemetry counters for diagnostics
// and tests.
//
//go:nosplit
func coroPoolStats(outAllocs, outFrees, outReuses, outChunks *uint64) {
	cframeLock.lock()
	var mAllocs, mFrees, mReuses uint64
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		mAllocs += mp.cframeAllocs
		mFrees += mp.cframeFrees
		mReuses += mp.cframeReuses
	}
	if outAllocs != nil {
		*outAllocs = cframeAllocCnt + mAllocs
	}
	if outFrees != nil {
		*outFrees = cframeFreeTotalCnt + mFrees
	}
	if outReuses != nil {
		*outReuses = cframeReusedCnt + mReuses
	}
	if outChunks != nil {
		*outChunks = cframeSlabCount
	}
	cframeLock.unlock()
}
