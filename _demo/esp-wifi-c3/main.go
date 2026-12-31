package main

import (
	"io"
	"net"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal stdlib net (TCP + UDP + Listener + DNS) ===")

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
	_, _ = staStartSub.Next(5000)
	staStartSub.Close()

	if mac, err := wifi.GetMAC(); err == nil {
		println("W2 MAC:", formatMAC(mac))
	}

	aps, err := wifi.Scan(wifi.ScanOptions{Max: 16, TimeoutMs: 12000})
	if err != nil {
		println("FAIL wifi.Scan:", err.Error())
		return
	}
	println("W3 PASS count=", len(aps))

	if wifiSSID == "" {
		println("NO creds_local.go — stop after scan")
		return
	}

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
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP")
		return
	}
	println("W4 PASS IP=", wifi.IPString(ip))

	// 1. stdlib net.LookupIP
	const host = "www.baidu.com"
	ips, err := net.LookupIP(host)
	if err != nil {
		println("FAIL net.LookupIP:", err.Error())
		return
	}
	if len(ips) == 0 {
		println("FAIL net.LookupIP: empty result")
		return
	}
	println("STDNET DNS PASS", host, "->", ips[0].String())

	// 2. stdlib net.DialTimeout (TCP client to real Internet HTTP server)
	conn, err := net.DialTimeout("tcp", host+":80", 10*time.Second)
	if err != nil {
		println("FAIL net.DialTimeout:", err.Error())
		return
	}
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	req := "GET / HTTP/1.0\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		println("FAIL conn.Write:", err.Error())
		conn.Close()
		return
	}
	buf := make([]byte, 256)
	rn, err := conn.Read(buf)
	conn.Close()
	if err != nil && rn == 0 {
		println("FAIL conn.Read:", err.Error())
		return
	}
	lineEnd := rn
	for i := 0; i < rn; i++ {
		if buf[i] == '\r' || buf[i] == '\n' {
			lineEnd = i
			break
		}
	}
	println("STDNET TCP PASS recv=", rn, "status=", string(buf[:lineEnd]))

	// 3. stdlib net.ListenPacket (UDP loopback)
	pc, err := net.ListenPacket("udp4", "127.0.0.1:18089")
	if err != nil {
		println("FAIL net.ListenPacket:", err.Error())
		return
	}
	_ = pc.SetDeadline(time.Now().Add(3 * time.Second))
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18089}
	if _, err := pc.WriteTo([]byte("hello-udp"), dst); err != nil {
		println("FAIL udp WriteTo:", err.Error())
		pc.Close()
		return
	}
	ubuf := make([]byte, 32)
	un, ufrom, err := pc.ReadFrom(ubuf)
	pc.Close()
	if err != nil || string(ubuf[:un]) != "hello-udp" {
		println("FAIL udp ReadFrom:", err)
		return
	}
	println("STDNET UDP PASS from=", ufrom.String(), "msg=", string(ubuf[:un]))

	// 4. stdlib net.Listen + Accept + Dial (TCP loopback)
	ln, err := net.Listen("tcp4", "127.0.0.1:18088")
	if err != nil {
		println("FAIL net.Listen:", err.Error())
		return
	}
	done := make(chan string, 1)
	go func() {
		sc, err := ln.Accept()
		if err != nil {
			done <- "accept-err:" + err.Error()
			return
		}
		defer sc.Close()
		_ = sc.SetDeadline(time.Now().Add(3 * time.Second))
		b := make([]byte, 32)
		n, err := sc.Read(b)
		if err != nil {
			done <- "read-err:" + err.Error()
			return
		}
		_, _ = sc.Write(b[:n])
		done <- "ok"
	}()
	lc, err := net.DialTimeout("tcp4", "127.0.0.1:18088", 3*time.Second)
	if err != nil {
		println("FAIL loopback Dial:", err.Error())
		ln.Close()
		return
	}
	_ = lc.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(lc, "ping-tcp")
	eb := make([]byte, 32)
	en, err := lc.Read(eb)
	lc.Close()
	ln.Close()
	srvStatus := <-done
	if err != nil || string(eb[:en]) != "ping-tcp" || srvStatus != "ok" {
		println("FAIL loopback TCP:", srvStatus, "got=", string(eb[:en]))
		return
	}
	println("STDNET LISTEN PASS echo=", string(eb[:en]))

	println("NETIF stats:", lwip.StatsLine())
	println("=== ALL DONE (STDNET W1-W5 PASS) ===")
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
