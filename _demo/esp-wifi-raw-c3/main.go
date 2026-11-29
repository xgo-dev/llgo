// C3 gate sequence. Each gate prints one fixed marker line; per-gate emu
// logs land in the session artifacts (wifi-osal-c3/logs/).
//
//	gate W1  esp_wifi_init returns ESP_OK with the OSAL table installed
//	gate W2  set_mode(STA) + start, WIFI_EVENT_STA_START reaches Go
//	gate W3  scan -> SCAN_DONE -> non-empty AP records
//	gate W4  connect + DHCP over the pp data plane
package main

import (
	"espwifirawc3/osal"
	"runtime"
	"time"
)

func waitEvent(id int32, timeout time.Duration) (osal.Event, bool) {
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-osal.Events():
			if ev.ID == id {
				return ev, true
			}
			println("wifi-raw-c3: event id=", int(ev.ID))
		case <-deadline:
			return osal.Event{}, false
		}
	}
}

func main() {
	osal.Boot()
	println("wifi-raw-c3: boot")
	osal.IntrInit()
	println("wifi-raw-c3: gate W1 init")
	if rc := osal.WifiInit(); rc != 0 {
		println("wifi-raw-c3: GATE W1 FAIL rc=", rc)
		return
	}
	println("wifi-raw-c3: GATE W1 OK")

	println("wifi-raw-c3: gate W2 start sta")
	if rc := osal.WifiSetMode(osal.ModeSTA); rc != 0 {
		println("wifi-raw-c3: GATE W2 FAIL set_mode rc=", rc)
		return
	}
	if rc := osal.WifiStart(); rc != 0 {
		println("wifi-raw-c3: GATE W2 FAIL start rc=", rc)
		return
	}
	if _, ok := waitEvent(osal.EvStaStart, 30*time.Second); !ok {
		println("wifi-raw-c3: GATE W2 FAIL no STA_START event")
		return
	}
	println("wifi-raw-c3: GATE W2 OK")

	println("wifi-raw-c3: gate W3 scan")
	runtime.Gosched()
	if rc := osal.WifiScanStart(0, false, false); rc != 0 {
		println("wifi-raw-c3: GATE W3 FAIL scan_start rc=", rc)
		return
	}
	if _, ok := waitEvent(osal.EvScanDone, 45*time.Second); !ok {
		osal.EventHistogram()
		println("wifi-raw-c3: GATE W3 FAIL no SCAN_DONE event")
		return
	}
	n, rc := osal.WifiScanGetApNum()
	if rc != 0 {
		println("wifi-raw-c3: GATE W3 FAIL get_ap_num rc=", rc)
		return
	}
	println("wifi-raw-c3: scan ap num=", int(n))
	aps, rc := osal.WifiScanGetApRecords(n)
	if rc != 0 || len(aps) == 0 {
		println("wifi-raw-c3: GATE W3 FAIL records rc=", rc>>16)
		return
	}
	for i, ap := range aps {
		ssid := ""
		for _, c := range ap.SSID {
			if c == 0 {
				break
			}
			ssid += string(rune(c))
		}
		println("wifi-raw-c3: ap[", i, "] ssid=", ssid, " ch=", int(ap.Channel), " rssi=", int(ap.RSSI))
	}
	println("wifi-raw-c3: GATE W3 OK")

	println("wifi-raw-c3: done (W1-W3 probe)")
}
