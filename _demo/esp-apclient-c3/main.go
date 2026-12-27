// Bare-metal ESP32-C3 SoftAP client probe: associate with the S31's
// "llgo-s31-ap" AP, get a DHCP lease, and fetch http://192.168.4.1/.
package main

import (
	"io"
	"net"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	apSSID = "llgo-s31-ap"
	apPass = "llgopass123"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal SoftAP client probe ===")

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	sub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	if _, err := sub.Next(5000); err != nil {
		println("FAIL wait EvStaStart:", err)
		return
	}
	sub.Close()
	if mac, err := wifi.GetMAC(); err == nil {
		println("W2 MAC:", formatMAC(mac))
	}

	aps, err := wifi.Scan(wifi.ScanOptions{Max: 20, TimeoutMs: 12000})
	if err != nil {
		println("SCAN FAIL:", err.Error())
	} else {
		println("SCAN PASS count=", len(aps))
		for i := range aps {
			println("  AP", i, "ssid=", aps[i].SsidString(), "ch=", int(aps[i].Channel), "rssi=", int(aps[i].Rssi))
		}
	}

	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
	if err := wifi.SetSTA(apSSID, apPass); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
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
			println("EvStaDisconnected reason=", int(ev.Aux), "retry=", attempt)
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP")
		return
	}
	println("W4 PASS IP=", wifi.IPString(ip))

	conn, err := net.DialTimeout("tcp", "192.168.4.1:80", 8*time.Second)
	if err != nil {
		println("FAIL Dial AP:", err.Error())
		return
	}
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := io.WriteString(conn, "GET / HTTP/1.0\r\nHost: 192.168.4.1\r\nConnection: close\r\n\r\n"); err != nil {
		println("FAIL write request:", err.Error())
		conn.Close()
		return
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	conn.Close()
	if err != nil && n == 0 {
		println("FAIL read response:", err.Error())
		return
	}
	println("HTTP PASS recv=", n)
	println("--- response ---")
	println(string(buf[:n]))
	println("=== ALL DONE (C3 AP CLIENT PASS) ===")
}

func formatMAC(m [6]uint8) string {
	const hex = "0123456789abcdef"
	var b [17]byte
	for i := range 6 {
		if i > 0 {
			b[i*3-1] = ':'
		}
		b[i*3] = hex[m[i]>>4]
		b[i*3+1] = hex[m[i]&0xf]
	}
	return string(b[:])
}
