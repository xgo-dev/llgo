// ESP32-C3 bare-metal BLE central for the GATT/pairing pair demo.
package main

import "github.com/xgo-dev/llgo/pkg/esp/ble"

const (
	svcUUID = 0xfff0
	valUUID = 0xfff1
	wrUUID  = 0xfff2
)

func printBonds(tag string) {
	peers, err := ble.BondedPeers()
	if err != nil {
		println("pair-central: bonds", tag, "failed:", err.Error())
		return
	}
	println("pair-central: bonds", tag, "=", len(peers))
}

func main() {
	println("pair-central: start")
	if err := ble.Init(); err != nil {
		println("pair-central: Init failed:", err.Error())
		return
	}
	println("pair-central: init ok backend=", ble.Backend())
	printBonds("at-init")
	if err := ble.SetSecurityParams(ble.SecurityParams{
		IoCap: ble.IoCapNoInputNoOutput,
		Bond:  true,
		MITM:  false,
	}); err != nil {
		println("pair-central: SetSecurityParams failed:", err.Error())
		return
	}
	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone, ble.EvConnect, ble.EvDisconnect, ble.EvNotify, ble.EvError)
	if _, err := ble.StartScan(ble.ScanOptions{IntervalMs: 60, WindowMs: 40, FilterDuplicates: true, DurationMs: 8000}); err != nil {
		println("pair-central: StartScan failed:", err.Error())
		return
	}
	var peer ble.Peer
	found := false
	var ev ble.Event
	for !found {
		if err := sub.NextInto(&ev, 10000); err != nil {
			println("pair-central: scan wait failed:", err.Error())
			return
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		if ev.Kind == ble.EvAdv {
			name := ble.AdvName(ev.AdvData())
			if name == "llgo-s3-pair" {
				peer = ev.Peer()
				found = true
				println("pair-central: FOUND", ble.AddrString(peer.Addr), "type=", peer.AddrType, "rssi=", ev.Rssi)
			}
		}
	}
	if !found {
		println("pair-central: FAIL peripheral not found")
		return
	}
	if err := ble.StopScan(); err != nil {
		println("pair-central: StopScan:", err.Error())
	}
	op, err := ble.Connect(peer, ble.ConnectOptions{TimeoutMs: 10000})
	if err != nil {
		println("pair-central: Connect submit failed:", err.Error())
		return
	}
	var conn ble.ConnID
	for {
		if err := sub.NextInto(&ev, 12000); err != nil {
			println("pair-central: connect wait failed:", err.Error())
			return
		}
		if ev.Kind == ble.EvConnect && ev.OpID == op {
			if ev.Status != 0 {
				println("pair-central: FAIL connect status=", ev.Status, "err=", ble.ErrName(ev.Status))
				return
			}
			conn = ev.ConnID
			break
		}
		if ev.Kind == ble.EvError {
			println("pair-central: connect ERR status=", ev.Status)
		}
	}
	println("pair-central: CONNECTED conn=", conn)
	printBonds("connect")
	if mtu, err := ble.MTU(conn); err != nil {
		println("pair-central: MTU failed:", err.Error())
	} else {
		println("pair-central: MTU=", mtu)
	}
	if err := ble.RequestSecurity(conn); err != nil {
		println("pair-central: RequestSecurity failed:", err.Error())
	}
	var pause ble.Event
	for i := 0; i < 3; i++ {
		sub.NextInto(&pause, 500)
	}

	svcs, err := ble.Services(conn)
	if err != nil {
		println("pair-central: Services failed:", err.Error())
		return
	}
	var svc ble.Service
	haveSvc := false
	for i := range svcs {
		println("pair-central: svc", svcs[i].UUID.String(), "handle=", svcs[i].Handle)
		if svcs[i].UUID == ble.UUID16(svcUUID) {
			svc = svcs[i]
			haveSvc = true
		}
	}
	if !haveSvc {
		println("pair-central: FAIL service not found")
		return
	}
	chars, err := ble.Characteristics(conn, svc.UUID)
	if err != nil {
		println("pair-central: Characteristics failed:", err.Error())
		return
	}
	var val, wr ble.Characteristic
	haveVal, haveWr := false, false
	for i := range chars {
		println("pair-central: chr", chars[i].UUID.String(), "handle=", chars[i].ValueHandle, "props=", chars[i].Properties)
		if chars[i].UUID == ble.UUID16(valUUID) {
			val = chars[i]
			haveVal = true
		}
		if chars[i].UUID == ble.UUID16(wrUUID) {
			wr = chars[i]
			haveWr = true
		}
	}
	if !haveVal || !haveWr {
		println("pair-central: FAIL characteristics missing", haveVal, haveWr)
		return
	}

	v, err := ble.Read(conn, val)
	if err != nil {
		println("pair-central: Read initial failed:", err.Error())
		return
	}
	println("pair-central: read-initial len=", len(v), "data=", string(v))
	if err := ble.Write(conn, val, []byte("central-write-123")); err != nil {
		println("pair-central: Write failed:", err.Error())
		return
	}
	println("pair-central: write ok")
	v, err = ble.Read(conn, val)
	if err != nil {
		println("pair-central: Read back failed:", err.Error())
		return
	}
	println("pair-central: read-back len=", len(v), "data=", string(v))
	if string(v) == "central-write-123" {
		println("pair-central: RW PASS")
	} else {
		println("pair-central: RW FAIL")
	}
	if err := ble.Write(conn, wr, []byte("second-char-write")); err != nil {
		println("pair-central: Write wr failed:", err.Error())
	} else {
		println("pair-central: write wr ok")
	}

	nsub, err := ble.SubscribeChar(conn, val)
	if err != nil {
		println("pair-central: SubscribeChar failed:", err.Error())
		return
	}
	// A bonded peripheral may have CCCD=1 restored already, so its
	// SubscribeChar write need not emit EvSubscribed. Write the notifying
	// characteristic once to trigger a deterministic notification.
	if err := ble.Write(conn, val, []byte("notify-trigger")); err != nil {
		println("pair-central: notify trigger write failed:", err.Error())
	}
	if err := nsub.NextInto(&ev, 5000); err != nil {
		println("pair-central: notify wait failed:", err.Error())
	} else {
		println("pair-central: notify handle=", ev.AttHandle, "len=", ev.DataLen, "data=", string(ev.DataBytes()))
		if string(ev.DataBytes()) == "notify-from-s3" {
			println("pair-central: NOTIFY PASS")
		} else {
			println("pair-central: NOTIFY FAIL")
		}
	}

	bonded := 0
	for i := 0; i < 10; i++ {
		peers, err := ble.BondedPeers()
		if err == nil && len(peers) > 0 {
			bonded = len(peers)
			break
		}
		var pause ble.Event
		sub.NextInto(&pause, 400)
	}
	if bonded > 0 {
		println("pair-central: BOND PASS peers=", bonded)
	} else {
		println("pair-central: BOND FAIL")
	}

	if err := ble.Disconnect(conn); err != nil {
		println("pair-central: Disconnect failed:", err.Error())
	}
	for i := 0; i < 4; i++ {
		if err := sub.NextInto(&ev, 1000); err != nil {
			continue
		}
		if ev.Kind == ble.EvDisconnect {
			println("pair-central: DISCONNECT reason=", ble.DisconnectReasonName(ev.Status))
			break
		}
	}
	println("pair-central: DONE")
	printBonds("at-end")
}
