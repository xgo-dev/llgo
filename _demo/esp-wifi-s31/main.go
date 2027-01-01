package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("conn: start")
	if err := wifi.Setup(); err != nil {
		println("conn: setup failed:", err.Error())
		return
	}
	println("conn: setup ok")
	if err := wifi.EventsRegister(); err != nil {
		println("conn: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("conn: mode failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("conn: start wifi failed:", err.Error())
		return
	}
	println("conn: started")

	for tries := 0; tries < 20; tries++ {
		rc := wifi.ScanFill()
		if rc == 0 {
			break
		}
		println("conn: scanfill try", tries, "rc", int(rc))
		time.Sleep(100 * time.Millisecond)
	}
	println("conn: fill n", wifi.LastScanNum())
	aps, err := wifi.ScanFetch(16)
	if err != nil {
		println("conn: scan err:", err.Error())
	} else {
		println("conn: scan n", len(aps))
	}
	var target wifi.ApInfo
	found := false
	for _, ap := range aps {
		if ap.SsidString() == wifiSSID {
			target = ap
			found = true
			break
		}
	}
	if !found {
		println("conn: ssid not found")
		return
	}
	println("conn: target ch", int(target.Channel), "rssi", int(target.Rssi))

	println("conn: bsslist", wifi.BssListHas(target.Bssid))
	for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
		rc := wifi.ScanFill()
		println("conn: scanfill2 try", tries, "rc", int(rc))
		time.Sleep(100 * time.Millisecond)
	}
	println("conn: bsslist after", wifi.BssListHas(target.Bssid))
	wifi.LockBSSID(target.Bssid, int(target.Channel))
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("conn: setsta failed:", err.Error())
		return
	}
	wifi.SetSweepDwell(250)
	wifi.AuthTimerStretch(true)
	sub := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer sub.Close()
	if rc := wifi.DirectConnect(target.Bssid, int(target.Channel)); rc != 0 {
		println("conn: direct connect rc", int(rc))
	}
	println("conn: connect issued")
	for i := 0; i < 600; i++ {
		for {
			ev, err := sub.Next(0)
			if err != nil {
				break
			}
			println("conn: event kind", int(ev.Kind), "aux", int(ev.Aux), "ip", wifi.IPString(ev.IP))
			if ev.Kind == wifi.EvStaConnected {
				println("conn: CONNECTED ip", wifi.IPString(wifi.GetIP()))
			}
			if ev.Kind == wifi.EvGotIP {
				println("conn: GOT_IP", wifi.IPString(ev.IP))
				time.Sleep(100 * time.Millisecond)
				return
			}
			if ev.Kind == wifi.EvStaDisconnected {
				println("conn: disconnected")
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	println("conn: timeout ip", wifi.IPString(wifi.GetIP()))
}
