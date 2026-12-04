//go:build llgo && baremetal && tinygo.riscv32 && esp32c3flash

package runtime

import (
	"unsafe"
	_ "unsafe"
)

// The fiber stack arena, from targets/esp32c3-flash.memory.ld: the free SRAM
// between this target's main stack top and the ROM slot band.
//
//go:linkname _fiberStackPoolStart C._fiber_stack_pool_start
var _fiberStackPoolStart [0]byte

//go:linkname _fiberStackPoolEnd C._fiber_stack_pool_end
var _fiberStackPoolEnd [0]byte

const (
	fiberPoolSlotSize = 8192 // the build's goroutine stack size
	fiberPoolSlots    = 8
)

// fiberPoolUsed marks the slots the arena currently serves out.
var fiberPoolUsed [fiberPoolSlots]bool

// The wifi blob creates a task (one goroutine, one 8 KiB stack) when the
// connect flow starts, late in the run. By then the 250 KiB collector heap is
// fragmented by the scan's frame churn: gc() finds 120 KiB+ free but no
// contiguous 8 KiB run, and the allocator panics with "out of memory". The
// arena keeps goroutine stacks out of that heap entirely. Slots are zeroed on
// release (the fresh-stack contract the guard canary relies on) and are only
// reported as roots while live, through the fiber scheduler's
// StackRootsHook.
func init() {
	start := uintptr(unsafe.Pointer(&_fiberStackPoolStart))
	end := uintptr(unsafe.Pointer(&_fiberStackPoolEnd))
	if end <= start || end-start < fiberPoolSlots*fiberPoolSlotSize {
		return
	}
	FiberStackAllocHook = func(size uintptr) unsafe.Pointer {
		if size > fiberPoolSlotSize {
			return nil
		}
		for i := 0; i < fiberPoolSlots; i++ {
			if fiberPoolUsed[i] {
				continue
			}
			fiberPoolUsed[i] = true
			p := unsafe.Pointer(start + uintptr(i)*fiberPoolSlotSize)
			memclrNoHeapPointers(p, fiberPoolSlotSize)
			return p
		}
		return nil
	}
	FiberStackFreeHook = func(stack unsafe.Pointer) bool {
		a := uintptr(stack)
		if a < start || a >= start+uintptr(fiberPoolSlots)*fiberPoolSlotSize ||
			(a-start)%fiberPoolSlotSize != 0 {
			return false
		}
		fiberPoolUsed[(a-start)/fiberPoolSlotSize] = false
		memclrNoHeapPointers(stack, fiberPoolSlotSize)
		return true
	}
}
