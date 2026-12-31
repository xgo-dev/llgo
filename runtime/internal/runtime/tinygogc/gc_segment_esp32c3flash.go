//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3flash

package tinygogc

import "unsafe"

const segmentedHeap = true
const maxHeapSegments = 2

// wifiIramAliasOffset is the fixed distance between the C3 SRAM data view
// (0x3fc80000) and its instruction view (0x40380000). The WiFi blob's IRAM
// segments are linked into the instruction window; their physical SRAM is
// the same bytes minus this offset.
const wifiIramAliasOffset = 0x700000

//go:linkname _wifiiramEnd C._wifiiram_end
var _wifiiramEnd [0]byte

// newHeapSegment returns the free tail of the WiFi IRAM band as the
// collector's second segment. The band is sized for the blob's worst case
// (0xC000 in targets/esp32c3-flash.memory.ld) but the linked blob only fills
// it up to _wifiiram_end; the remaining SRAM up to the bootstrap stack at
// stack is claimed by no section, and the GC's first window ends at
// WIFI_IRAM_DATA_BASE below it. growHeap takes this segment once the first
// window fills, which is what a net/http image on the C3 runs into.
//
// The segment is read back through the data view, so the start is the
// linker symbol minus the alias offset. An empty blob-less image leaves
// _wifiiram_end at the band base and the whole band becomes usable heap.
func newHeapSegment(minimum uintptr) (uintptr, uintptr) {
	// _stackEnd (gc_link.go) is the bootstrap stack bottom; the same symbol
	// bounds the free band from above.
	end := uintptr(unsafe.Pointer(&_stackEnd))
	iramEnd := uintptr(unsafe.Pointer(&_wifiiramEnd))
	if iramEnd <= wifiIramAliasOffset {
		return 0, 0
	}
	start := iramEnd - wifiIramAliasOffset
	if start >= end {
		return 0, 0
	}
	// Usable size = span minus the state metadata the segment carries at its
	// end (see heapSegment.configure), plus two blocks of bookkeeping slack,
	// mirroring the esp32s31.flash segment file.
	extra := minimum/(bytesPerBlock*blocksPerStateByte) + 2*bytesPerBlock
	if minimum > ^uintptr(0)-extra || end-start < minimum+extra {
		return 0, 0
	}
	return start, end
}
