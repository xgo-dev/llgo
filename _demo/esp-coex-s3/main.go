// Command esp-coex-s3 verifies ESP32-S3 baremetal WiFi + BLE coexistence:
// the WiFi STA stays associated and drives DNS + TCP traffic through the
// stdlib net package (pkg/esp/lwip) while the NimBLE host runs an active
// BLE scan, exercising the shared 2.4 GHz radio through libcoexist.a.
//
// Build:
//
//	llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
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
	println("=== esp32s3 baremetal WiFi + stdlib net + BLE coexistence ===")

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
		println("NO creds_local.go - abort")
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
	println("S1 PASS WiFi connected IP=", wifi.IPString(ip))

	// 2. Bring up BLE alongside the active WiFi connection.
	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	_ = ble.PrintVersion()
	println("S2 PASS BLE init+sync while WiFi active backend=", ble.Backend())

	// 3. Run BLE active scan AND stdlib net HTTP requests CONCURRENTLY.
	bleDone := make(chan int, 1)
	scanStart := time.Now()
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

	// Give BLE scan 300ms head start so the WiFi TCP runs right in the
	// middle of active BLE RF RX. Then keep fetching HTTP while the scan
	// stays live, so drops and latency during the 4 s scan window show up
	// in the counters.
	time.Sleep(300 * time.Millisecond)
	loopStart := time.Now()
	tries, fails, totalMs, maxMs := 0, 0, 0, 0
	var lastStatus string
	var seen int
	for {
		select {
		case seen = <-bleDone:
			if seen <= 0 {
				println("FAIL coex BLE scan seen=", seen)
				return
			}
			goto scanFinished
		default:
		}
		tries++
		f0 := time.Now()
		if st, ok := httpFetch(coexHost); ok {
			lastStatus = st
		} else {
			fails++
		}
		d := int(time.Since(f0).Milliseconds())
		totalMs += d
		if d > maxMs {
			maxMs = d
		}
		time.Sleep(500 * time.Millisecond)
	}

scanFinished:
	avgMs := 0
	if tries > 0 {
		avgMs = totalMs / tries
	}
	println("S3 PASS WiFi+net during BLE scan tries=", tries, "fails=", fails,
		"avgMs=", avgMs, "maxMs=", maxMs,
		"loopMs=", int(time.Since(loopStart).Milliseconds()), "status=", lastStatus)
	if fails > 0 {
		println("FAIL coex wifi http drops:", fails)
		return
	}
	println("S4 PASS BLE scan during WiFi HTTP seen=", seen,
		"scanMs=", int(time.Since(scanStart).Milliseconds()))

	_ = ble.Deinit()
	println("S5 PASS coex cleanup wifiArenaFree=", wifi.HeapFree())
	println("=== ALL DONE (COEX S1-S5 PASS) ===")
}

func httpFetch(host string) (string, bool) {
	conn, err := net.DialTimeout("tcp", host+":80", 10*time.Second)
	if err != nil {
		println("FAIL coex net.DialTimeout:", err.Error())
		return "", false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := io.WriteString(conn, "GET / HTTP/1.0\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); err != nil {
		println("FAIL coex conn.Write:", err.Error())
		return "", false
	}
	buf := make([]byte, 128)
	rn, err := conn.Read(buf)
	if err != nil && rn == 0 {
		println("FAIL coex conn.Read:", err.Error())
		return "", false
	}
	lineEnd := rn
	for i := 0; i < rn; i++ {
		if buf[i] == '\r' || buf[i] == '\n' {
			lineEnd = i
			break
		}
	}
	return string(buf[:lineEnd]), true
}
