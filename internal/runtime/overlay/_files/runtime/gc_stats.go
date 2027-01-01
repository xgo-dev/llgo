//go:build llgo && !(embedded && gc_nogc)

package runtime

var gcLastGCNs uint64 // Atomic: Unix epoch nanoseconds when the most recent GC cycle completed

// gcRecordCycleEnd records a completed GC cycle timestamp and increments
// cycle counters. Called at the end of every STW or concurrent GC cycle.
//
//go:nosplit
//go:nowritebarrierrec
func gcRecordCycleEnd(forced bool) {
	if w := osWalltimeNs(); w > 0 {
		u := uint64(w)
		if prev := rtAtomicLoad64(&gcLastGCNs); u > prev {
			rtAtomicStore64(&gcLastGCNs, u)
		}
	}
	rtAtomicXadd64(&gcNumCycles, 1)
	if forced {
		rtAtomicXadd64(&gcNumForcedCycles, 1)
	}
}

//go:nosplit
func rtReadGCLastGC() uint64 {
	return rtAtomicLoad64(&gcLastGCNs)
}
