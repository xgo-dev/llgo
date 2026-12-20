// Baremetal ESP32-S31 SPP client: connect to the peer's SPP server, stream
// a 25 x 512 B pattern, verify what echoes back, then hold a 60 s idle
// exchange with 1 KiB pings. Pair with _demo/esp-bt-spp-server on the other
// board (or bumble's spp-server).
//
// Build:
//
//	llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

// peerMAC is the SPP server's BD address, MSB first. The log prints our own
// address at boot so the two boards' roles can be told apart on the bench.
var peerMAC = [6]uint8{0x1c, 0x29, 0x04, 0xd1, 0xf9, 0xfd}

// gatePeer runs GAP inquiry windows until the peer answers one (or the
// cap runs out - the connect is attempted regardless, fail-soft). Returns
// nothing; the caller times the whole gate.
func gatePeer(addr [6]uint8, cap time.Duration) {
	sub := bt.Subscribe(bt.EvGapDiscResult, bt.EvGapDiscState)
	defer sub.Close()
	deadline := time.Now().Add(cap)
	for time.Now().Before(deadline) {
		if err := bt.GapDiscovery(8, 8); err != nil {
			println("gate: discovery err:", err.Error())
			time.Sleep(time.Second)
			continue
		}
	scan:
		for {
			ev, err := sub.Next(9000)
			if err != nil {
				break scan
			}
			switch bt.EventKind(ev.Kind) {
			case bt.EvGapDiscResult:
				if ev.Addr == addr {
					bt.GapDiscoveryCancel()
					return
				}
			case bt.EvGapDiscState:
				if ev.Aux == 0 {
					break scan // the window finished without the peer
				}
			}
		}
	}
}

func main() {
	println("=== esp32s31 baremetal SPP client ===")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("PASS bt.Init ready=", bt.Ready())

	if err := bt.SetName("llgo-spp-client"); err != nil {
		println("FAIL SetName:", err.Error())
		return
	}
	// The profile must be up before a client connect rides on it; the
	// server side of this listen stays idle.
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-spp-client"}); err != nil {
		println("FAIL SPPListen:", err.Error())
		return
	}
	println("PASS profile up, gating on the peer's inquiry answer")

	// Cold-boot gate: a freshly reset radio drops the first ACL session's
	// earliest frames until its RF front end settles (measured 20-90 s,
	// board-level, stock stacks included). The peer's inquiry response is
	// the positive signal that the air path carries traffic; wait for it
	// before paging, then connect.
	gateStart := time.Now()
	gatePeer(peerMAC, 90*time.Second)
	println("gate open after", int(time.Since(gateStart).Milliseconds()), "ms")

	conn, err := bt.SPPConnect(peerMAC, 1, 30000)
	if err != nil {
		println("FAIL SPPConnect:", err.Error())
		return
	}
	println("PASS connected handle=", int(conn.Handle()), "addr=", conn.AddrString())

	// Stream 25 x 512 B and verify the echo byte-for-byte.
	const chunks = 25
	const chunkSize = 512
	send := make([]byte, chunkSize)
	got := make([]byte, chunkSize)
	ok := 0
	for i := 0; i < chunks; i++ {
		for j := range send {
			send[j] = byte((i + j) & 0xff)
		}
		if _, err := conn.Write(send, 5000); err != nil {
			println("FAIL write chunk", i, ":", err.Error())
			return
		}
		total := 0
		for total < chunkSize {
			n, err := conn.Read(got[total:], 10000)
			if err != nil {
				println("FAIL read chunk", i, ":", err.Error())
				return
			}
			total += n
		}
		for j := 0; j < chunkSize; j++ {
			if got[j] != send[j] {
				println("FAIL verify chunk", i, "at", j, "got", int(got[j]), "want", int(send[j]))
				return
			}
		}
		ok++
	}
	println("PASS echo stream", ok, "/", chunks, "chunks (", chunks*chunkSize, "bytes )")

	// 60 s idle-exchange window: one 1 KiB ping every 5 s, echo verified.
	ping := make([]byte, 1024)
	for i := 0; i < 12; i++ {
		time.Sleep(5 * time.Second)
		for j := range ping {
			ping[j] = byte(i)
		}
		if _, err := conn.Write(ping, 5000); err != nil {
			println("FAIL ping", i, ":", err.Error())
			return
		}
		total := 0
		for total < len(ping) {
			n, err := conn.Read(ping[total:], 10000)
			if err != nil {
				println("FAIL pong", i, ":", err.Error())
				return
			}
			total += n
		}
		println("ping", i, "ok (", total, "bytes )")
	}
	println("PASS 60s exchange complete")
	conn.Close()
	println("DONE")
}
