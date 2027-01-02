//go:build llgo && !embedded && !gc_nogc

package runtime

// Native and non-embedded heaps keep 16 KiB/64 KiB spans and the full
// 2048-slot bitmap capacity, with the original 16 KiB page cache granularity.
const (
	gcCompactSmallSpanBytes uintptr = 0
	gcSpanHdrSlabBytes      uintptr = 16384
	gcBitmapWords                   = 32
	gcSpanBootLen                   = 8
	gcSpanIdxBootLen                = 256
	gcPageCacheShift                = 14 // 16 KiB page granularity

	gcCompactSmallSpanMaxClass = 13
	gcFinBootCap               = 64
	gcWeakBucketCount          = 256
	gcWeakBootLen              = 64
	gcStackObjBootLen          = 64
	gcStackObjWorkBootLen      = 64
	gcRootsBootLen             = 128
	cframeSlabSize             = 16384
	cframeSlabShift            = 14
)
