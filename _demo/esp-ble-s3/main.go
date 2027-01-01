// ESP32-S3 bare-metal BLE NimBLE smoke: init, scan, advertise.
package main

import "github.com/xgo-dev/llgo/pkg/esp/ble"

func main() {
	println("ble-s3: start")
	if err := ble.Init(); err != nil {
		println("ble-s3: Init failed:", err.Error())
		return
	}
	println("ble-s3: init ok ready=", ble.Ready(), "backend=", ble.Backend())

	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone, ble.EvAdvDone)
	if _, err := ble.StartScan(ble.ScanOptions{IntervalMs: 60, WindowMs: 40, FilterDuplicates: true, DurationMs: 1000}); err != nil {
		println("ble-s3: StartScan failed:", err.Error())
		return
	}
	seen := 0
	var ev ble.Event
	for {
		if err := sub.NextInto(&ev, 5000); err != nil {
			println("ble-s3: scan wait failed:", err.Error())
			return
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		seen++
	}
	println("ble-s3: scan ok seen=", seen)

	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-s3-ble", IntervalMs: 100}); err != nil {
		println("ble-s3: StartAdvertising failed:", err.Error())
		return
	}
	if err := sub.NextInto(&ev, 5000); err != nil || ev.Status != 0 {
		println("ble-s3: adv event failed status=", ev.Status, "err=", err)
		return
	}
	println("ble-s3: adv ok")
	println("ble-s3: DONE")
}
