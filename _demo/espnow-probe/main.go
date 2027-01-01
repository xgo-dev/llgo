// ESP-NOW two-board probe: both nodes broadcast a hello, learn each other's
// MAC, exchange a unicast PING/PONG and report the MAC-layer ACK result.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/espnow"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

type rxEvent struct {
	from [6]uint8
	data []byte
}

func main() {
	println("espnow-probe: start")
	if err := wifi.Setup(); err != nil {
		println("espnow-probe: wifi.Setup failed:", err.Error())
		return
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("espnow-probe: SetModeSTA failed:", err.Error())
		return
	}
	if err := wifi.Start(); err != nil {
		println("espnow-probe: Start failed:", err.Error())
		return
	}
	if err := espnow.Init(); err != nil {
		println("espnow-probe: Init failed:", err.Error())
		return
	}
	defer espnow.Deinit()
	if err := espnow.SetChannel(1); err != nil {
		println("espnow-probe: SetChannel failed:", err.Error())
		return
	}
	own := espnow.OwnMAC(espnow.IfSTA)
	println("espnow-probe: own mac", espnow.MACString(own))
	if v, err := espnow.Version(); err == nil {
		println("espnow-probe: version", int(v))
	}
	if err := espnow.AddPeer(espnow.PeerConfig{MAC: espnow.BroadcastMAC, Channel: 1}); err != nil {
		println("espnow-probe: add broadcast peer failed:", err.Error())
		return
	}
	rx := make(chan rxEvent, 16)
	espnow.SetRecvHandler(func(from [6]uint8, data []byte) {
		select {
		case rx <- rxEvent{from: from, data: append([]byte(nil), data...)}:
		default:
		}
	})

	hello := "HELLO:" + espnow.MACString(own)
	var peer [6]uint8
	var havePeer, sentPing, gotPong, pass bool
	deadline := time.Now().Add(40 * time.Second)
	nextHello := time.Time{}
	for !pass && time.Now().Before(deadline) {
		if !havePeer && !time.Now().Before(nextHello) {
			res, err := espnow.Broadcast([]byte(hello))
			if err == nil {
				if st, werr := res.Wait(500); werr != nil {
					println("espnow-probe: broadcast wait", werr.Error())
				} else {
					println("espnow-probe: broadcast", st.String())
				}
			} else {
				println("espnow-probe: broadcast err", err.Error())
			}
			nextHello = time.Now().Add(500 * time.Millisecond)
		}
		select {
		case ev := <-rx:
			println("espnow-probe: rx from", espnow.MACString(ev.from), "len", len(ev.data), "data", string(ev.data))
			if len(ev.data) >= 6 && string(ev.data[:6]) == "HELLO:" {
				if ev.from != own {
					peer = ev.from
					havePeer = true
					if err := espnow.AddPeer(espnow.PeerConfig{MAC: peer, Channel: 1}); err != nil {
						println("espnow-probe: add peer", espnow.MACString(peer), err.Error())
					}
				}
			}
			if string(ev.data) == "PING" {
				if !espnow.PeerIsKnown(ev.from) {
					_ = espnow.AddPeer(espnow.PeerConfig{MAC: ev.from, Channel: 1})
				}
				if res, err := espnow.Send(ev.from, []byte("PONG")); err == nil {
					if st, werr := res.Wait(1000); werr != nil {
						println("espnow-probe: PONG wait", werr.Error())
					} else {
						println("espnow-probe: PONG sent", st.String())
					}
				} else {
					println("espnow-probe: PONG err", err.Error())
				}
			}
			if string(ev.data) == "PONG" {
				gotPong = true
				println("espnow-probe: got PONG")
				pass = true
			}
		default:
			time.Sleep(50 * time.Millisecond)
		}
		if havePeer && !sentPing {
			sentPing = true
			if res, err := espnow.Send(peer, []byte("PING")); err == nil {
				if st, werr := res.Wait(1000); werr != nil {
					println("espnow-probe: PING wait", werr.Error())
				} else {
					println("espnow-probe: PING", st.String())
				}
			} else {
				println("espnow-probe: PING err", err.Error())
			}
		}
	}
	if gotPong {
		println("espnow-probe: PASS")
	} else {
		println("espnow-probe: TIMEOUT")
	}
}
