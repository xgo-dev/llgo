package gc

// TLAB ABI constants shared between Stage 6 inline TLAB bump lowering
// (internal/lower) and the pure-Go runtime allocator
// (internal/runtime/overlay/_files/runtime/gc_heap.go, gc_mcache.go,
// pprof_sampling.go, sched.go).
//
// Each M holds `tlab [2][48]unsafe.Pointer` in SoA layout addressed by
// `gTLS.mcache` (at TLSLayout.MCacheOffset), separating writable cursors
// `tlab[0][bin]` from read-mostly bounds `tlab[1][bin]` so 64-bit cursor
// stores never overlap 128-bit pair loads (avoiding partial STLF stalls).
// For small size class cls in [0, 11] (sizes 1..512 B) and noscan bit ns in {0, 1}:
//
//	bin        = (cls << 1) | ns   (in [0, 23])
//	cur slot   = mcache + bin * addrSize
//	end slot   = mcache + (TLABNumBins + bin) * addrSize
//
// Scan bins (ns == 0) are always pre-zeroed so bit 0 of end is always 0.
// Dirty noscan bins (ns == 1) tag bit 0 of end; zeroed allocations require
// (end & 1) == 0 && cur < end. During concurrent GC mark (gcPhase == 1),
// STW1 flushes all TLABs to {nil, nil} and maxRun == 1 keeps them empty so
// cur < end is automatically false with zero extra mark-phase branches.
const (
	TLABMaxInlineSize           int64 = 512
	TLABNumSmallClasses               = 12
	TLABNumTotalClasses               = 24
	TLABNumBins                       = TLABNumTotalClasses * 2
	TLABMemProfileDirectMaxRate int64 = 16384
)

// TLABSmallClassTable mirrors runtime.gcSmallClassTable for sizes 1..512 B
// indexed by (size - 1) >> 3.
var TLABSmallClassTable = [64]uint8{
	0, 1, 2, 3, 4, 4, 5, 5, 6, 6, 6, 6, 7, 7, 7, 7,
	8, 8, 8, 8, 8, 8, 8, 8, 9, 9, 9, 9, 9, 9, 9, 9,
	10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10,
	11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11, 11,
}

// TLABClassSizeTab mirrors runtime.gcClassSizeTab[0:12] in bytes.
var TLABClassSizeTab = [TLABNumSmallClasses]int64{
	8, 16, 24, 32, 48, 64, 96, 128, 192, 256, 384, 512,
}

// TLABCurOffset returns the byte offset of tlab[0][bin] (bump cursor) from gTLS.mcache.
func TLABCurOffset(bin int, addrSize int64) int64 { return int64(bin) * addrSize }

// TLABEndOffset returns the byte offset of tlab[1][bin] (end/dirty-tag) from gTLS.mcache.
func TLABEndOffset(bin int, addrSize int64) int64 { return int64(TLABNumBins+bin) * addrSize }

// TLABSmallBin maps a constant allocation size in [1, TLABMaxInlineSize] and
// noscan flag to its canonical runtime TLAB bin index and rounded slot size.
func TLABSmallBin(size int64, noscan bool) (bin int, elemSize int64, ok bool) {
	if size <= 0 || size > TLABMaxInlineSize {
		return 0, 0, false
	}
	cls := int(TLABSmallClassTable[(size-1)>>3])
	elemSize = TLABClassSizeTab[cls]
	bin = cls << 1
	if noscan {
		bin |= 1
	}
	return bin, elemSize, true
}
