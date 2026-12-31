//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3flash

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// fiberStackPoolArenaBytes is the size of the arena in
// targets/esp32c3-flash.memory.ld: the free SRAM between this target's main
// stack top and the ROM lock/slot area.
const fiberStackPoolArenaBytes = 80 << 10

//go:linkname _fiberStackPoolStart C._fiber_stack_pool_start
var _fiberStackPoolStart [0]byte

//go:linkname _fiberStackPoolEnd C._fiber_stack_pool_end
var _fiberStackPoolEnd [0]byte

// fiberPoolCap bounds the slot tables; the runtime package init runs before
// the collector heap is usable, so they cannot be slices.
const fiberPoolCap = 16

var (
	fiberPoolSlots     int
	fiberPoolSlotSizes [fiberPoolCap]uintptr
	fiberPoolUsed      [fiberPoolCap]bool
	fiberPoolWarned    bool
)

// init carves slotBase/slotCap from the arena. The slot layout is derived
// from goroutineStackSize so one arena serves every -goroutine-stack-size
// build: the main fiber runs with a 2x stack, the rest host radio fibers
// one per goroutine at the flag size.
//
// The 80 KiB arena is the whole C3 fiber budget (no PSRAM, and the band is
// fenced by the ROM lock counter), so the main fiber takes 2x instead of the
// generic 4x and the 16 KiB floor is lowered to 12 KiB: the C3 image links
// no opus, and at a 6 KiB goroutine stack that is one 12 KiB main slot plus
// eleven single slots (net/http can hold eleven goroutines plus the one
// that is being started).
func init() {
	start := uintptr(unsafe.Pointer(&_fiberStackPoolStart))
	end := uintptr(unsafe.Pointer(&_fiberStackPoolEnd))
	if end <= start || end-start < fiberStackPoolArenaBytes {
		return
	}
	pool := uintptr(fiberStackPoolArenaBytes)
	s := goroutineStackSize
	if s == 0 {
		s = 8192
	}
	const mainFactor uintptr = 2
	const mainMin uintptr = 12 << 10
	double := s * mainFactor
	if double < mainMin {
		double = mainMin
	}
	if double > pool {
		return
	}
	// Only apply the C3-specific main-stack policy once the linker pool is
	// known to be present and large enough for the main slot; otherwise the
	// generic 4x/16 KiB policy remains in force.
	baremetalMainStackFactor = mainFactor
	baremetalMainStackMin = mainMin
	nSingle := int((pool - double) / s)
	fiberPoolSlots = nSingle + 1
	if fiberPoolSlots > fiberPoolCap {
		fiberPoolSlots = fiberPoolCap
	}
	// Slot 0 is the main slot; the singles follow.
	fiberPoolSlotSizes[0] = double
	for i := 1; i < fiberPoolSlots; i++ {
		fiberPoolSlotSizes[i] = s
	}

	var slotBase [fiberPoolCap]uintptr
	var slotCap [fiberPoolCap]uintptr
	cur := start
	for i := 0; i < fiberPoolSlots; i++ {
		slotBase[i] = cur
		slotCap[i] = fiberPoolSlotSizes[i]
		cur += fiberPoolSlotSizes[i]
	}

	FiberStackAllocHook = func(size uintptr) unsafe.Pointer {
		// Walk from the last slot down: the singles serve first and the
		// main slot only backs a single-size request once they are out, so
		// a small goroutine never takes the slot the main fiber needs.
		for i := fiberPoolSlots - 1; i >= 0; i-- {
			if fiberPoolUsed[i] || size > slotCap[i] {
				continue
			}
			fiberPoolUsed[i] = true
			p := unsafe.Pointer(slotBase[i])
			c.Memset(p, 0, slotCap[i])
			return p
		}
		if !fiberPoolWarned {
			fiberPoolWarned = true
			var b [96]byte
			pb := append(b[:0], "[fiberpool] exhausted: slots="...)
			pb = appendInt(pb, uint64(fiberPoolSlots))
			pb = append(pb, " newproc="...)
			pb = appendInt(pb, uint64(newprocCount))
			pb = append(pb, '\n', 0)
			c.Fputs((*c.Char)(unsafe.Pointer(&b[0])), c.Stdout)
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

func appendInt(pb []byte, v uint64) []byte {
	var tmp [20]byte
	i := len(tmp)
	for {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
		if v == 0 {
			break
		}
	}
	return append(pb, tmp[i:]...)
}
