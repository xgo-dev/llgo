// GC-heap integrity camera for the BT bring-up tear: a 16 KiB sentinel
// block from the collector heap gets the address-keyed pattern (the same
// llgo_psram_probe machinery, armed with a heap block), every bt.Init
// stage hook re-verifies it, and the heartbeat loop keeps re-verifying
// after bring-up. On the first torn word the demo prints the address and
// parks forever, leaving the board JTAG-attachable for a neighborhood
// dump.
//
// Build:
//
//	llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

//go:linkname probeSet C.llgo_psram_probe_set
func probeSet(buf uintptr, words uint32)

//go:linkname probeFill C.llgo_psram_probe_fill
func probeFill()

//go:linkname probeVerify C.llgo_psram_probe_verify
func probeVerify(stage int32, full int32) int32

const probeBytes = 16 << 10

func hex(v uintptr) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 8)
	for i := 0; i < 8; i++ {
		buf[7-i] = digits[(v>>(uint(i)*4))&0xf]
	}
	return string(buf)
}

const sentN = 48
const sentBytes = 2048

var sentBufs [][]byte

// goSentinelCheck verifies every sentinel with a stride-7 byte walk using
// the SAME per-sentinel salt the fill used, and returns (index, offset,
// want, got) of the first dead one, or (-1,0,0,0).
func goSentinelCheck() (int, uint32, byte, byte) {
	for idx, b := range sentBufs {
		salt := byte(idx*31 + 7)
		for off := 0; off < len(b); off += 7 {
			want := byte(idx*31) ^ byte(off) ^ salt
			if b[off] != want {
				return idx, uint32(off), want, b[off]
			}
		}
	}
	return -1, 0, 0, 0
}

func main() {
	println("=== bt bring-up heap sentinel v2 (multi) ===")
	// Interleave sentinels with real allocations so they scatter across the
	// heap segments instead of clustering at the segment start.
	for i := 0; i < sentN; i++ {
		b := make([]byte, sentBytes)
		salt := byte(i*31 + 7)
		for off := 0; off < len(b); off += 7 {
			b[off] = byte(i*31) ^ byte(off) ^ salt
		}
		sentBufs = append(sentBufs, b)
		_ = make([]byte, 1536) // real-class allocation between sentinels
	}
	println("sentinels=", sentN, "first=0x", hex(uintptr(unsafe.Pointer(&sentBufs[0][0]))),
		"last=0x", hex(uintptr(unsafe.Pointer(&sentBufs[sentN-1][0]))))

	if err := bt.Init(); err != nil {
		println("bt.Init err:", err.Error())
	}
	println("B1 ready=", bt.Ready())
	if err := ble.Init(); err != nil {
		println("ble.Init err:", err.Error())
	}
	println("B2 ready=", ble.Ready())
	_ = bt.SetName("llgo-classic")
	_ = bt.SetDiscoverable(true)
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-spp"}); err != nil {
		println("B3 SPPListen:", err.Error())
	}
	println("B3 listening")

	for i := 0; ; i++ {
		time.Sleep(2 * time.Second)
		idx, off, want, got := goSentinelCheck()
		if idx >= 0 {
			b := sentBufs[idx]
			println("SENTINEL TORN idx=", idx, " addr=0x", hex(uintptr(unsafe.Pointer(&b[0]))),
				" off=", int(off), " want=0x", hex(uintptr(want)), " got=0x", hex(uintptr(got)),
				" idle=", i, " - parking")
			for {
				time.Sleep(3600 * time.Second)
			}
		}
		println("idle", i)
	}
}
