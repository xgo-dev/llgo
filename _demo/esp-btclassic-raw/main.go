// Classic Bluetooth (SPP) gate sequence for the bare-metal S31 Bluedroid
// stack. Each gate prints one fixed marker line; per-gate emu logs land in
// the session artifacts (btclassic-osal/logs/).
//
//	gate C1  controller init+enable (CLASSIC_BT) + bluedroid enable
//	         (BTC/BTU/HCI-host goroutines up, GAP callback registered)
//	gate C2  device name + discoverable + SPP server listen (SCN 1):
//	         INIT + START events confirm the profile
//	gate C3  the Bumble classic peer pages in: ACL connect, SDP discovery,
//	         RFCOMM multiplexer + DLC open -> SRV_OPEN event with its
//	         address
//	gate C4  the peer streams 25 x 512 B records (pattern 0x30 + i%10):
//	         the firmware verifies each record and echoes it back, the peer
//	         closes the DLC and drops the ACL -> CLOSE event (peer
//	         initiated) + ACL disconnect + counters
package main

import (
	"espbtclassic/osal"
	"runtime"
	"time"
)

func hexb(b []byte) string {
	const digits = "0123456789abcdef"
	s := make([]byte, len(b)*3)
	for i, v := range b {
		s[i*3+0] = digits[int(v>>4)&0xf]
		s[i*3+1] = digits[int(v)&0xf]
		s[i*3+2] = ':'
	}
	if len(s) > 0 {
		s[len(s)-1] = ' '
	}
	return string(s)
}

func main() {
	osal.Boot()
	println("btc-raw: boot")

	println("btc-raw: gate C1 controller init + bluedroid enable")
	if rc := osal.BtInit(); rc != 0 {
		println("btc-raw: GATE1 FAIL init rc=", int(rc))
		return
	}
	if !osal.StackUp() {
		println("btc-raw: GATE1 FAIL no stack up")
		return
	}
	// esp_bluedroid_enable is synchronous: it already parked this task on
	// the BTC task's future and the stack-up event landed in the mailbox
	// during that park. Drain it (any residual events too) before C2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := osal.WaitKind(osal.EvStackUp, 200*time.Millisecond); ok {
			break
		}
		runtime.Gosched()
	}
	println("btc-raw: GATE1 OK (stack up)")

	println("btc-raw: gate C2 name + discoverable + spp listen")
	if rc := osal.SetName("llgo-classic"); rc != 0 {
		println("btc-raw: GATE2 FAIL name rc=", int(rc))
		return
	}
	if rc := osal.SetDiscoverable(true); rc != 0 {
		println("btc-raw: GATE2 FAIL scan_mode rc=", int(rc))
		return
	}
	if rc := osal.SppListen(1); rc != 0 {
		println("btc-raw: GATE2 FAIL spp_listen rc=", int(rc))
		return
	}
	if ev, ok := osal.WaitKind(osal.EvSppInit, 10*time.Second); !ok {
		println("btc-raw: GATE2 FAIL no SPP INIT event")
		return
	} else if ev.A != 0 {
		println("btc-raw: GATE2 FAIL SPP INIT status=", int(ev.A))
		return
	}
	if ev, ok := osal.WaitKind(osal.EvSppStart, 10*time.Second); !ok {
		println("btc-raw: GATE2 FAIL no SPP START event")
		return
	} else {
		println("btc-raw: spp listening scn=", int(ev.B))
	}
	println("btc-raw: GATE2 OK (spp server up)")

	println("btc-raw: gate C3 waiting for the peer to page in")
	ev, ok := osal.WaitKind(osal.EvSppOpen, 40*time.Second)
	if !ok {
		println("btc-raw: GATE3 FAIL no SPP SRV_OPEN event")
		return
	}
	handle := uint32(ev.A)
	println("btc-raw: spp open handle=", int(ev.A), " status=", int(ev.B),
		" peer=", hexb(ev.Data))
	println("btc-raw: GATE3 OK (spp channel open)")

	println("btc-raw: gate C4 spp round-trip")
	// The peer streams 25 x 512 B records; verify each pattern and echo.
	rxBytes := 0
	rxRecords := 0
	txRecords := 0
	patternOK := true
	rxBuf := make([]byte, 1024)
	closed := false
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		n, _, drop := osal.SppRead(rxBuf)
		if drop != 0 {
			println("btc-raw: GATE4 FAIL rx ring drops=", int(drop))
			return
		}
		if n > 0 {
			want := byte(0x30 + rxRecords%10)
			for i := 0; i < n; i++ {
				if rxBuf[i] != want {
					patternOK = false
				}
			}
			rxBytes += n
			rxRecords++
			// Echo every record back; ESP_ERR_NO_MEM (0x103) waits the
			// congestion edge (the peer's 0.2 s record spacing makes
			// congestion unreachable at these sizes, retry anyway).
			for tries := 0; tries < 3; tries++ {
				rc := osal.SppWrite(handle, rxBuf[:n])
				if rc == 0 {
					txRecords++
					break
				}
				if ev, ok := osal.WaitKind(osal.EvSppCong, 2*time.Second); ok && ev.B == 0 {
					continue
				}
				runtime.Gosched()
			}
			if txRecords != rxRecords {
				println("btc-raw: GATE4 FAIL echo stalled at record=", rxRecords)
				return
			}
		}
		// WaitKind requeues non-matching events in arrival order, so the ACL
		// disconnect never swallows the close and vice versa.
		if e, ok := osal.WaitKind(osal.EvSppClose, 150*time.Millisecond); ok {
			println("btc-raw: spp closed handle=", int(e.A), " peer_initiated=", int(e.B))
			closed = true
			break
		}
	}
	if !closed {
		println("btc-raw: GATE4 FAIL no SPP close (rx=", rxBytes, " records=", rxRecords, ")")
		return
	}
	if !patternOK || rxBytes != 25*512 {
		println("btc-raw: GATE4 FAIL payload rx=", rxBytes, " want=", 25*512,
			" pattern_ok=", patternOK)
		return
	}
	println("btc-raw: rx=", rxBytes, " records=", rxRecords, " echoed=", txRecords,
		" pattern=ok")
	if _, ok := osal.WaitKind(osal.EvAclDisc, 15*time.Second); !ok {
		println("btc-raw: GATE4 FAIL no ACL disconnect event")
		return
	}
	println("btc-raw: acl links=", int(osal.AclLinks()))
	if osal.AclLinks() != 0 {
		println("btc-raw: GATE4 FAIL acl still up")
		return
	}
	println("btc-raw: GATE4 OK (spp round-trip)")
	println("btc-raw: done")
}
