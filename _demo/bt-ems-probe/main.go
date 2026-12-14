// Classic-only EMS pool discrimination probe.
//
// The BLE-adv probe dies with the controller's co_sys.c:711 assert because
// the orca RX-ACL EMS pool (id 10, 6 elements) is fully checked out. This
// probe runs the same classic bring-up WITHOUT any BLE traffic and dumps
// the EMS pool table on a timer:
//   - pool 10 free==6 at idle -> the BLE adv command path drains the pool
//     (dual-mode interaction problem)
//   - pool 10 already drained before BLE -> classic init parks the buffers
//     (radio-never-completes symptom; the assert is downstream)
//
// Build: llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

func main() {
	println("=== ems-classic-probe: classic-only bring-up, timed EMS dumps ===")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("B1 PASS bt.Init ready=", bt.Ready())

	println("DUMP t=0 (post bt.Init)")
	bt.DebugEMS()

	if err := bt.SetName("llgo-classic"); err != nil {
		println("FAIL SetName:", err.Error())
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
	}
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-classic-spp"}); err != nil {
		println("FAIL SPPListen:", err.Error())
		return
	}
	println("SPP listening SCN=1")

	for i := 1; i <= 8; i++ {
		time.Sleep(4 * time.Second)
		println("=== CLKDUMP t=", i*4, "s ===")
		bt.DebugClock()
	}
	println("=== EMS final ===")
	bt.DebugEMS()
}
