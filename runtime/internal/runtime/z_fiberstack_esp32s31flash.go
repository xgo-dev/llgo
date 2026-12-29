//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s31.flash

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// A fiber stack pool for the ESP32-S31 flash (XIP) targets, carved from a
// static .bss array. The esp32s31.flash gate keeps it out of the SRAM-layout
// targets (esp32s31-basic, esp32s31, esp32s31-f): their 512 KiB DRAM window
// has no room for the pool, and their fibers allocate from the collector
// heap as they always did. Without a pool every goroutine stack allocates from the
// collector heap (allocFiberStack's fallback); the Bluedroid radio stacks run
// a dozen-plus concurrent goroutines (BTC/BTU/controller/HCI tasks, OSI timer
// and work threads, scheduler helpers, the app), and that stack wave plus the
// C allocations riding the wrapped malloc exhausted the SRAM GC window during
// host-stack init. Serving stacks from the pool takes the largest and most
// predictable allocation class off the collector heap entirely.
//
// The pool lives in .bss next to the OSAL blob arena (which holds the blobs'
// own allocations), so the GC window keeps only the Go-object share. The
// size is capped by the SRAM window left between the BT modem's bottom
// reserve and the ROM's top reserve (targets/esp32s31-flash.memory.ld):
// 144 KiB pushed the DRAM totals past that window, so 112 KiB (a double
// slot plus 12 single slots, matching the dozen-plus radio fibers) is the
// largest pool that still leaves the collector a usable SRAM share; slots
// that run out fall back to the collector heap.
// 13 slots of the configured 8 KiB goroutine stack (1 double + 12 single):
// the coexistence build needs the SRAM for the GC seed window. A spawn
// beyond the pool falls back to the collector heap with the loud
// [fiberpool] hint.
var s31FiberPool [13 * 8192]byte

// Slot layout is derived from goroutineStackSize at init, so one array
// serves every -goroutine-stack-size build: one double-size slot hosts the
// main goroutine (its stack is 2x the flag with a floor), the rest host
// radio fibers one per goroutine at the flag size. Served smallest-first, so
// the double slot also backs a single-size request when the singles are out.
// Fixed-capacity tables: runtime package init runs before the collector
// heap is usable, so nothing here may call make() (the C3 pool file has the
// same constraint).
const fiberPoolCap = 64

var (
	fiberPoolSlots     int
	fiberPoolSlotSizes [fiberPoolCap]uintptr
	fiberPoolUsed      [fiberPoolCap]bool
	fiberPoolWarned    bool
)

// NUL-terminated so the C fputs path prints exactly one line.
var oomHint [96]byte

func init() {
	copy(oomHint[:], "[fiberpool] all slots in use; stacks fall back to the GC heap\n\x00")

	s := goroutineStackSize
	if s == 0 {
		s = 8192
	}
	pool := uintptr(len(s31FiberPool))
	// The main goroutine's stack is max(2*flag, 16 KiB floor); size the
	// double slot for that exact demand so every stack fits the pool and
	// none falls back to the collector heap.
	double := 4 * s
	if double < defaultBaremetalMainStack {
		double = defaultBaremetalMainStack
	}
	if double > pool {
		return
	}
	nSingle := int((pool - double) / s)
	fiberPoolSlots = nSingle + 1
	if fiberPoolSlots > fiberPoolCap {
		fiberPoolSlots = fiberPoolCap
	}
	fiberPoolSlotSizes[0] = double
	for i := 1; i < fiberPoolSlots; i++ {
		fiberPoolSlotSizes[i] = s
	}

	base := uintptr(unsafe.Pointer(&s31FiberPool[0]))
	var slotBase [64]uintptr
	var slotCap [64]uintptr
	cur := base
	for i := 0; i < fiberPoolSlots; i++ {
		slotBase[i] = cur
		slotCap[i] = fiberPoolSlotSizes[i]
		cur += fiberPoolSlotSizes[i]
	}

	FiberStackAllocHook = func(size uintptr) unsafe.Pointer {
		// Walk from the last slot down: the singles serve first and the
		// double slot only backs a single-size request once they are out,
		// so a small goroutine never takes the slot the main fiber needs.
		for i := fiberPoolSlots - 1; i >= 0; i-- {
			if fiberPoolUsed[i] || size > slotCap[i] {
				continue
			}
			fiberPoolUsed[i] = true
			p := unsafe.Pointer(slotBase[i])
			c.Memset(p, 0, slotCap[i])
			return p
		}
		// Every slot is out and the request fell to the collector heap:
		// announce it once so a budget rebalance is visible on the console.
		if !fiberPoolWarned {
			fiberPoolWarned = true
			var b [96]byte
			pb := append(b[:0], "[fiberpool] exhausted: slots="...)
			pb = appendInt(pb, uint64(fiberPoolSlots))
			pb = append(pb, " inUse="...)
			n := 0
			for i := 0; i < fiberPoolSlots; i++ {
				if fiberPoolUsed[i] {
					n++
				}
			}
			pb = appendInt(pb, uint64(n))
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
