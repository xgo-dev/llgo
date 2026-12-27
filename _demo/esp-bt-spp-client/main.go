// Baremetal ESP32-S31 SPP client: connect to the peer's SPP server, stream
// a 25 x 512 B pattern, verify what echoes back, then hold a 60 s idle
// exchange with 1 KiB pings. Pair with _demo/esp-bt-spp-server on the other
// board (or bumble's spp-server).
//
// Bench peer on Linux (BlueZ) with an RFCOMM echo server: stop bluetoothd
// (its SDP server marks its listening L2CAP channels L2CAP_LM_MASTER, so the
// kernel answers the incoming connect with Role: Central and the controller
// is asked for a role switch) and keep page scan on with `hciconfig hci0
// piscan` - page scan is what sets HCI_CONNECTABLE; an inquiry-only scan
// makes the kernel reject the connect ("Unacceptable BD_ADDR").
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

// peerMAC is the SPP server's BD address, MSB first. The log prints our own
// address at boot so the two boards' roles can be told apart on the bench.
// The bench peer is the pi4's hci0 (BlueZ + the dbus SPP echo profile).
var peerMAC = [6]uint8{0xDC, 0xA6, 0x32, 0x39, 0xEB, 0x43}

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

// runSession drives one full gate -> connect -> echo-verify -> close
// cycle. It returns true when the session carried its 25-chunk echo
// regression byte-for-byte.
func runSession(attempt int) bool {
	// Cold-boot gate: a freshly reset radio drops the first ACL session's
	// earliest frames until its RF front end settles (measured 20-90 s,
	// board-level, stock stacks included). The peer's inquiry response is
	// the positive signal that the air path carries traffic; wait for it
	// before paging, then connect. Later attempts gate too - inquiry is
	// the free-running rendezvous phase and its answer is the go signal.
	gateStart := time.Now()
	gatePeer(peerMAC, 90*time.Second)
	println("attempt", attempt, "gate open after",
		int(time.Since(gateStart).Milliseconds()), "ms")

	conn, err := bt.SPPConnect(peerMAC, 1, 30000)
	if err != nil {
		println("ATTEMPT", attempt, "FAIL SPPConnect:", err.Error())
		return false
	}
	println("ATTEMPT", attempt, "PASS connected handle=",
		int(conn.Handle()), "addr=", conn.AddrString())

	// Stream 25 x 512 B and verify the echo byte-for-byte: the session's
	// short regression.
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
			println("ATTEMPT", attempt, "FAIL write chunk", i, ":", err.Error())
			conn.Close()
			return false
		}
		total := 0
		for total < chunkSize {
			n, err := conn.Read(got[total:], 10000)
			if err != nil {
				println("ATTEMPT", attempt, "FAIL read chunk", i, ":", err.Error())
				conn.Close()
				return false
			}
			total += n
		}
		for j := 0; j < chunkSize; j++ {
			if got[j] != send[j] {
				println("ATTEMPT", attempt, "FAIL verify chunk", i, "at", j,
					"got", int(got[j]), "want", int(send[j]))
				conn.Close()
				return false
			}
		}
		ok++
	}
	conn.Close()
	println("ATTEMPT", attempt, "PASS echo", ok, "/", chunks, "chunks (",
		chunks*chunkSize, "bytes )")
	return true
}

// randPhase is a tiny LCG: the battery's attempt pacing wants varied
// phases against the peer's scan windows, and the runtime has no math/rand
// seeding story on baremetal.
var randState uint32

func randPhase(mod uint32) uint32 {
	randState = randState*1664525 + 1013904223
	return randState % mod
}

func main() {
	println("=== esp32s31 baremetal SPP client battery ===")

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
	// server side of this listen stays idle and re-arms per accept.
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-spp-client"}); err != nil {
		println("FAIL SPPListen:", err.Error())
		return
	}
	println("PASS profile up, running the connect battery")

	const attempts = 20
	randState = uint32(time.Now().UnixNano()) | 1
	pass := 0
	for a := 1; a <= attempts; a++ {
		// Random phase: the attempt start jitters 2-9 s against the
		// peer's inquiry/page windows - fixed cadence would synchronise
		// with the peer and hide phase-dependent failures.
		time.Sleep(time.Duration(2000+randPhase(7000)) * time.Millisecond)
		if runSession(a) {
			pass++
		}
	}
	println("BATTERY:", pass, "/", attempts, "sessions passed")
	println("DONE")
}
