package main

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("ip: start")
	if err := wifi.Setup(); err != nil {
		println("ip: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("ip: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("ip: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("ip: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("ip: start failed:", err.Error())
		return
	}
	println("ip: started")
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP, wifi.EvLostIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("ip: connect failed:", err.Error())
		return
	}
	println("ip: connect requested")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
		switch ev.Kind {
		case wifi.EvStaConnected:
			println("ip: CONNECTED ip", wifi.IPString(wifi.GetIP()))
		case wifi.EvGotIP:
			println("ip: GOT_IP", wifi.IPString(ev.IP))
			if ev.IP != 0 {
				println("ip: PASS")
				return
			}
		case wifi.EvLostIP:
			println("ip: LOST_IP")
		case wifi.EvStaDisconnected:
			println("ip: disconnected reason", ev.Aux)
		}
	}
	println("ip: timeout", wifi.IPString(wifi.GetIP()))
}
