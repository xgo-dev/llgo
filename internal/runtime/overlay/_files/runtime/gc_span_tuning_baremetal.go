//go:build llgo && embedded && !gc_nogc

package runtime

// Compact bare-metal small-object spans and metadata sizing. On 32-bit
// embedded targets a 4 KiB span has at most 512 slots, so eight bitmap words
// per alloc/mark bitmap suffice; the smaller gcSpan header and header slab
// keep the per-span metadata budget proportional to 4 KiB spans.
const (
	gcCompactSmallSpanBytes uintptr = 4096
	gcSpanHdrSlabBytes      uintptr = 4096
	gcBitmapWords                   = 8
	gcSpanBootLen                   = 16
	gcSpanIdxBootLen                = 128
	gcPageCacheShift                = 12 // 4 KiB page granularity for compact spans

	// Bare-metal C3/S31/S3 memory budgets use smaller GC bootstrap tables and
	// allow compact 4 KiB spans for classes 14..16 (and noscan class 17) so
	// net/http startup does not strand 16 KiB per size class; scan class 17
	// falls back to 16 KiB because its inline heapBits do not fit in 4 KiB.
	gcCompactSmallSpanMaxClass = 17
	gcFinBootCap               = 8
	gcWeakBucketCount          = 64
	gcWeakBootLen              = 16
	gcStackObjBootLen          = 8
	gcStackObjWorkBootLen      = 8
	gcRootsBootLen             = 32
	cframeSlabSize             = 8192
	cframeSlabShift            = 13
)
