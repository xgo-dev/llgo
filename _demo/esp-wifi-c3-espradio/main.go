package main

import (
	"esp-wifi-c3-espradio/lwipport"
	"esp-wifi-c3-espradio/radio"
	"github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal pkg/esp/wifi + pkg/esp/net ===")
	radio.CheckPrevException()

	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	_ = wifi.PrintVersion()

	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}

	staStartSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	if _, err := staStartSub.Next(5000); err != nil {
		println("WARN EvStaStart timeout:", err.Error())
	}
	staStartSub.Close()

	if mac, err := wifi.GetMAC(); err == nil {
		println("W2 MAC:", formatMAC(mac))
	}

	println("W3 wifi.Scan...")
	aps, err := wifi.Scan(wifi.ScanOptions{Max: 16, TimeoutMs: 12000})
	if err != nil {
		println("FAIL wifi.Scan:", err.Error())
		return
	}
	println("W3 PASS count=", len(aps))
	for i := range aps {
		if i < 6 {
			println("  AP[", i, "] ch=", aps[i].Channel, "rssi=", aps[i].Rssi, "auth=", aps[i].AuthMode, "ssid=", aps[i].SsidString())
		}
	}

	if wifiSSID == "" {
		println("NO creds_local.go — stop after scan")
		return
	}

	println("W4 wifi.SetSTA + Connect ssid=", wifiSSID)
	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()

	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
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
			println("WARN disconnected reason=", ev.Aux, "retrying...")
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP acquired")
		return
	}
	println("W4 PASS IP=", wifi.IPString(ip), "GetIP=", wifi.IPString(wifi.GetIP()))

	// W5: Real Internet DNS + HTTP GET via pkg/esp/net
	const host = "www.baidu.com"
	println("W5 net.Resolve host=", host)
	dstIP, err := net.Resolve(host)
	if err != nil {
		println("FAIL net.Resolve:", err.Error())
		return
	}
	println("W5 DNS OK", host, "->", wifi.IPString(dstIP))

	conn, err := net.Dial(dstIP, 80, 10000)
	if err != nil {
		println("FAIL net.Dial:", err.Error())
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(8000)

	req := "GET / HTTP/1.0\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
	wn, err := conn.Write([]byte(req))
	if err != nil {
		println("FAIL conn.Write:", err.Error())
		return
	}
	println("W5 HTTP sent bytes=", wn)

	buf := make([]byte, 512)
	rn, err := conn.Read(buf)
	if err != nil && rn == 0 {
		println("FAIL conn.Read:", err.Error(), "stats:", lwipport.StatsLine())
		return
	}
	// Print the HTTP status line (up to first CR/LF).
	lineEnd := rn
	for i := 0; i < rn; i++ {
		if buf[i] == '\r' || buf[i] == '\n' {
			lineEnd = i
			break
		}
	}
	println("W5 HTTP PASS recv=", rn, "status=", string(buf[:lineEnd]))
	println("NETIF stats:", lwipport.StatsLine())
	println("=== ALL DONE (W1-W5 PASS) ===")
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
