//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s31.flash

package tinygogc

import _ "unsafe"

const segmentedHeap = true
const maxHeapSegments = 2

// The SRAM window stays as segment 0 (initGC's gcMemoryLayout); the first
// growHeap extends the collector heap into the PSRAM chip the application
// initialized (targets/device/esp/esp32s31-psram.c). The hooks return 0/0
// when the chip is absent or its bring-up failed, and growHeap then reports
// the ordinary OOM path instead of a false-positive segment.
//
//go:linkname psramHeapStart C.llgo_psram_heap_start
func psramHeapStart() uintptr

//go:linkname psramHeapEnd C.llgo_psram_heap_end
func psramHeapEnd() uintptr

// PsramSegmentBlocked closes the PSRAM growth segment. The radio's scan
// windows open PSRAM load faults the CLIC fault-resume machinery silently
// skips (see gc_link.go's gcDeferred note), so heap data that crosses into
// the PSRAM segment mid-session reads back as garbage on the affected
// windows. Radio-bearing applications block the segment at boot: heap
// exhaustion then takes the honest OOM path instead of silent corruption.
var PsramSegmentBlocked bool

// BlockPsramSegment closes the PSRAM growth segment for the session.
func BlockPsramSegment() {
	PsramSegmentBlocked = true
}

// AllowPsramSegment reopens the PSRAM growth segment.
func AllowPsramSegment() {
	PsramSegmentBlocked = false
}

func newHeapSegment(minimum uintptr) (uintptr, uintptr) {
	if PsramSegmentBlocked {
		return 0, 0
	}
	start, end := psramHeapStart(), psramHeapEnd()
	if start == 0 || end <= start {
		return 0, 0
	}
	// Usable size = span minus the state metadata the segment carries at its
	// end (see heapSegment.configure), plus two blocks of bookkeeping slack,
	// mirroring the wasi_threads segment file.
	extra := minimum/(bytesPerBlock*blocksPerStateByte) + 2*bytesPerBlock
	if minimum > ^uintptr(0)-extra || end-start < minimum+extra {
		return 0, 0
	}
	return start, end
}
