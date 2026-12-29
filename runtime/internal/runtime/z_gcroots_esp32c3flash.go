//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3flash

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/runtime/tinygogc"
)

// The ROM-shared slot band, from targets/esp32c3-flash.memory.ld.
//
//go:linkname _romSlotBandStart C._rom_slot_band_start
var _romSlotBandStart [0]byte

//go:linkname _romSlotBandEnd C._rom_slot_band_end
var _romSlotBandEnd [0]byte

//go:linkname _arenaStart C._arena_start
var _arenaStart [0]byte

//go:linkname _arenaEnd C._arena_end
var _arenaEnd [0]byte

// Register both the ROM-shared slot band and the .wifiarena band as extra
// conservative GC root ranges. The WiFi blob keeps dispatch tables in the ROM
// slot band, and lwIP mailboxes living in .wifiarena hold queued pbuf/tcpip_msg
// pointers allocated on the Go GC heap; scanning both ranges keeps those
// live heap objects reachable across GC cycles.
func init() {
	romStart := uintptr(unsafe.Pointer(&_romSlotBandStart))
	romEnd := uintptr(unsafe.Pointer(&_romSlotBandEnd))
	arenaStart := uintptr(unsafe.Pointer(&_arenaStart))
	arenaEnd := uintptr(unsafe.Pointer(&_arenaEnd))
	tinygogc.ExtraRootsHook = func(mark func(a, b uintptr)) {
		if romStart < romEnd {
			mark(romStart, romEnd)
		}
		if arenaStart < arenaEnd {
			mark(arenaStart, arenaEnd)
		}
	}
}
