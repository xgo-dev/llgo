package main

import (
	"time"

	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/sntp"
	"github.com/xgo-dev/llgo/pkg/esp/tls"
	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
	"github.com/xgo-dev/llgo/pkg/esp/ws"
)

const peer = "192.168.1.101"

func connectWifi() (uint32, bool) {
	if err := wifi.Setup(); err != nil {
		println("net: setup failed:", err.Error())
		return 0, false
	}
	if err := wifi.EventsRegister(); err != nil {
		println("net: events register failed:", err.Error())
		return 0, false
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("net: mode failed:", err.Error())
		return 0, false
	}
	if err := wifi.Start(); err != nil {
		println("net: start failed:", err.Error())
		return 0, false
	}
	var target wifi.ApInfo
	found := false
	for tries := 0; tries < 20 && !found; tries++ {
		if rc := wifi.ScanFill(); rc != 0 {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		aps, err := wifi.ScanFetch(16)
		if err == nil {
			for _, ap := range aps {
				if ap.SsidString() == wifiSSID {
					target, found = ap, true
					break
				}
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		println("net: ssid not found")
		return 0, false
	}
	for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
		_ = wifi.ScanFill()
		time.Sleep(100 * time.Millisecond)
	}
	wifi.LockBSSID(target.Bssid, int(target.Channel))
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("net: sta config failed:", err.Error())
		return 0, false
	}
	wifi.SetSweepDwell(250)
	wifi.AuthTimerStretch(true)
	println("net: target ch", int(target.Channel), "rssi", int(target.Rssi))
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	for attempt := 0; attempt < 5 && ip == 0 && time.Now().Before(deadline); attempt++ {
		if rc := wifi.DirectConnect(target.Bssid, int(target.Channel)); rc != 0 {
			println("net: direct connect rc", int(rc))
		}
		for time.Now().Before(deadline) {
			got := false
			for {
				ev, err := events.Next(0)
				if err != nil {
					break
				}
				if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
					ip = ev.IP
					got = true
					break
				}
				if ev.Kind == wifi.EvStaDisconnected {
					println("net: disconnected reason", ev.Aux, "attempt", attempt)
					got = true
					break
				}
			}
			if ip != 0 {
				break
			}
			if got {
				time.Sleep(500 * time.Millisecond)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if ip == 0 {
		println("net: no ip")
		return 0, false
	}
	println("net: ip", wifi.IPString(ip))
	return ip, true
}

func testTCP() {
	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18080, 5000)
	if err != nil {
		println("net: tcp dial failed:", err.Error())
		return
	}
	_ = conn.SetDeadline(5000)
	if _, err := conn.Write([]byte("ping-tcp")); err != nil {
		println("net: tcp write failed:", err.Error())
	} else {
		var buf [64]byte
		if n, err := conn.Read(buf[:]); err != nil {
			println("net: tcp read failed:", err.Error())
		} else {
			println("net: TCP OK", string(buf[:n]))
		}
	}
	_ = conn.Close()

	conn, err = espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18080, 5000)
	if err != nil {
		println("net: tcp2 dial failed:", err.Error())
		return
	}
	_ = conn.SetDeadline(5000)
	payload := make([]byte, 8192)
	for i := range payload {
		payload[i] = byte(i)
	}
	start := time.Now()
	done := make(chan int, 1)
	go func() {
		total := 0
		buf := make([]byte, 4096)
		for total < len(payload) {
			n, err := conn.Read(buf)
			if err != nil || n == 0 {
				break
			}
			total += n
		}
		done <- total
	}()
	if _, err := conn.Write(payload); err != nil {
		println("net: tcp2 write failed:", err.Error())
	} else {
		select {
		case n := <-done:
			println("net: TCP throughput bytes", n, "ms", time.Since(start).Milliseconds())
		case <-time.After(5 * time.Second):
			println("net: TCP throughput timeout")
		}
	}
	_ = conn.Close()
}

func testUDP() {
	udp, err := espnet.DialUDP(nil, &espnet.Addr{IP: espnet.IPv4(192, 168, 1, 101), Port: 18081})
	if err != nil {
		println("net: udp dial failed:", err.Error())
		return
	}
	_ = udp.SetDeadline(5000)
	if _, err := udp.Write([]byte("ping-udp")); err != nil {
		println("net: udp write failed:", err.Error())
	} else {
		var buf [64]byte
		if n, err := udp.Read(buf[:]); err != nil {
			println("net: udp read failed:", err.Error())
		} else {
			println("net: UDP OK", string(buf[:n]))
		}
	}
	_ = udp.Close()
}

func testSNTP() {
	sec, err := sntp.Sync(peer, 3000, 3)
	if err != nil {
		println("net: sntp failed:", err.Error())
		return
	}
	now, ok := wallclock.Now()
	println("net: SNTP OK", sec, "wall", now, "valid", ok, "time", time.Now().Unix())
}

func testTLS() {
	c, err := tls.Dial(peer+":19443", 20000, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		println("net: tls failed:", err.Error())
		return
	}
	st := c.State()
	println("net: TLS OK", st.Version, st.CipherSuite, "certs", len(st.PeerCerts))
	_ = c.SetDeadline(5000)
	_, _ = c.Write([]byte("GET / HTTP/1.0\r\nHost: " + peer + "\r\nConnection: close\r\n\r\n"))
	var buf [128]byte
	if n, err := c.Read(buf[:]); err != nil {
		println("net: tls read failed:", err.Error())
	} else {
		println("net: TLS READ", string(buf[:n]))
	}
	_ = c.Close()
}

func testWS() {
	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18082, 5000)
	if err != nil {
		println("net: ws dial failed:", err.Error())
		return
	}
	wc, err := ws.HandshakeURL(conn, peer+":18082", "/", 5000)
	if err != nil {
		println("net: ws handshake failed:", err.Error())
		return
	}
	if _, err := wc.WriteMessage([]byte("ping-ws"), ws.OpText); err != nil {
		println("net: ws write failed:", err.Error())
		_ = wc.Close(1000)
		return
	}
	var buf [64]byte
	if n, err := wc.ReadMessage(buf[:]); err != nil {
		println("net: ws read failed:", err.Error())
	} else {
		println("net: WS OK", string(buf[:n]))
	}
	_ = wc.Close(1000)
}

func main() {
	println("net: start")
	if _, ok := connectWifi(); !ok {
		return
	}
	if got, err := espnet.Resolve(peer); err != nil {
		println("net: resolve failed:", err.Error())
	} else {
		println("net: resolve", wifi.IPString(got))
	}
	testTCP()
	testUDP()
	testSNTP()
	testTLS()
	testWS()
	println("net: DONE")
}
