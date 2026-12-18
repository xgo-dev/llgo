package main

import (
	"io"
	"net"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal WiFi + stdlib net + BLE coexistence ===")

	// 1. Bring up WiFi STA and associate + DHCP.
	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	_ = wifi.PrintVersion()
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	staStartSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	_, _ = staStartSub.Next(5000)
	staStartSub.Close()

	if wifiSSID == "" {
		println("NO creds_local.go — abort")
		return
	}
	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("FAIL wifi.Connect:", err.Error())
		return
	}
	var ip uint32
	for attempt := 0; attempt < 3 && ip == 0; attempt++ {
		ev, err := gotIPSub.Next(15000)
		if err != nil {
			println("FAIL wait EvGotIP:", err.Error())
			return
		}
		if ev.Kind == wifi.EvGotIP {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP")
		return
	}
	println("C1 PASS WiFi connected IP=", wifi.IPString(ip))

	// 2. Bring up BLE alongside active WiFi connection.
	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	_ = ble.PrintVersion()
	println("C2 PASS BLE init+sync while WiFi active")

	// 3. Run BLE active scan AND stdlib net public HTTP request CONCURRENTLY!
	bleDone := make(chan int, 1)
	go func() {
		sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone)
		defer sub.Close()
		if _, err := ble.StartScan(ble.ScanOptions{
			IntervalMs:       100,
			WindowMs:         40,
			FilterDuplicates: true,
			DurationMs:       4000,
		}); err != nil {
			println("FAIL coex ble.StartScan:", err.Error())
			bleDone <- -1
			return
		}
		seen := 0
		for {
			ev, err := sub.Next(6000)
			if err != nil {
				println("FAIL coex ble scan wait:", err.Error())
				bleDone <- -1
				return
			}
			if ev.Kind == ble.EvScanDone {
				break
			}
			if ev.Kind == ble.EvAdv {
				seen++
			}
		}
		bleDone <- seen
	}()

	// Give BLE scan 300ms head start so WiFi TCP runs right in the middle of active BLE RF RX.
	time.Sleep(300 * time.Millisecond)

	const host = "www.baidu.com"
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		println("FAIL coex net.LookupIP:", err)
		return
	}
	conn, err := net.DialTimeout("tcp", host+":80", 10*time.Second)
	if err != nil {
		println("FAIL coex net.DialTimeout:", err.Error())
		return
	}
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	_, _ = io.WriteString(conn, "GET / HTTP/1.0\r\nHost: "+host+"\r\nConnection: close\r\n\r\n")
	buf := make([]byte, 128)
	rn, err := conn.Read(buf)
	conn.Close()
	if err != nil && rn == 0 {
		println("FAIL coex conn.Read:", err.Error())
		return
	}
	lineEnd := rn
	for i := 0; i < rn; i++ {
		if buf[i] == '\r' || buf[i] == '\n' {
			lineEnd = i
			break
		}
	}
	println("C3 PASS WiFi+net during BLE scan:", ips[0].String(), "status=", string(buf[:lineEnd]))

	seen := <-bleDone
	if seen <= 0 {
		println("FAIL coex BLE scan seen=", seen)
		return
	}
	println("C4 PASS BLE scan during WiFi HTTP seen=", seen)

	_ = ble.Deinit()
	println("C5 PASS coex cleanup wifiArenaFree=", wifi.HeapFree())
	println("=== ALL DONE (COEX C1-C5 PASS) ===")
}
