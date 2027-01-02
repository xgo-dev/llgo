// SoftAP validation demo for ESP32-S31: bring up an open AP, report the AP
// address and associated station DHCP leases, and echo TCP data on port 18080.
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
	if apstaMode {
		if err := wifi.SetModeAPSTA(); err != nil {
			println("ap: apsta mode failed:", err.Error())
			return
		}
	} else if err := wifi.SetModeAP(); err != nil {
		println("ap: mode failed:", err.Error())
		return
	}
	apCfg := wifi.APConfig{
		SSID:     "llgo-s31-ap",
		Channel:  1,
		MaxSTA:   4,
		AuthMode: wifi.AuthOpen,
	}
	if wpa2Mode {
		apCfg.Password = "llgopass123"
		apCfg.AuthMode = wifi.AuthWPA2PSK
	}
	if err := wifi.SetAP(apCfg); err != nil {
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
		wifi.EvAPStaDisconnected, wifi.EvAPStaIPAssigned,
		wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer sub.Close()
	if apstaMode {
		// S31's AP_START event arrives a few seconds after Start(); the AP
		// bring-up reconfigures the radio, so wait for it before bringing
		// up the station half of APSTA.
		apStarted := false
		for i := 0; i < 200 && !apStarted; i++ {
			for {
				ev, err := sub.Next(0)
				if err != nil {
					break
				}
				println("ap: sta event", int(ev.Kind), "aux", int(ev.Aux), "ip", wifi.IPString(ev.IP))
				if ev.Kind == wifi.EvAPStart {
					apStarted = true
				}
			}
			if !apStarted {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !apStarted {
			println("ap: AP_START timeout")
			return
		}
		var target wifi.ApInfo
		found := false
		for tries := 0; tries < 20 && !found; tries++ {
			_ = wifi.ScanFill()
			aps, err := wifi.ScanFetch(16)
			if err == nil {
				for _, ap := range aps {
					if ap.SsidString() == staSSID {
						target = ap
						found = true
						break
					}
				}
			}
			if !found {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if !found {
			println("ap: sta ssid not found")
			return
		}
		println("ap: sta target ch", int(target.Channel), "rssi", int(target.Rssi))
		// ScanFetch consumes the blob's scan table; refill it before
		// DirectConnect looks up the BSS record.
		for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
			_ = wifi.ScanFill()
			time.Sleep(100 * time.Millisecond)
		}
		wifi.LockBSSID(target.Bssid, int(target.Channel))
		if err := wifi.SetSTA(staSSID, staPass); err != nil {
			println("ap: setsta failed:", err.Error())
			return
		}
		wifi.SetSweepDwell(250)
		wifi.AuthTimerStretch(true)
		if rc := wifi.DirectConnect(target.Bssid, int(target.Channel)); rc != 0 {
			println("ap: sta direct connect rc", int(rc))
		}
		for i := 0; i < 600 && wifi.GetIP() == 0; i++ {
			for {
				ev, err := sub.Next(0)
				if err != nil {
					break
				}
				println("ap: sta event", int(ev.Kind), "aux", int(ev.Aux), "ip", wifi.IPString(ev.IP))
			}
			time.Sleep(50 * time.Millisecond)
		}
		println("ap: sta ip", wifi.IPString(wifi.GetIP()))
		if peerHost != "" {
			if got, err := espnet.Resolve(peerHost); err == nil {
				if conn, err := espnet.Dial(got, 18080, 5000); err == nil {
					_ = conn.SetDeadline(3000)
					_, _ = conn.Write([]byte("ping-s31-sta"))
					var buf [64]byte
					if n, err := conn.Read(buf[:]); err == nil {
						println("ap: sta tcp OK", string(buf[:n]))
					} else {
						println("ap: sta tcp read failed:", err.Error())
					}
					_ = conn.Close()
				} else {
					println("ap: sta tcp dial failed:", err.Error())
				}
			} else {
				println("ap: sta resolve failed:", err.Error())
			}
		}
	}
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
			case wifi.EvStaConnected:
				println("ap: STA_CONNECTED", wifi.IPString(ev.IP))
			case wifi.EvStaDisconnected:
				println("ap: STA_DISCONNECTED aux", int(ev.Aux))
			case wifi.EvGotIP:
				println("ap: STA_GOT_IP", wifi.IPString(ev.IP))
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
