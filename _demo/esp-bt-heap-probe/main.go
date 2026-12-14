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

func main() {
	println("=== bt bring-up heap sentinel ===")
	buf := make([]byte, probeBytes)
	addr := uintptr(unsafe.Pointer(&buf[0]))
	println("sentinel addr=0x", hex(addr))
	probeSet(addr, probeBytes/4)
	probeFill()
	if probeVerify(-2, 1) != -1 {
		println("SENTINEL-FAIL before bring-up")
		return
	}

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
		if probeVerify(int32(i), 1) != -1 {
			println("SENTINEL TORN at idle ", i, " - parking for JTAG")
			for {
				time.Sleep(3600 * time.Second)
			}
		}
		println("idle", i)
	}
}
