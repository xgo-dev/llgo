// Command esp-wifips-s3 probes the ESP32-S3 station modem power-save modes
// (wifi.SetPowerSave/GetPowerSave): the readback of each mode, the downlink
// latency of an ordinary HTTP fetch and of a server-delayed response (station
// idle in modem sleep), the station staying associated, whether a scan
// disturbs the setting, and the interaction with the pm NoLightSleep lock.
//
// Build:
//
//	llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32s3 wifi power-save probe ===")

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	// S0: no station interface yet (driver mode NULL): the documented
	// contract is ESP_ERR_WIFI_MODE (0x3005).
	if err := wifi.SetPowerSave(wifi.PowerSaveMinModem); err != nil {
		println("S0 SetPowerSave before a mode err:", err.Error())
	} else {
		println("S0 SetPowerSave before a mode: no error (contract mismatch)")
	}
	if ps, err := wifi.GetPowerSave(); err != nil {
		println("S0 GetPowerSave before a mode err:", err.Error())
	} else {
		println("S0 GetPowerSave before a mode =", ps.String())
	}

	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	// Out-of-range enum: ESP_ERR_INVALID_ARG (0x102).
	if err := wifi.SetPowerSave(wifi.PowerSaveMode(3)); err != nil {
		println("S0 SetPowerSave(3) err:", err.Error())
	} else {
		println("S0 SetPowerSave(3): no error (contract mismatch)")
	}
	if ps, err := wifi.GetPowerSave(); err != nil {
		println("S0 GetPowerSave after SetModeSTA err:", err.Error())
	} else {
		println("S0 GetPowerSave after SetModeSTA =", ps.String())
	}

	// Before Start: IDF docs recommend choosing the PS mode right after
	// esp_wifi_init, so set it here and see whether Start keeps it.
	if err := wifi.SetPowerSave(wifi.PowerSaveMinModem); err != nil {
		println("NOTE pre-start SetPowerSave err:", err.Error())
	} else if ps, err := wifi.GetPowerSave(); err == nil {
		println("pre-start PS after SetPowerSave(MIN_MODEM) =", ps.String())
	}

	var disconnects atomic.Int32
	evSub := wifi.Subscribe(wifi.EvStaDisconnected)
	defer evSub.Close()
	go func() {
		for {
			ev, err := evSub.Next(60000)
			if err != nil {
				return
			}
			if ev.Kind == wifi.EvStaDisconnected {
				disconnects.Add(1)
			}
		}
	}()

	staStartSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	_, _ = staStartSub.Next(5000)
	staStartSub.Close()

	if ps, err := wifi.GetPowerSave(); err != nil {
		println("FAIL GetPowerSave after Start:", err.Error())
		return
	} else {
		println("S1 PS after Start =", ps.String())
	}

	if wifiSSID == "" {
		println("NO creds_local.go - abort")
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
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
	println("S2 WiFi connected IP=", wifi.IPString(ip))

	// S3: each mode: readback, then fast fetches (idle gap between them so
	// modem sleep actually engages) and delayed-response fetches.
	for _, mode := range []wifi.PowerSaveMode{wifi.PowerSaveNone, wifi.PowerSaveMinModem, wifi.PowerSaveMaxModem} {
		if err := wifi.SetPowerSave(mode); err != nil {
			println("FAIL SetPowerSave", mode.String(), err.Error())
			continue
		}
		got, err := wifi.GetPowerSave()
		if err != nil {
			println("FAIL GetPowerSave", mode.String(), err.Error())
			continue
		}
		println("== mode", mode.String(), "readback", got.String(), "match", got == mode)

		ok, minMs, avgMs, maxMs := timedFetches(psFastHost, "/", 5, 1000*time.Millisecond)
		println("   fast GET", psFastHost, "ok=", ok, "minMs=", minMs, "avgMs=", avgMs, "maxMs=", maxMs)

		ok, minMs, avgMs, maxMs = timedFetches(psDelayHost, psDelayPath, 3, 300*time.Millisecond)
		println("   delayed GET", psDelayHost+psDelayPath, "ok=", ok, "minMs=", minMs, "avgMs=", avgMs, "maxMs=", maxMs)

		println("   still connected ip=", wifi.GetIP() != 0, "disconnects=", disconnects.Load())
	}

	// S4: a scan while MIN_MODEM is in effect: does the PS setting survive?
	_ = wifi.SetPowerSave(wifi.PowerSaveMinModem)
	aps, err := wifi.Scan(wifi.ScanOptions{Max: 8, TimeoutMs: 12000})
	if err != nil {
		println("NOTE wifi.Scan err:", err.Error())
	} else {
		println("S4 scan aps=", len(aps))
	}
	if ps, err := wifi.GetPowerSave(); err == nil {
		println("   PS after scan =", ps.String())
	}

	// S5: auto light sleep request while the WiFi driver holds its
	// NoLightSleep lock: the policy must veto the idle sleep.
	if err := pm.Configure(pm.Config{MaxFreqMHz: pm.Freq240MHz, MinFreqMHz: pm.Freq80MHz, LightSleep: true}); err != nil {
		println("FAIL pm.Configure:", err.Error())
	} else {
		st := pm.GetStats()
		println("S5 pm lightSleepAllowed=", st.LightSleep, "freq=", st.FreqMHz,
			"lightSleeps=", st.LightSleeps)
	}
	println("   pm locks:", pm.DumpLocks())

	println("=== DONE (disconnects=", disconnects.Load(), ") ===")
}

// timedFetches runs n HTTP/1.0 GET requests, sleeping gap before each so the
// station is idle when the next packet arrives.
func timedFetches(host, path string, n int, gap time.Duration) (ok int, minMs, avgMs, maxMs int) {
	total := 0
	minMs = 1 << 30
	for i := 0; i < n; i++ {
		time.Sleep(gap)
		ms, good := httpGet(host, path)
		if !good {
			continue
		}
		ok++
		total += ms
		if ms < minMs {
			minMs = ms
		}
		if ms > maxMs {
			maxMs = ms
		}
	}
	if ok == 0 {
		return 0, 0, 0, 0
	}
	return ok, minMs, total / ok, maxMs
}

func httpGet(host, path string) (int, bool) {
	t0 := time.Now()
	conn, err := net.DialTimeout("tcp", host+":80", 10*time.Second)
	if err != nil {
		println("   fail dial", host, err.Error())
		return 0, false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	req := "GET " + path + " HTTP/1.0\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		println("   fail write", host, err.Error())
		return 0, false
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	ms := int(time.Since(t0).Milliseconds())
	if n == 0 || (err != nil && n == 0) {
		println("   fail read", host, err)
		return 0, false
	}
	return ms, true
}
