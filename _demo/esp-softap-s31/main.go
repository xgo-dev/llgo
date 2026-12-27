// Bare-metal ESP32-S31 SoftAP probe: bring the soft AP up, serve HTTP on
// 192.168.4.1:80, and report every client association, DHCP lease and HTTP
// request on the console.
//
// Build:
//
//	LLGO_ROOT=<llgo checkout> LLVM_CONFIG=/opt/homebrew/opt/llvm/bin/llvm-config \
//	  llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"net"
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	apSSID = "llgo-s31-ap"
	apPass = "llgopass123"
)

func main() {
	defer wifi.Finish()
	println("=== esp32s31 baremetal SoftAP probe ===")

	if err := wifi.Setup(); err != nil {
		println("AP FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("AP FAIL EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeAP(); err != nil {
		println("AP FAIL SetModeAP:", err.Error())
		return
	}
	if err := wifi.SetAP(wifi.APConfig{
		SSID:     apSSID,
		Password: apPass,
		Channel:  6,
		MaxSTA:   4,
		AuthMode: wifi.AuthWPA2PSK,
	}); err != nil {
		println("AP FAIL SetAP:", err.Error())
		return
	}
	apIP, err := wifi.GetAPIP()
	if err != nil {
		println("AP FAIL GetAPIP:", err.Error())
		return
	}
	apCfg, err := wifi.GetAPConfig()
	if err != nil || apCfg.SSID != apSSID || apCfg.Channel != 6 {
		println("AP FAIL GetAPConfig:", apCfg.SSID, int(apCfg.Channel), err)
		return
	}
	sub := wifi.Subscribe(wifi.EvAPStart, wifi.EvAPStop,
		wifi.EvAPStaConnected, wifi.EvAPStaDisconnected, wifi.EvAPStaIPAssigned)
	defer sub.Close()

	if err := wifi.Start(); err != nil {
		println("AP FAIL Start:", err.Error())
		return
	}
	ev, err := sub.Next(8000)
	if err != nil || ev.Kind != wifi.EvAPStart {
		println("AP FAIL wait EvAPStart:", err)
		return
	}
	println("AP PASS up ssid=", apSSID, "ch=6 ip=", wifi.IPString(apIP))

	ln, err := net.Listen("tcp", ":80")
	if err != nil {
		println("AP FAIL listen :80:", err.Error())
		return
	}
	println("AP HTTP listening on :80")

	// Serve HTTP in the background; the main loop prints AP events and the
	// current station table so a real client (DHCP + ping + HTTP) shows up
	// on the console.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				println("AP accept err:", err.Error())
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 256)
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				n, _ := c.Read(buf)
				req := ""
				if n > 0 {
					for i := 0; i < n && i < 64; i++ {
						if buf[i] == '\r' || buf[i] == '\n' {
							break
						}
						req += string(buf[i])
					}
				}
				println("AP HTTP req from", c.RemoteAddr().String(), ":", req)
				body := "hello from esp32s31 softap\n"
				resp := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: " +
					itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body
				_, _ = c.Write([]byte(resp))
				println("AP HTTP resp sent")
			}(conn)
		}
	}()

	deadline := time.Now().Add(180 * time.Second)
	tick := 0
	for time.Now().Before(deadline) {
		tick++
		ev, err := sub.Next(2000)
		if tick%5 == 0 {
			println("AP tick=", tick, "stations=", len(mustStations()))
		}
		if err == nil {
			switch ev.Kind {
			case wifi.EvAPStaConnected:
				println("AP EV sta connected mac=", fmtMAC(ev.MAC), "aid=", int(ev.AID))
			case wifi.EvAPStaDisconnected:
				println("AP EV sta disconnected mac=", fmtMAC(ev.MAC), "aid=", int(ev.AID), "reason=", int(ev.Aux))
			case wifi.EvAPStaIPAssigned:
				println("AP EV dhcp lease mac=", fmtMAC(ev.MAC), "ip=", wifi.IPString(ev.IP))
			case wifi.EvAPStop:
				println("AP EV stop")
			}
		}
		stas, err := wifi.APStations()
		if err == nil && len(stas) > 0 {
			println("AP stations=", len(stas))
			for i := range stas {
				println("AP  sta", i, stas[i].MACString(), "rssi=", int(stas[i].RSSI), "ip=", wifi.IPString(stas[i].IP))
			}
		}
	}
	println("=== AP DONE ===")
}

func mustStations() []wifi.Station {
	stas, err := wifi.APStations()
	if err != nil {
		return nil
	}
	return stas
}

func fmtMAC(m [6]uint8) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 0, 17)
	for i, b := range m {
		if i > 0 {
			buf = append(buf, ':')
		}
		buf = append(buf, digits[b>>4], digits[b&0xF])
	}
	return string(buf)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
