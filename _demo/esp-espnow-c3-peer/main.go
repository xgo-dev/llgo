// Bare-metal ESP32-C3 ESP-NOW peer probe: same shape as the S31 probe
// (broadcast ping on channel 6, learn peer from RX, unicast ack back).
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/espnow"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

const channel = 6

var (
	ownMAC   [6]uint8
	recvCnt  int
	ackSent  int
	peerSeen [6]uint8
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal ESP-NOW peer probe ===")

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

	if err := espnow.Init(); err != nil {
		println("FAIL espnow.Init:", err.Error())
		return
	}
	ver, err := espnow.Version()
	if err != nil {
		println("FAIL espnow.Version:", err.Error())
		return
	}
	ownMAC = espnow.OwnMAC(espnow.IfSTA)
	println("E1 PASS init ver=", ver, "mac=", espnow.MACString(ownMAC))

	if err := espnow.SetChannel(channel); err != nil {
		println("FAIL SetChannel:", err.Error())
		return
	}
	if err := espnow.AddPeer(espnow.PeerConfig{MAC: espnow.BroadcastMAC}); err != nil {
		println("FAIL AddPeer broadcast:", err.Error())
		return
	}
	espnow.SetRecvHandler(func(from [6]uint8, data []byte) {
		recvCnt++
		println("RECV from=", espnow.MACString(from), "len=", len(data), "data=", string(data))
		if from != peerSeen && from != ownMAC && from != espnow.BroadcastMAC {
			peerSeen = from
			if err := espnow.AddPeer(espnow.PeerConfig{MAC: from, Channel: channel}); err != nil {
				println("RECV AddPeer err:", err.Error())
			} else {
				println("RECV learned peer=", espnow.MACString(from))
			}
		}
	})

	deadline := time.Now().Add(60 * time.Second)
	seq := 0
	nextSend := time.Now()
	for time.Now().Before(deadline) {
		if time.Now().After(nextSend) {
			payload := []byte("llgo-espnow-c3-ping-" + itoa(seq))
			seq++
			res, err := espnow.Broadcast(payload)
			if err != nil {
				println("FAIL Broadcast:", err.Error())
				return
			}
			st, err := res.Wait(1000)
			if err != nil || !st.OK() {
				println("Broadcast verdict=", st.String(), "err=", err)
			} else if seq <= 3 || seq%10 == 0 {
				println("E3 TX broadcast ok seq=", seq)
			}
			if peerSeen != [6]uint8{} && ackSent < 3 {
				ack := []byte("llgo-espnow-c3-unicast-ack-" + itoa(ackSent))
				if r, err := espnow.Send(peerSeen, ack); err == nil {
					if ast, err := r.Wait(1000); err == nil && ast.OK() {
						ackSent++
						println("E4 PASS unicast ack ok to=", espnow.MACString(peerSeen), "n=", ackSent)
					} else {
						println("unicast ack verdict=", ast.String(), "err=", err)
					}
				} else {
					println("unicast ack send err:", err.Error())
				}
			}
			nextSend = time.Now().Add(2 * time.Second)
		}
		time.Sleep(50 * time.Millisecond)
	}
	println("E5 DONE recv=", recvCnt, "acks=", ackSent, "dropped=", espnow.Dropped(), "seq=", seq)
	if recvCnt > 0 && ackSent > 0 {
		println("=== ALL DONE (C3 ESPNOW TX+RX PASS) ===")
	} else {
		println("=== C3 ESPNOW incomplete recv=", recvCnt, "acks=", ackSent, "===")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
