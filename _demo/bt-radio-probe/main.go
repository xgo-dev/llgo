// Radio-path probe for the ESP32-S31 BTDM controller.
//
// Diagnostic split for "classic BR/EDR is silent over the air": the same
// BTDM controller also runs BLE, so the demo brings up classic (name +
// discoverable + SPP server) and a BLE advertisement side by side.
//
// Verdicts read off the peer scanner:
//   BLE advertisement visible, classic inquiry still silent
//     -> radio + PHY are alive; the fault is BREDR-specific (controller
//        config / scan-mode timing / BREDR RF calibration).
//   BLE advertisement also invisible
//     -> common path: the radio itself never started (clock, PHY bring-up,
//        controller task) - everything else is moot until that is fixed.
//
// Build: llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"
	_ "unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

//go:linkname btClockDump C.llgo_bt_clock_dump
func btClockDump()

func main() {
	println("=== bt-radio-probe: classic + BLE side by side ===")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("B1 PASS bt.Init ready=", bt.Ready())

	if err := ble.Init(); err != nil {
		println("WARN ble.Init:", err.Error())
	} else {
		btClockDump()
		op, err := ble.StartAdvertising(ble.AdvParams{Name: "s31-radioprobe"})
		if err != nil {
			println("FAIL StartAdvertising:", err.Error())
		} else {
			println("adv submitted op=", int(op))
		}
	}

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
	println("SPP listening SCN=1; scanning window open (classic + BLE)")

	for i := 0; i < 90; i++ {
		time.Sleep(2 * time.Second)
		println("alive", i)
	}
}
