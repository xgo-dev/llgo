package main

import (
	"time"

	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
	"github.com/xgo-dev/llgo/pkg/esp/ws"
)

func main() {
	println("ws: start")
	if err := wifi.Setup(); err != nil {
		println("ws: setup failed:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("ws: events register failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("ws: mode failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("ws: sta config failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("ws: start failed:", err.Error())
		return
	}
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	if err := wifi.Connect(); err != nil {
		println("ws: connect failed:", err.Error())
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
			println("ws: disconnected", ev.Aux)
			return
		}
	}
	if ip == 0 {
		println("ws: no ip")
		return
	}
	println("ws: ip", wifi.IPString(ip))
	ws.Seed(uint64(time.Now().UnixNano()))

	println("ws: dialing")
	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18082, 5000)
	if err != nil {
		println("ws: dial failed:", err.Error())
		return
	}
	println("ws: dialed")
	wc, err := ws.HandshakeURL(conn, "192.168.1.101:18082", "/", 5000)
	if err != nil {
		println("ws: handshake failed:", err.Error())
		return
	}
	println("ws: handshake ok")
	if n, err := wc.WriteMessage([]byte("ping-ws"), ws.OpText); err != nil {
		println("ws: write failed:", err.Error(), "n", n)
		_ = wc.Close(1000)
		return
	}
	println("ws: wrote")
	var buf [64]byte
	n, err := wc.ReadMessage(buf[:])
	if err != nil {
		println("ws: read failed:", err.Error())
		_ = wc.Close(1000)
		return
	}
	println("ws: OK", string(buf[:n]))
	_ = wc.Close(1000)
	println("ws: DONE")
}
