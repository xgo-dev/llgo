//go:build llgo && embedded

package runtime

import "unsafe"

var (
	// Optional PSRAM extension of the bare-metal heap (S31). The SRAM bump
	// window stays the primary segment; when it fills, osAllocPages falls
	// back to this range and adds it to gcHeapCapacity.
	bmPsramBase  uintptr
	bmPsramCur   uintptr
	bmPsramLimit uintptr
	bmPsramTried bool
)

// Optional external RAM range supplied by boards that bring up PSRAM. The
// weak defaults return 0, so other bare-metal targets keep the SRAM-only
// bump heap. S31's esp32s31-psram.c provides the strong C hooks.
//
//go:linkname bmPsramHeapStart C.llgo_psram_heap_start
//llgointernal:weak
//go:noinline
//go:nosplit
func bmPsramHeapStart() uintptr { return 0 }

//go:linkname bmPsramHeapEnd C.llgo_psram_heap_end
//llgointernal:weak
//go:noinline
//go:nosplit
func bmPsramHeapEnd() uintptr { return 0 }

//go:nosplit
//go:noinline
func bmInitPsram() {
	if bmPsramTried {
		return
	}
	bmPsramTried = true
	start := bmPsramHeapStart()
	end := bmPsramHeapEnd()
	if start == 0 || end <= start {
		return
	}
	base := (start + 7) &^ 7
	limit := end &^ 7
	if limit <= base {
		return
	}
	// Fixed PSRAM layout shared with the wake-word glue: [0, 1 MiB) holds
	// the srmodels container read through llgo_psram_heap_start, [1 MiB,
	// 5 MiB) is espsr's newlib sbrk arena, and the collector heap starts at
	// 5 MiB. Keep the three ranges disjoint.
	const psramReserve = uintptr(5 << 20)
	if limit-base <= psramReserve {
		return
	}
	base += psramReserve
	bmPsramBase = base
	bmPsramCur = base
	bmPsramLimit = limit
	bmSetHeapCapacity((bmHeapLimit - bmHeapBase) + (limit - base))
}

//go:nosplit
//go:noinline
func osAllocPagesSlow(aligned uintptr) unsafe.Pointer {
	bmInitPsram()
	if bmPsramBase != 0 && bmPsramCur <= bmPsramLimit && aligned <= bmPsramLimit-bmPsramCur {
		p := unsafe.Pointer(bmPsramCur)
		bmPsramCur += aligned
		memclrNoHeapPointers(p, aligned)
		return p
	}
	println("osAllocPages fail size/used/cap", int(aligned), int((bmHeapCur-bmHeapBase)+(bmPsramCur-bmPsramBase)), int((bmHeapLimit-bmHeapBase)+(bmPsramLimit-bmPsramBase)))
	return nil
}
