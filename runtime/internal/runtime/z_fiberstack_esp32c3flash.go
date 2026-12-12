//go:build llgo && baremetal && tinygo.riscv32 && esp32c3flash

package runtime

import (
	"unsafe"
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// The fiber stack arena, from targets/esp32c3-flash.memory.ld: the free SRAM
// between this target's main stack top and the ROM lock/slot area.
//
//go:linkname _fiberStackPoolStart C._fiber_stack_pool_start
var _fiberStackPoolStart [0]byte

//go:linkname _fiberStackPoolEnd C._fiber_stack_pool_end
var _fiberStackPoolEnd [0]byte

const (
	fiberPoolSlots = 7
)

// fiberPoolSlotSizes lists per-slot capacities ascending; served smallest first.
// Total: 4*8 KiB + 2*12 KiB + 16 KiB = 72 KiB inside the 79.75 KiB pool [0x3fcca100, 0x3fcde000).
// The 16 KiB slot serves the main fiber (default 2*8 KiB), keeping all stacks off the GC heap.
var fiberPoolSlotSizes = [fiberPoolSlots]uintptr{8192, 8192, 8192, 8192, 12288, 12288, 16384}

// fiberPoolUsed marks the slots the arena currently serves out.
var fiberPoolUsed [fiberPoolSlots]bool

func init() {
	start := uintptr(unsafe.Pointer(&_fiberStackPoolStart))
	end := uintptr(unsafe.Pointer(&_fiberStackPoolEnd))
	var total uintptr
	for i := 0; i < fiberPoolSlots; i++ {
		total += fiberPoolSlotSizes[i]
	}
	if end <= start || end-start < total {
		return
	}
	var slotBase [fiberPoolSlots]uintptr
	var slotCap [fiberPoolSlots]uintptr
	cur := start
	for i := 0; i < fiberPoolSlots; i++ {
		slotBase[i] = cur
		slotCap[i] = fiberPoolSlotSizes[i]
		cur += fiberPoolSlotSizes[i]
	}
	FiberStackAllocHook = func(size uintptr) unsafe.Pointer {
		for i := 0; i < fiberPoolSlots; i++ {
			if fiberPoolUsed[i] || size > slotCap[i] {
				continue
			}
			fiberPoolUsed[i] = true
			p := unsafe.Pointer(slotBase[i])
			c.Memset(p, 0, slotCap[i])
			return p
		}
		return nil
	}
	FiberStackFreeHook = func(stack unsafe.Pointer) bool {
		a := uintptr(stack)
		for i := 0; i < fiberPoolSlots; i++ {
			if a == slotBase[i] {
				fiberPoolUsed[i] = false
				c.Memset(stack, 0, slotCap[i])
				return true
			}
		}
		return false
	}
}
