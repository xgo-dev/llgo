// ESP32-S3 bare-metal Wi-Fi STA + NimBLE BLE coexistence probe.
//
// It brings up Wi-Fi STA and DHCP, starts BLE, runs an active BLE scan while
// issuing TCP echo requests over the Wi-Fi link, then starts BLE advertising
// and does one more TCP request. Build with -tags ble_first to check that a
// live BLE controller survives WiFi Setup.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func initBLE() bool {
	if err := ble.Init(); err != nil {
		println("wbs3: FAIL ble.Init:", err.Error())
		return false
	}
	println("wbs3: B1 PASS ble init ready", ble.Ready(), "backend", ble.Backend())
	return true
}

func startWiFi() uint32 {
	if err := wifi.Setup(); err != nil {
		println("wbs3: FAIL wifi.Setup:", err.Error())
		return 0
	}
	if err := wifi.EventsRegister(); err != nil {
		println("wbs3: FAIL wifi.EventsRegister:", err.Error())
		return 0
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("wbs3: FAIL wifi.SetModeSTA:", err.Error())
		return 0
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("wbs3: FAIL wifi.SetSTA:", err.Error())
		return 0
	}
	if err := wifi.Start(); err != nil {
		println("wbs3: FAIL wifi.Start:", err.Error())
		return 0
	}
	aps, err := wifi.Scan(wifi.ScanOptions{})
	if err != nil {
		println("wbs3: FAIL wifi.Scan:", err.Error())
		return 0
	}
	found := false
	for i := range aps {
		if aps[i].SsidString() == wifiSSID {
			found = true
			break
		}
	}
	println("wbs3: wifi scan aps", len(aps), "ap", found)
	if !found {
		println("wbs3: FAIL wifi ssid not found")
		return 0
	}
	sub := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP, wifi.EvLostIP)
	defer sub.Close()
	if err := wifi.Connect(); err != nil {
		println("wbs3: FAIL wifi.Connect:", err.Error())
		return 0
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := sub.Next(1000)
		if err != nil {
			continue
		}
		if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
			println("wbs3: W1 PASS wifi ip", wifi.IPString(ev.IP))
			return ev.IP
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("wbs3: FAIL wifi disconnected reason", ev.Aux)
			return 0
		}
	}
	println("wbs3: FAIL wifi no ip")
	return 0
}

func tcpEcho(peerIP uint32, round int) bool {
	conn, err := espnet.Dial(peerIP, 18080, 3000)
	if err != nil {
		println("wbs3: round", round, "tcp dial failed:", err.Error())
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(3000)
	if _, err := conn.Write([]byte("ping-wb")); err != nil {
		println("wbs3: round", round, "tcp write failed:", err.Error())
		return false
	}
	var buf [64]byte
	n, err := conn.Read(buf[:])
	if err != nil {
		println("wbs3: round", round, "tcp read failed:", err.Error())
		return false
	}
	println("wbs3: W2 round", round, "TCP OK", string(buf[:n]))
	return true
}

func main() {
	println("wbs3: start")
	var ip uint32
	if bleFirst {
		if !initBLE() {
			return
		}
		ip = startWiFi()
	} else {
		ip = startWiFi()
		if ip == 0 {
			return
		}
		if !initBLE() {
			return
		}
	}
	if ip == 0 {
		return
	}
	println("wbs3: both up ip", wifi.IPString(ip), "bleReady", ble.Ready(), "bleFirst", bleFirst)

	peerIP, err := espnet.Resolve(peerHost)
	if err != nil {
		println("wbs3: FAIL resolve:", err.Error())
		return
	}
	println("wbs3: resolve", wifi.IPString(peerIP))

	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone, ble.EvAdvDone)
	defer sub.Close()
	scanDone := make(chan int, 1)
	if _, err := ble.StartScan(ble.ScanOptions{IntervalMs: 100, WindowMs: 40, FilterDuplicates: true, DurationMs: 3000}); err != nil {
		println("wbs3: FAIL ble.StartScan:", err.Error())
		return
	}
	go func() {
		seen := 0
		var ev ble.Event
		for {
			if err := sub.NextInto(&ev, 5000); err != nil {
				println("wbs3: FAIL scan wait:", err.Error())
				scanDone <- -1
				return
			}
			if ev.Kind == ble.EvScanDone {
				scanDone <- seen
				return
			}
			if ev.Kind == ble.EvAdv {
				seen++
			}
		}
	}()

	fails := 0
	time.Sleep(200 * time.Millisecond)
	for round := 1; round <= 5; round++ {
		if !tcpEcho(peerIP, round) {
			fails++
		}
		time.Sleep(300 * time.Millisecond)
	}
	seen := -1
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case seen = <-scanDone:
			goto scanned
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}
scanned:
	if seen <= 0 {
		println("wbs3: FAIL ble scan seen", seen)
		fails++
	} else {
		println("wbs3: B2 PASS ble scan seen", seen, "during wifi tcp")
	}

	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-s3-wb", IntervalMs: 100}); err != nil {
		println("wbs3: FAIL ble.StartAdvertising:", err.Error())
		fails++
	} else {
		var advEv ble.Event
		if err := sub.NextInto(&advEv, 3000); err != nil || advEv.Status != 0 {
			println("wbs3: FAIL ble adv status", advEv.Status, "err", err)
			fails++
		} else {
			println("wbs3: B3 PASS ble advertising")
		}
	}
	if !tcpEcho(peerIP, 6) {
		fails++
	}
	println("wbs3: mem heapFree", wifi.HeapFree(), "min", wifi.HeapMin(),
		"internal", wifi.HeapInternalFree(), "spiram", wifi.HeapSpiramFree(),
		"bleReady", ble.Ready())
	if fails == 0 {
		println("wbs3: PASS")
	} else {
		println("wbs3: FAIL fails", fails)
	}
}
