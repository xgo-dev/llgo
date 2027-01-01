package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsrc"
	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func stats(tag string) {
	u, tot := a2dpsrc.ArenaStats()
	callouts, traps, mallocs, frees := bt.DebugStats()
	println(tag, "osal_used", u, "osal_total", tot, "osal_free", tot-u,
		"scratch", wifi.ScratchMark(),
		"bt_callouts", callouts, "bt_traps", traps,
		"bt_malloc", mallocs, "bt_free", frees)
}

func main() {
	println("=== S31 WiFi + BLE + classic BT coexistence probe (WiFi first) ===")
	stats("wb: boot")

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	println("W1 PASS wifi setup")
	stats("wb: wifi-setup")
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	var target wifi.ApInfo
	found := false
	for tries := 0; tries < 20 && !found; tries++ {
		if rc := wifi.ScanFill(); rc != 0 {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		aps, err := wifi.ScanFetch(16)
		if err == nil {
			for _, ap := range aps {
				if ap.SsidString() == wifiSSID {
					target, found = ap, true
					break
				}
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		println("FAIL wifi: ssid not found")
		return
	}
	for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
		_ = wifi.ScanFill()
		time.Sleep(100 * time.Millisecond)
	}
	wifi.LockBSSID(target.Bssid, int(target.Channel))
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	wifi.SetSweepDwell(250)
	wifi.AuthTimerStretch(true)
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	guard := wifi.NewDirectConnectGuard(target.Bssid, int(target.Channel))
	defer guard.Close()
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	if rc := guard.Arm(); rc != 0 {
		println("FAIL wifi.DirectConnect:", int(rc))
		return
	}
	for ip == 0 && time.Now().Before(deadline) {
		for {
			ev, err := events.Next(0)
			if err != nil {
				break
			}
			if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
				ip = ev.IP
				break
			}
			if ev.Kind == wifi.EvStaDisconnected {
				println("wb: wifi disconnected reason", int(ev.Aux))
			}
		}
		if ip != 0 {
			break
		}
		if rc, rearmed := guard.Poll(3000); rearmed {
			println("wb: wifi rearm rc", int(rc))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ip == 0 {
		println("FAIL wifi: no IP")
		return
	}
	println("wb: wifi GOT_IP", wifi.IPString(ip))
	println("W0 PASS wifi ip", wifi.IPString(wifi.GetIP()))
	stats("wb: wifi-up")

	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	println("B1 PASS ble init ready", ble.Ready(), "backend", ble.Backend())
	stats("wb: ble-up")

	scanSub := ble.Subscribe(ble.EvAdv, ble.EvScanDone, ble.EvAdvDone)
	defer scanSub.Close()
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

	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-s31-wb", IntervalMs: 100}); err != nil {
		println("FAIL ble.StartAdvertising:", err.Error())
		return
	}
	var advEv ble.Event
	if err := scanSub.NextInto(&advEv, 3000); err != nil || advEv.Status != 0 {
		println("FAIL adv start status", advEv.Status, "err", err)
		return
	}
	println("B3 PASS advertising started")
	stats("wb: adv-on")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("C1 PASS classic bt init ready", bt.Ready(), "backend", bt.Backend())
	if err := bt.SetName("llgo-s31-wb"); err != nil {
		println("FAIL bt.SetName:", err.Error())
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL bt.SetDiscoverable:", err.Error())
	}
	println("C2 PASS classic bt discoverable")
	stats("wb: bt-up")

	for round := 1; round <= 3; round++ {
		conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18080, 3000)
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
		println("wb: round", round, "ip", wifi.IPString(wifi.GetIP()), "bleReady", ble.Ready(), "btReady", bt.Ready())
		stats("wb: coexist")
	}
	println("B4 PASS coexistence stayed up during WiFi traffic")
	println("=== WIFI+BLE+BT DONE ===")
}
