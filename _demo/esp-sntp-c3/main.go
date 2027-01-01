package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/sntp"
	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("sntp: start")
	if err := wifi.Setup(); err != nil {
		println("sntp: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("sntp: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("sntp: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("sntp: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("sntp: start failed:", err.Error())
		return
	}
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("sntp: connect failed:", err.Error())
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
		if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("sntp: disconnected", ev.Aux)
			return
		}
	}
	if ip == 0 {
		println("sntp: no ip")
		return
	}
	println("sntp: ip", wifi.IPString(ip))
	sec, err := sntp.Sync("192.168.1.101", 3000, 3)
	if err != nil {
		println("sntp: sync failed:", err.Error())
		return
	}
	now, ok := wallclock.Now()
	println("sntp: synced", sec, "wall", now, "valid", ok, "time", time.Now().Unix())
	if ok && now > 1700000000 {
		println("sntp: PASS")
	} else {
		println("sntp: FAIL")
	}
}
