// esp-ble-bond-central: BLE central probe paired with esp-ble-bond.
//
// Scans for the llgo-bond-probe peripheral, connects, requests pairing with
// Just Works + bonding, then prints the bond list. The stored bond is what
// makes a second run reconnect without pairing again.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

func peersKey(peers []ble.Peer) string {
	s := ""
	for _, p := range peers {
		s += ble.AddrString(p.Addr) + ","
	}
	return s
}

func main() {
	println("esp-ble-bond-central: start backend", ble.Backend())
	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	println("READY backend", ble.Backend())
	if peers, err := ble.BondedPeers(); err == nil {
		println("BOOT_BONDS", len(peers), peersKey(peers))
	}
	if err := ble.SetSecurityParams(ble.SecurityParams{
		IoCap: ble.IoCapNoInputNoOutput,
		Bond:  true,
	}); err != nil {
		println("FAIL SetSecurityParams:", err.Error())
		return
	}

	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone)
	if _, err := ble.StartScan(ble.ScanOptions{
		IntervalMs: 60, WindowMs: 40, FilterDuplicates: true, DurationMs: 8000,
	}); err != nil {
		println("FAIL StartScan:", err.Error())
		return
	}
	var target ble.Peer
	found := false
	for !found {
		ev, err := sub.Next(10000)
		if err != nil {
			println("FAIL scan wait:", err.Error())
			sub.Close()
			return
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		if ev.Kind == ble.EvAdv {
			name := ble.AdvName(ev.AdvData())
			if name != "" {
				println("ADV", ble.AddrString(ev.Addr), "rssi", int(ev.Rssi), "name", name)
			}
			if name == "llgo-bond-probe" {
				target = ev.Peer()
				found = true
			}
		}
	}
	sub.Close()
	if !found {
		println("FAIL: llgo-bond-probe not found")
		return
	}
	if err := ble.StopScan(); err != nil {
		println("NOTE StopScan:", err.Error())
	}
	println("FOUND peer", ble.AddrString(target.Addr), "type", int(target.AddrType))

	connSub := ble.Subscribe(ble.EvConnect, ble.EvDisconnect, ble.EvError)
	defer connSub.Close()
	if _, err := ble.Connect(target, ble.ConnectOptions{TimeoutMs: 8000}); err != nil {
		println("FAIL Connect:", err.Error())
		return
	}
	var conn ble.ConnID
	for {
		ev, err := connSub.Next(10000)
		if err != nil {
			println("FAIL connect wait:", err.Error())
			return
		}
		if ev.Kind == ble.EvError {
			println("EVT error op", int(ev.OpID), "conn", int(ev.ConnID), "status", int(ev.Status))
			continue
		}
		if ev.Kind == ble.EvConnect {
			println("CONNECT status", int(ev.Status), "conn", int(ev.ConnID))
			if ev.Status != 0 {
				return
			}
			conn = ev.ConnID
			break
		}
	}
	time.Sleep(1000 * time.Millisecond)
	if err := ble.RequestSecurity(conn); err != nil {
		println("FAIL RequestSecurity:", err.Error())
		return
	}
	println("REQUESTED security on conn", int(conn))
	bonded := false
	for i := 0; i < 30; i++ {
		if ev, err := connSub.Next(1000); err == nil {
			if ev.Kind == ble.EvDisconnect {
				println("EVT disconnect status", int(ev.Status))
				break
			}
			if ev.Kind == ble.EvError {
				println("EVT error status", int(ev.Status))
			}
		}
		peers, err := ble.BondedPeers()
		if err == nil && len(peers) > 0 {
			println("BOND_COUNT", len(peers), peersKey(peers))
			bonded = true
			break
		}
	}
	if bonded {
		// Keep the link up until the peer disconnects: disconnecting right
		// after our own store shows the bond makes the peer report an SMP
		// timeout and drop its copy before key distribution finishes.
		println("BOND_KEEPALIVE")
		for {
			if ev, err := connSub.Next(1000); err == nil && ev.Kind == ble.EvDisconnect {
				println("EVT disconnect status", int(ev.Status))
				break
			}
		}
	}
	if err := ble.Disconnect(conn); err != nil {
		println("NOTE Disconnect:", err.Error())
	}
	time.Sleep(1000 * time.Millisecond)
	_ = ble.Deinit()
	println("done")
}
