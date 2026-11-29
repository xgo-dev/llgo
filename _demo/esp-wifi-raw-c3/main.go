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
	time.Sleep(200 * time.Millisecond)
	println("wifi-raw-c3: done (W1 probe)")
}
