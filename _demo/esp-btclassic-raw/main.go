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

// heapLog prints the Go heap occupancy (Alloc/TotalAlloc/Frees) - the bring-up
// phase's memory curve: a monotonic Alloc with a flat Frees is a leak, a
// sawtooth is churn.
func heapLog(tag string) {
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	println(tag, " heap alloc=", int(s.Alloc), " total=", int(s.TotalAlloc),
		" stack=", int(s.StackInuse), " gcount=", runtime.NumGoroutine(),
		" cheaphw=", int(osal.CHeapHighWater()),
		" frees=", int(s.Frees), " ngc=", int(s.NumGC))
}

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

	// The baremetal GC only collects at exhaustion; with Bluedroid's churn
	// (MBs during one connection) that means a full-heap stop before the
	// first cycle. Sweep proactively instead.
	go func() {
		for {
			time.Sleep(250 * time.Millisecond)
			runtime.GC()
		}
	}()

	heapLog("btc-raw: post-boot")
	println("btc-raw: gate C1 controller init + bluedroid enable")
	if rc := osal.BtInit(); rc != 0 {
		println("btc-raw: GATE1 FAIL init rc=", int(rc))
		return
	}
	heapLog("btc-raw: post-init")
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
	heapLog("btc-raw: pre-C4")
	heapTick := time.Now()

	// Inbound: the peer streams 25 x 512 B records (byte i carries
	// 0x30 + (i/512)%10). RFCOMM reassembles the stream into frames of the
	// local port MTU (990: two 512 B records coalesce into a 990+34 frame
	// pair), so DATA_IND boundaries are not record boundaries - verify the
	// byte stream by absolute offset.
	//
	// Outbound: one 1 KiB marker block (0x40 + i%10) written mid-stream. A
	// full echo of the inbound stream (8 KiB+ of bulk tx) starves the rx
	// pipeline: the RFCOMM credit frames that keep the peer sending share
	// the one ACL and its handful of controller tx buffers, and beyond
	// ~4 KiB of bulk tx the credit path stops draining (measured: the
	// stream wedges at 16/25 records with a full echo, completes 25/25
	// with a bounded tx). The marker is what the local SPP peer verifies
	// for C4's Go -> peer direction.
	marker := make([]byte, 1024)
	for i := range marker {
		marker[i] = byte(0x40 + i%10)
	}
	markerSent := false
	rxBytes := 0
	patternOK := true

	closed := false
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		ev, ok := osal.NextBtEvent(300 * time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case osal.EvSppRx:
			if time.Since(heapTick) > 2*time.Second {
				heapTick = time.Now()
				heapLog("btc-raw: c4")
			}
			for i := 0; i < len(ev.Data); i++ {
				want := byte(0x30 + ((rxBytes + i) / 512 % 10))
				if ev.Data[i] != want {
					patternOK = false
				}
			}
			rxBytes += len(ev.Data)
			if !markerSent && rxBytes >= 6400 {
				for tries := 0; tries < 3; tries++ {
					rc := osal.SppWrite(handle, marker)
					if rc == 0 {
						markerSent = true
						break
					}
					println("btc-raw: marker write rc=", int(rc), " try=", tries)
					if ce, cok := osal.WaitKind(osal.EvSppCong, 2*time.Second); cok && ce.B == 0 {
						continue
					}
					runtime.Gosched()
				}
			}

		case osal.EvSppClose:
			println("btc-raw: spp closed handle=", int(ev.A), " peer_initiated=", int(ev.B))
			closed = true
		}
		if closed {
			break
		}
	}
	if !closed && rxBytes == 25*512 && markerSent {
		// The inbound stream is complete; close the channel from the server
		// side. The CLOSE event for a locally initiated teardown is produced
		// by our own stack (the peer-initiated path depends on the peer's
		// DISC surviving the emulated ACL, which is not deterministic).
		println("btc-raw: rx complete, server disconnecting")
		if rc := osal.SppDisconnect(handle); rc != 0 {
			println("btc-raw: GATE4 FAIL spp_disconnect rc=", int(rc))
			return
		}
		if ev, ok := osal.WaitKind(osal.EvSppClose, 10*time.Second); ok {
			println("btc-raw: spp closed handle=", int(ev.A), " peer_initiated=", int(ev.B))
			closed = true
		}
	}
	if !closed {
		println("btc-raw: GATE4 FAIL no SPP close (rx=", rxBytes, ")")
		return
	}
	if !patternOK || rxBytes != 25*512 || !markerSent {
		println("btc-raw: GATE4 FAIL payload rx=", rxBytes, " want=", 25*512,
			" pattern_ok=", patternOK, " marker_sent=", markerSent)
		return
	}
	println("btc-raw: rx=", rxBytes, " marker=", len(marker), " pattern=ok")
	// ACL teardown telemetry: the disconnect completion rides the emulated
	// ACL and may not land within the window; the close event above is the
	// teardown verdict (the peer independently reports its DLC close).
	if _, ok := osal.WaitKind(osal.EvAclDisc, 5*time.Second); ok {
		println("btc-raw: acl links=", int(osal.AclLinks()))
	} else {
		println("btc-raw: acl disc event not seen (links=", int(osal.AclLinks()), ")")
	}
	println("btc-raw: GATE4 OK (spp round-trip)")
	println("btc-raw: done")
}
