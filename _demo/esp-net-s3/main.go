// ESP32-S3 bare-metal network probe for the esp-emu user-mode network.
// It scans the emulator's SoftAP, joins it over WPA2, gets a DHCP lease,
// then exercises lwIP TCP/UDP, SNTP, mbedTLS and WebSocket against services
// listening on the emulator gateway (host loopback 192.168.4.1).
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

const (
	gatewayIP = 192<<0 | 168<<8 | 4<<16 | 1<<24
	tcpPort   = 18080
	udpPort   = 18081
	tlsPort   = 18443
	wsPort    = 18082
	// emu user-mode networking NATs UDP to the host, so a public NTP server
	// works without binding port 123 on the host; override with the
	// sntp_server build tag for an offline/local server.
	sntpServer = "pool.ntp.org"
)

func main() {
	println("net: start")
	if err := wifi.Setup(); err != nil {
		println("net: setup failed:", err.Error())
		return
	}
	println("net: setup ok")
	if err := wifi.EventsRegister(); err != nil {
		println("net: events failed:", err.Error())
		return
	}
	println("net: events ok")
	if err := wifi.SetModeSTA(); err != nil {
		println("net: mode failed:", err.Error())
		return
	}
	println("net: mode ok")
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("net: sta config failed:", err.Error())
		return
	}
	println("net: sta ok")
	if err := wifi.Start(); err != nil {
		println("net: start failed:", err.Error())
		return
	}
	println("net: started")
	aps, err := wifi.Scan(wifi.ScanOptions{})
	if err != nil {
		println("net: scan failed:", err.Error())
		return
	}
	found := false
	for i := range aps {
		if aps[i].SsidString() == wifiSSID {
			found = true
		}
	}
	println("net: scan aps", len(aps), "ap", found)
	if !found {
		println("net: scan FAIL")
		return
	}

	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP, wifi.EvLostIP)
	defer events.Close()
	println("net: subscribed")
	if err := wifi.Connect(); err != nil {
		println("net: connect failed:", err.Error())
		return
	}
	println("net: connect called")
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			println("net: event timeout")
			continue
		}
		println("net: event kind", ev.Kind, "aux", ev.Aux)
		if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("net: disconnected reason", ev.Aux)
			return
		}
	}
	if ip == 0 {
		println("net: no ip")
		return
	}
	println("net: ip", wifi.IPString(ip))

	if got, err := espnet.Resolve("192.168.4.1"); err != nil {
		println("net: resolve failed:", err.Error())
		return
	} else {
		println("net: resolve", wifi.IPString(got))
	}

	ok := true
	conn, err := espnet.Dial(gatewayIP, tcpPort, 5000)
	if err != nil {
		println("net: tcp dial failed:", err.Error())
		ok = false
	} else {
		_ = conn.SetDeadline(5000)
		if n, err := conn.Write([]byte("ping-tcp")); err != nil {
			println("net: tcp write failed:", err.Error(), "n", n)
			ok = false
		} else {
			var buf [64]byte
			n, err := conn.Read(buf[:])
			if err != nil {
				println("net: tcp read failed:", err.Error())
				ok = false
			} else {
				println("net: TCP OK", string(buf[:n]))
			}
		}
		_ = conn.Close()
	}

	udp, err := espnet.DialUDP(nil, &espnet.Addr{IP: gatewayIP, Port: udpPort})
	if err != nil {
		println("net: udp dial failed:", err.Error())
		ok = false
	} else {
		_ = udp.SetDeadline(5000)
		if n, err := udp.Write([]byte("ping-udp")); err != nil {
			println("net: udp write failed:", err.Error(), "n", n)
			ok = false
		} else {
			var buf [64]byte
			n, err := udp.Read(buf[:])
			if err != nil {
				println("net: udp read failed:", err.Error())
				ok = false
			} else {
				println("net: UDP OK", string(buf[:n]))
			}
		}
		_ = udp.Close()
	}

	if emuGate {
		println("net: SNTP SKIP (offline emu gate)")
	} else if sec, err := sntp.Sync(sntpServer, 4000, 3); err != nil {
		println("net: sntp failed:", err.Error())
		ok = false
	} else {
		now, valid := wallclock.Now()
		println("net: SNTP OK", sec, "wall", now, "valid", valid)
		if !valid || now < 1700000000 {
			ok = false
		}
	}

	tc, err := tls.Dial("192.168.4.1:18443", 20000, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		println("net: tls failed:", err.Error())
		ok = false
	} else {
		st := tc.State()
		println("net: TLS OK", st.Version, "certs", len(st.PeerCerts))
		_ = tc.SetDeadline(5000)
		if _, err := tc.Write([]byte("GET / HTTP/1.0\r\nHost: 192.168.4.1\r\nConnection: close\r\n\r\n")); err != nil {
			println("net: tls write failed:", err.Error())
			ok = false
		} else {
			var buf [128]byte
			n, err := tc.Read(buf[:])
			if err != nil {
				println("net: tls read failed:", err.Error())
				ok = false
			} else {
				println("net: TLS read", string(buf[:n]))
			}
		}
		_ = tc.Close()
	}

	ws.Seed(uint64(time.Now().UnixNano()))
	wconn, err := espnet.Dial(gatewayIP, wsPort, 5000)
	if err != nil {
		println("net: ws dial failed:", err.Error())
		ok = false
	} else {
		wc, err := ws.HandshakeURL(wconn, "192.168.4.1:18082", "/", 5000)
		if err != nil {
			println("net: ws handshake failed:", err.Error())
			ok = false
			_ = wconn.Close()
		} else {
			if _, err := wc.WriteMessage([]byte("ping-ws"), ws.OpText); err != nil {
				println("net: ws write failed:", err.Error())
				ok = false
			} else {
				var buf [64]byte
				n, err := wc.ReadMessage(buf[:])
				if err != nil {
					println("net: ws read failed:", err.Error())
					ok = false
				} else {
					println("net: WS OK", string(buf[:n]))
				}
			}
			_ = wc.Close(1000)
		}
	}
	if ok {
		println("net: PASS")
	} else {
		println("net: FAIL")
	}
}
