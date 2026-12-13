package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

func main() {
	println("=== esp32c3 baremetal pkg/esp/ble probe ===")

	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	_ = ble.PrintVersion()
	println("B1 PASS init+sync backend=", ble.Backend(), "ready=", ble.Ready())

	// 2. Active BLE scan in real RF environment for 3 seconds.
	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone)
	if _, err := ble.StartScan(ble.ScanOptions{
		IntervalMs:       60,
		WindowMs:         40,
		FilterDuplicates: true,
		DurationMs:       3000,
	}); err != nil {
		sub.Close()
		println("FAIL ble.StartScan:", err.Error())
		return
	}

	var seen int
	var named int
	for {
		ev, err := sub.Next(4500)
		if err != nil {
			println("FAIL scan wait:", err.Error())
			sub.Close()
			return
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		if ev.Kind == ble.EvAdv {
			seen++
			name := ble.AdvName(ev.AdvData())
			if name != "" {
				named++
			}
			if seen <= 8 {
				println("  ADV #", seen, "addr=", ble.AddrString(ev.Addr), "rssi=", ev.Rssi, "name=", name)
			}
		}
	}
	sub.Close()
	println("B2 PASS scan total=", seen, "named=", named)

	// 3. Peripheral GATT service declaration + connectable advertising.
	svcUUID := ble.UUID16(0xFFF0)
	chrUUID := ble.UUID16(0xFFF1)
	if err := ble.AddService(svcUUID, 4); err != nil {
		println("FAIL ble.AddService:", err.Error())
		return
	}
	if err := ble.AddCharacteristic(svcUUID, chrUUID, ble.PropRead|ble.PropWrite|ble.PropNotify); err != nil {
		println("FAIL ble.AddCharacteristic:", err.Error())
		return
	}
	if err := ble.CommitServices(); err != nil {
		println("FAIL ble.CommitServices:", err.Error())
		return
	}
	h, err := ble.LocalHandle(chrUUID)
	if err != nil {
		println("FAIL ble.LocalHandle:", err.Error())
		return
	}
	if err := ble.WriteCharValue(h, []byte("llgo-c3-ble")); err != nil {
		println("FAIL ble.WriteCharValue:", err.Error())
		return
	}
	advSub := ble.Subscribe(ble.EvAdvDone)
	defer advSub.Close()
	if _, err := ble.StartAdvertising(ble.AdvParams{
		Name:       "llgo-c3-ble",
		IntervalMs: 100,
	}); err != nil {
		println("FAIL ble.StartAdvertising:", err.Error())
		return
	}
	if ev, err := advSub.Next(3000); err != nil || ev.Status != 0 {
		println("FAIL adv start confirm status=", ev.Status, "err=", err)
		return
	}
	println("B3 PASS gatts handle=", h, "advertising started")
	time.Sleep(1500 * time.Millisecond)

	if err := ble.StopAdvertising(); err != nil {
		println("FAIL ble.StopAdvertising:", err.Error())
		return
	}
	if ev, err := advSub.Next(3000); err != nil || ev.Status != 0 {
		println("FAIL adv stop confirm status=", ev.Status, "err=", err)
		return
	}
	println("B4 PASS advertising stopped")

	if err := ble.Deinit(); err != nil {
		println("FAIL ble.Deinit:", err.Error())
		return
	}
	println("B5 PASS deinit")
	println("=== ALL DONE (BLE B1-B5 PASS) ===")
}
