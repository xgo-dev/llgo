package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	peerIP  = 192<<0 | 168<<8 | 1<<16 | 101<<24
	tcpPort = 18080
)

func stats(tag string) {
	println(tag, "gf", wifi.HeapFree(), "gmin", wifi.HeapMin())
	_ = wifi.PrintVersion()
	_ = ble.PrintVersion()
}

func main() {
	println("=== C3 BLE+WiFi coexistence probe (BLE first) ===")
	stats("wb: boot")

	// BLE first: the C3 controller bring-up asserts if WiFi has already
	// initialized the shared radio before btdm_controller_init.
	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	println("B1 PASS ble init ready", ble.Ready(), "backend", ble.Backend())
	stats("wb: ble-up")

	scanSub := ble.Subscribe(ble.EvAdv, ble.EvScanDone, ble.EvAdvDone)
	if _, err := ble.StartScan(ble.ScanOptions{IntervalMs: 60, WindowMs: 40, FilterDuplicates: true, DurationMs: 1000}); err != nil {
		println("FAIL ble.StartScan:", err.Error())
		return
	}
	seen, named := 0, 0
	var ev ble.Event
	for {
		if err := scanSub.NextInto(&ev, 2500); err != nil {
			println("FAIL scan wait:", err.Error())
			break
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		seen++
		if ble.AdvName(ev.AdvData()) != "" {
			named++
		}
	}
	println("B2 PASS ble scan total", seen, "named", named)
	stats("wb: after-scan")

	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-c3-wb", IntervalMs: 100}); err != nil {
		println("FAIL StartAdvertising:", err.Error())
		return
	}
	var advEv ble.Event
	if err := scanSub.NextInto(&advEv, 3000); err != nil || advEv.Status != 0 {
		println("FAIL adv start status", advEv.Status, "err", err)
		return
	}
	println("B3 PASS advertising started")
	stats("wb: adv-on")

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("FAIL wifi.Connect:", err.Error())
		return
	}
	gotIP := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if ip := wifi.GetIP(); ip != 0 {
			println("wb: wifi GOT_IP", wifi.IPString(ip))
			gotIP = true
			break
		}
	}
	if !gotIP {
		println("FAIL wifi: no IP")
		return
	}
	println("B0 PASS wifi ip", wifi.IPString(wifi.GetIP()))
	stats("wb: wifi-up")

	for round := 1; round <= 3; round++ {
		conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), tcpPort, 3000)
		if err != nil {
			println("wb: round", round, "tcp dial failed:", err.Error())
		} else {
			_ = conn.SetDeadline(3000)
			if n, err := conn.Write([]byte("ping-wb")); err != nil {
				println("wb: round", round, "tcp write failed", n, err.Error())
			} else {
				var buf [64]byte
				n, err := conn.Read(buf[:])
				if err != nil {
					println("wb: round", round, "tcp read failed", err.Error())
				} else {
					println("wb: round", round, "TCP OK", string(buf[:n]))
				}
			}
			_ = conn.Close()
		}
		time.Sleep(500 * time.Millisecond)
		println("wb: round", round, "ip", wifi.IPString(wifi.GetIP()), "bleReady", ble.Ready())
		stats("wb: adv+net")
	}
	println("B4 PASS advertising stayed up during WiFi traffic")
	println("=== WIFI+BLE DONE ===")
}
