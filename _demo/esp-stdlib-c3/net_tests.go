//go:build net

package main

import (
	"io"
	"net"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func testNet() {
	defer wifi.Finish()
	if err := wifi.Setup(); err != nil {
		check("wifi", false, "wifi.Setup: "+err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		check("wifi", false, "wifi.EventsRegister: "+err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		check("wifi", false, "wifi.SetModeSTA: "+err.Error())
		return
	}
	staSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		check("wifi", false, "wifi.Start: "+err.Error())
		return
	}
	_, _ = staSub.Next(5000)
	staSub.Close()

	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		check("wifi", false, "wifi.SetSTA: "+err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		check("wifi", false, "wifi.Connect: "+err.Error())
		return
	}
	var ip uint32
	for attempt := 0; attempt < 3 && ip == 0; attempt++ {
		ev, err := gotIPSub.Next(15000)
		if err != nil {
			check("wifi", false, "wait EvGotIP: "+err.Error())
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
		check("wifi", false, "no IP")
		return
	}
	check("wifi", true, "IP="+wifi.IPString(ip))

	// stdlib net: DNS + TCP dial to a public HTTP server
	const host = "www.baidu.com"
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		check("net.lookup", false, String(err))
	} else {
		check("net.lookup", true, host+" -> "+ips[0].String())
	}

	conn, err := net.DialTimeout("tcp", host+":80", 10*time.Second)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
		req := "GET / HTTP/1.0\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
		_, werr := io.WriteString(conn, req)
		buf := make([]byte, 256)
		rn, rerr := conn.Read(buf)
		conn.Close()
		status := ""
		if werr == nil && rn > 0 {
			line := string(buf[:rn])
			for i := 0; i < len(line); i++ {
				if line[i] == '\r' || line[i] == '\n' {
					line = line[:i]
					break
				}
			}
			status = line
		}
		check("net.tcp", werr == nil && rn > 0 && len(status) >= 5 && status[:5] == "HTTP/", "status="+status+" rerr="+String(rerr))
	} else {
		check("net.tcp", false, err.Error())
	}

	// stdlib net: UDP loopback
	pc, err := net.ListenPacket("udp4", "127.0.0.1:18089")
	if err != nil {
		check("net.udp", false, err.Error())
	} else {
		_ = pc.SetDeadline(time.Now().Add(3 * time.Second))
		_, werr := pc.WriteTo([]byte("hello-udp"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18089})
		ubuf := make([]byte, 32)
		un, _, rerr := pc.ReadFrom(ubuf)
		pc.Close()
		check("net.udp", werr == nil && rerr == nil && string(ubuf[:un]) == "hello-udp", string(ubuf[:un]))
	}

	// stdlib net: TCP loopback Listen + Accept + Dial
	ln, err := net.Listen("tcp4", "127.0.0.1:18088")
	if err != nil {
		check("net.listen", false, err.Error())
	} else {
		done := make(chan string, 1)
		go func() {
			sc, err := ln.Accept()
			if err != nil {
				done <- "accept: " + err.Error()
				return
			}
			defer sc.Close()
			_ = sc.SetDeadline(time.Now().Add(3 * time.Second))
			b := make([]byte, 32)
			n, err := sc.Read(b)
			if err != nil {
				done <- "read: " + err.Error()
				return
			}
			_, _ = sc.Write(b[:n])
			done <- "ok " + string(b[:n])
		}()
		lc, err := net.DialTimeout("tcp4", "127.0.0.1:18088", 3*time.Second)
		if err != nil {
			ln.Close()
			check("net.listen", false, "dial: "+err.Error())
		} else {
			_ = lc.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.WriteString(lc, "ping-tcp")
			eb := make([]byte, 32)
			en, rerr := lc.Read(eb)
			lc.Close()
			ln.Close()
			st := <-done
			check("net.listen", rerr == nil && string(eb[:en]) == "ping-tcp", string(eb[:en])+" srv="+st)
		}
	}

	println("NETIF:", lwip.StatsLine())
}

// String avoids pulling fmt (and its format tables) into the net image: the
// C3 SRAM budget leaves ~69 KiB after the WiFi + net stack.
func String(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}
