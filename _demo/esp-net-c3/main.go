package main

import (
	"time"

	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const (
	peerIP  = 192<<0 | 168<<8 | 1<<16 | 101<<24
	tcpPort = 18080
	udpPort = 18081
)

func main() {
	println("net: start")
	if err := wifi.Setup(); err != nil {
		println("net: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("net: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("net: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("net: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("net: start failed:", err.Error())
		return
	}
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP, wifi.EvLostIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("net: connect failed:", err.Error())
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	for time.Now().Before(deadline) {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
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

	if got, err := espnet.Resolve("192.168.1.101"); err != nil {
		println("net: resolve failed:", err.Error())
	} else {
		println("net: resolve", wifi.IPString(got))
	}

	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), tcpPort, 5000)
	if err != nil {
		println("net: tcp dial failed:", err.Error())
	} else {
		_ = conn.SetDeadline(3000)
		if n, err := conn.Write([]byte("ping-tcp")); err != nil {
			println("net: tcp write failed:", err.Error(), "n", n)
		} else {
			var buf [64]byte
			n, err := conn.Read(buf[:])
			if err != nil {
				println("net: tcp read failed:", err.Error())
			} else {
				println("net: TCP OK", string(buf[:n]))
			}
		}
		_ = conn.Close()
	}

	udp, err := espnet.DialUDP(nil, &espnet.Addr{IP: espnet.IPv4(192, 168, 1, 101), Port: udpPort})
	if err != nil {
		println("net: udp dial failed:", err.Error())
	} else {
		_ = udp.SetDeadline(3000)
		if n, err := udp.Write([]byte("ping-udp")); err != nil {
			println("net: udp write failed:", err.Error(), "n", n)
		} else {
			var buf [64]byte
			n, err := udp.Read(buf[:])
			if err != nil {
				println("net: udp read failed:", err.Error())
			} else {
				println("net: UDP OK", string(buf[:n]))
			}
		}
		_ = udp.Close()
	}
	println("net: DONE")
}
