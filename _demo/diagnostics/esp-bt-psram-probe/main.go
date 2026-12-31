// BT bring-up PSRAM corruption bisect: register an 8 MiB PSRAM-resident
// pattern buffer, then run bt.Init() - the C-side llgo_bt_stage_probe hooks
// between the bring-up stages verify the pattern and diff the MSPI/PMU
// clock registers at every stage boundary, printing the first stage whose
// boundary no longer holds the pattern (see
// targets/device/esp/esp32s31-psram.c, llgo_bt_stage_probe).
//
// Build:
//
//	llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

//go:linkname probeSet C.llgo_psram_probe_set
func probeSet(buf uintptr, words uint32)

//go:linkname probeFill C.llgo_psram_probe_fill
func probeFill()

//go:linkname probeVerify C.llgo_psram_probe_verify
func probeVerify(stage int32, full int32) int32

const probeBytes = 8 << 20

func hex(v uintptr) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 8)
	for i := 0; i < 8; i++ {
		buf[7-i] = digits[(v>>(uint(i)*4))&0xf]
	}
	return string(buf)
}

func main() {
	println("=== bt bring-up psram bisect probe ===")
	buf := make([]byte, probeBytes)
	addr := uintptr(unsafe.Pointer(&buf[0]))
	println("buf addr=0x", hex(addr))
	if addr < 0x50000000 {
		println("PROBE-FAIL: buffer not in PSRAM")
		return
	}
	probeSet(addr, probeBytes/4)
	probeFill()
	if probeVerify(-1, 1) != -1 {
		println("PROBE-FAIL: pattern broken before bt.Init")
		return
	}
	println("pre-Init pattern verified")

	if err := bt.Init(); err != nil {
		println("bt.Init err:", err.Error())
	}
	println("bt.Init returned ready=", bt.Ready())

	// Post-Init full scan: the stage hooks sampled every 64th word; this
	// catches corruption the stride missed.
	if probeVerify(200, 1) != -1 {
		println("PROBE-FAIL: pattern broken after bt.Init")
		return
	}
	println("=== PROBE PASS: PSRAM intact through bt.Init ===")
}
