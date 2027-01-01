// SoftAP validation demo for ESP32-S31: bring up an open AP, report the
// built-in DHCP leases, and echo TCP data on port 18080.
package main

import (
	"time"

	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("ap: start")
	if err := wifi.Setup(); err != nil {
		println("ap: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("ap: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeAP(); err != nil {
		println("ap: mode failed:", err.Error())
		return
	}
	if err := wifi.SetAP(wifi.APConfig{
		SSID:     "llgo-s31-ap",
		Channel:  1,
		MaxSTA:   4,
		AuthMode: wifi.AuthOpen,
	}); err != nil {
		println("ap: setap failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("ap: start wifi failed:", err.Error())
		return
	}
	ip, err := wifi.GetAPIP()
	if err != nil {
		println("ap: getapip failed:", err.Error())
		return
	}
	println("ap: up ip", wifi.IPString(ip))
	sub := wifi.Subscribe(wifi.EvAPStart, wifi.EvAPStaConnected,
		wifi.EvAPStaDisconnected, wifi.EvAPStaIPAssigned)
	defer sub.Close()

	l, err := espnet.Listen(18080)
	if err != nil {
		println("ap: listen failed:", err.Error())
		return
	}
	defer l.Close()
	println("ap: listen 18080")
	lastStation := ""

	for {
		for {
			ev, err := sub.Next(0)
			if err != nil {
				break
			}
			switch ev.Kind {
			case wifi.EvAPStart:
				println("ap: AP_START")
			case wifi.EvAPStaConnected:
				println("ap: sta connected aid", int(ev.Aux))
			case wifi.EvAPStaDisconnected:
				println("ap: sta disconnected reason", int(ev.Aux))
			case wifi.EvAPStaIPAssigned:
				println("ap: sta ip", wifi.IPString(ev.IP))
			}
		}
		if st, err := wifi.APStations(); err == nil && len(st) > 0 {
			s := st[0]
			line := s.MACString() + " " + wifi.IPString(s.IP)
			if line != lastStation {
				lastStation = line
				println("ap: station", s.MACString(), "rssi", int(s.RSSI), "ip", wifi.IPString(s.IP))
			}
		} else {
			lastStation = ""
		}
		_ = l.SetDeadline(1000)
		c, err := l.Accept()
		if err != nil {
			continue
		}
		_ = c.SetDeadline(5000)
		var buf [128]byte
		if n, err := c.Read(buf[:]); err == nil && n > 0 {
			println("ap: tcp got", n)
			_, werr := c.Write(buf[:n])
			if werr != nil {
				println("ap: tcp write failed:", werr.Error())
			} else {
				println("ap: tcp echo ok", n)
			}
		} else if err != nil {
			println("ap: tcp read failed:", err.Error())
		}
		_ = c.Close()
		time.Sleep(10 * time.Millisecond)
	}
}
