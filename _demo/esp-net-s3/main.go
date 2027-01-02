// ESP32-S3 bare-metal network probe for the esp-emu user-mode network or a
// real LAN. It scans the AP, joins it over WPA2, gets a DHCP lease, then
// exercises lwIP TCP/UDP, SNTP, mbedTLS and WebSocket against services at
// peerHost (emu default: the host-loopback gateway 192.168.4.1).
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
	tcpPort = 18080
	udpPort = 18081
	tlsPort = 18443
	wsPort  = 18082
	// sntpHost defaults to a public NTP server for emu; local board builds
	// override it in creds_local.go (for example a LAN NTP server).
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

	peerIP, err := espnet.Resolve(peerHost)
	if err != nil {
		println("net: resolve failed:", err.Error())
		return
	}
	println("net: resolve", wifi.IPString(peerIP))

	ok := true
	conn, err := espnet.Dial(peerIP, tcpPort, 5000)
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

	udp, err := espnet.DialUDP(nil, &espnet.Addr{IP: peerIP, Port: udpPort})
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
	} else if sec, err := sntp.Sync(sntpHost, 4000, 3); err != nil {
		println("net: sntp failed:", err.Error())
		ok = false
	} else {
		now, valid := wallclock.Now()
		println("net: SNTP OK", sec, "wall", now, "valid", valid)
		if !valid || now < 1700000000 {
			ok = false
		}
	}

	tc, err := tls.Dial(peerHost+":18443", 20000, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		println("net: tls failed:", err.Error())
		ok = false
	} else {
		st := tc.State()
		println("net: TLS OK", st.Version, "certs", len(st.PeerCerts))
		_ = tc.SetDeadline(5000)
		if _, err := tc.Write([]byte("GET / HTTP/1.0\r\nHost: "+peerHost+"\r\nConnection: close\r\n\r\n")); err != nil {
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
	wconn, err := espnet.Dial(peerIP, wsPort, 5000)
	if err != nil {
		println("net: ws dial failed:", err.Error())
		ok = false
	} else {
		wc, err := ws.HandshakeURL(wconn, peerHost+":18082", "/", 5000)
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
