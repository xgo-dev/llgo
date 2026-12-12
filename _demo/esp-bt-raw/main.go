// BLE gate sequence for the bare-metal S31 BT stack. Each gate prints one
// fixed marker line; per-gate emu logs land in the session artifacts
// (bt-osal/logs/).
//
//	gate1  controller init+enable (BLE) + NimBLE host sync
//	gate2  scan -> llgo-peer advertisement reports reach Go (emu --ble-hci
//	       bridges the controller to the Bumble virtual peer)
//	gate3  connect to the peer
//	gate4  GATT: discover services/characteristics, read FFF1, subscribe
//	       FFF2, write echo, notification round-trip
package main

import (
	"espbtraw/osal"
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
	println("bt-raw: boot")

	println("bt-raw: gate1 controller init + host sync")
	if rc := osal.BtInit(); rc != 0 {
		println("bt-raw: GATE1 FAIL init rc=", int(rc))
		return
	}
	if rc := osal.BleHostStart(); rc != 0 {
		println("bt-raw: GATE1 FAIL host_start rc=", int(rc))
		return
	}
	// The host task is a goroutine like every blob task; give it its first
	// slice so the sync handshake (its waitSem) can complete.
	runtime.Gosched()
	// host sync arrives via ble_hs_cfg.sync_cb once the HCI reset handshake
	// with the controller completes; poll it with a trace so a stall shows
	// its shape (event missing vs sync flag never set).
	for i := 0; i < 40; i++ {
		if ev, ok := osal.WaitKind(osal.EvSync, 500*time.Millisecond); ok {
			println("bt-raw: sync event a=", int(ev.A))
			break
		}
		if i%4 == 3 {
			println("bt-raw: waiting sync, synced=", osal.BleSynced())
		}
		if osal.BleSynced() {
			break
		}
	}
	if !osal.BleSynced() {
		println("bt-raw: GATE1 FAIL no host sync (synced=0)")
		osal.BlkStats()
		return
	}
	println("bt-raw: GATE1 OK (synced)")

	println("bt-raw: gate2 scan")
	runtime.Gosched()
	if rc := osal.BleScanStart(100, 50); rc != 0 {
		println("bt-raw: GATE2 FAIL scan_start rc=", int(rc))
		return
	}
	advSeen, peerSeen := 0, false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ev, ok := osal.NextBtEvent(300 * time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case osal.EvAdv:
			advSeen++
			if ev.B != 0 {
				peerSeen = true
			}
			if ev.B != 0 || advSeen <= 3 {
				println("bt-raw: adv rssi=", int(ev.A), " len=", int(ev.A&0xffff), " matched=", int(ev.B),
					" data[0:6]=", hexb(ev.Data[:min(6, len(ev.Data))]))
			}
		case osal.EvScanDone:
			deadline = time.Now() // exit loop
		case osal.EvReset:
			println("bt-raw: host reset rc=", int(ev.A))
		}
		if peerSeen && advSeen > 3 {
			break
		}
	}
	osal.BleScanStop()
	if !peerSeen {
		println("bt-raw: GATE2 FAIL no llgo-peer adv (reports=", advSeen, ")")
		osal.BlkStats()
		return
	}
	addr, atype := osal.BlePeerAddr()
	println("bt-raw: peer found addr=", hexb(addr[:]), " type=", int(atype))
	println("bt-raw: GATE2 OK (adv reports=", advSeen, ")")

	println("bt-raw: gate3 connect")
	if rc := osal.BleConnect(); rc != 0 {
		println("bt-raw: GATE3 FAIL connect rc=", int(rc))
		return
	}
	if _, ok := osal.WaitKind(osal.EvConnected, 15*time.Second); !ok {
		println("bt-raw: GATE3 FAIL no CONNECT event")
		osal.BlkStats()
		return
	}
	println("bt-raw: conn handle=", int(osal.BleConnHandle()))
	println("bt-raw: GATE3 OK (connected)")

	println("bt-raw: gate4 gatt")
	if rc := osal.BleDiscServices(); rc != 0 {
		println("bt-raw: GATE4 FAIL disc rc=", int(rc))
		return
	}
	// discovery completes when the read characteristic is in
	svcN, chrN := 0, 0
	cccdSeen := false
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ev, ok := osal.NextBtEvent(300 * time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case osal.EvSvc:
			svcN++
			println("bt-raw: svc start=", int(ev.A), " end=", int(ev.B))
		case osal.EvChr:
			chrN++
			println("bt-raw: chr handle=", int(ev.A), " role=", int(ev.B))
			if ev.B == 3 {
				cccdSeen = true
			}
			if ev.B == 1 && cccdSeen {
				deadline = time.Now() // both found: proceed
			}
		}
		if chrN >= 2 && cccdSeen {
			break
		}
	}
	if cccdSeen && osal.BleReadEcho() == 0 {
		println("bt-raw: read issued")
	} else {
		println("bt-raw: GATE4 FAIL discovery incomplete (svc=", svcN, " chr=", chrN, " cccd=", cccdSeen, ")")
		osal.BlkStats()
		return
	}
	if ev, ok := osal.WaitKind(osal.EvRead, 8*time.Second); !ok {
		println("bt-raw: GATE4 FAIL no read result")
		osal.BlkStats()
		return
	} else {
		println("bt-raw: read len=", int(ev.A), " val=", hexb(ev.Data))
	}
	if rc := osal.BleSubscribe(true); rc != 0 {
		println("bt-raw: GATE4 FAIL subscribe rc=", int(rc))
		return
	}
	if _, ok := osal.WaitKind(osal.EvWrite, 8*time.Second); !ok {
		println("bt-raw: GATE4 FAIL no subscribe ack")
		return
	}
	// echo write: the peer mirrors it back as a notification on FFF2
	payload := []byte("llgo-bt-raw-echo")
	if rc := osal.BleWriteEcho(payload); rc != 0 {
		println("bt-raw: GATE4 FAIL write rc=", int(rc))
		return
	}
	if _, ok := osal.WaitKind(osal.EvWrite, 8*time.Second); !ok {
		println("bt-raw: GATE4 FAIL no write ack")
		return
	}
	ev, ok := osal.WaitKind(osal.EvNotify, 10*time.Second)
	if !ok {
		println("bt-raw: GATE4 FAIL no notification")
		osal.BlkStats()
		return
	}
	match := len(ev.Data) == len(payload)
	if match {
		for i := range payload {
			if ev.Data[i] != payload[i] {
				match = false
				break
			}
		}
	}
	println("bt-raw: notify len=", len(ev.Data), " val=", hexb(ev.Data), " match=", match)
	if !match {
		println("bt-raw: GATE4 FAIL notify payload mismatch")
		return
	}
	if rc := osal.BleDisconnect(); rc != 0 {
		println("bt-raw: GATE4 FAIL disconnect rc=", int(rc))
		return
	}
	if ev, ok := osal.WaitKind(osal.EvDisconnect, 8*time.Second); !ok {
		println("bt-raw: GATE4 FAIL no disconnect event")
		osal.BlkStats()
		return
	} else {
		println("bt-raw: disconnected reason=", int(ev.A))
	}
	println("bt-raw: GATE4 OK (gatt round-trip)")
	println("bt-raw: done")
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
