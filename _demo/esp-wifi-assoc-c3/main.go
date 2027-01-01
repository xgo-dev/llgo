package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("assoc: start")
	if err := wifi.Setup(); err != nil {
		println("assoc: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("assoc: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("assoc: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("assoc: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("assoc: start failed:", err.Error())
		return
	}
	println("assoc: started")
	if err := wifi.ScanStart(true); err != nil {
		println("assoc: scan start failed:", err.Error())
	} else {
		scan, ferr := wifi.ScanFetch(8)
		if ferr != nil {
			println("assoc: scan fetch failed:", ferr.Error())
		} else {
			println("assoc: scan results", len(scan))
		}
	}
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("assoc: connect failed:", err.Error())
		return
	}
	println("assoc: connect requested")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
		switch ev.Kind {
		case wifi.EvStaConnected:
			println("assoc: CONNECTED", "ip", wifi.IPString(wifi.GetIP()))
			_ = wifi.Disconnect()
			time.Sleep(100 * time.Millisecond)
			println("assoc: PASS")
			return
		case wifi.EvStaDisconnected:
			println("assoc: disconnected reason", ev.Aux)
			return
		case wifi.EvGotIP:
			println("assoc: GOT_IP", wifi.IPString(ev.IP))
		}
	}
	println("assoc: timeout")
}
