//go:build llgo && baremetal && tinygo.riscv32 && !nogc && esp32c3flash

package runtime

import (
	"unsafe"
	_ "unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/runtime/tinygogc"
)

// The ROM-shared slot band, from targets/esp32c3-flash.memory.ld.
//
//go:linkname _romSlotBandStart C._rom_slot_band_start
var _romSlotBandStart [0]byte

//go:linkname _romSlotBandEnd C._rom_slot_band_end
var _romSlotBandEnd [0]byte

// Register the band as an extra conservative root range. The WiFi blob keeps
// its dispatch tables behind the ROM's fixed slots (the esp32c3.rom.ld
// absolute assignments: coexist_funcs, net80211_funcs, pp_wdev_funcs, g_ic,
// g_chm, ...). The tables are allocated through the OSI allocator - the GC
// heap - but the only pointer to them lives in the band, which sits outside
// the globals window. Without the extra range the collector cannot see the
// reference and reuses the tables mid-flow; the boot ROM then calls through
// a zeroed slot (measured: the coex table read back all zeros mid-scan and
// ROM coex_schm_interval_set jumped to address 0).
func init() {
	start := uintptr(unsafe.Pointer(&_romSlotBandStart))
	end := uintptr(unsafe.Pointer(&_romSlotBandEnd))
	if start >= end {
		return
	}
	tinygogc.ExtraRootsHook = func(mark func(a, b uintptr)) {
		mark(start, end)
	}
}
