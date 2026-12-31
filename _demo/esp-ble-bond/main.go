// esp-ble-bond: BLE peripheral probe that exercises NVS-backed bond storage
// on both BLE stacks (NimBLE on ESP32-C3/S3, Bluedroid on ESP32-S31).
//
// Build for either chip:
//
//	llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app.bin .
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
//
// The probe prints the peers rebuilt from NVS at boot (so a reboot after
// pairing shows whether the bond survived), advertises a GATT service, and
// prints newly stored bonds as they appear.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

func peersKey(peers []ble.Peer) string {
	s := ""
	for _, p := range peers {
		s += ble.AddrString(p.Addr) + "/" + itoa(int(p.AddrType)) + ","
	}
	return s
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func dumpBonds(tag string) []ble.Peer {
	peers, err := ble.BondedPeers()
	if err != nil {
		println(tag, "bonds error:", err.Error())
		return nil
	}
	if len(peers) == 0 {
		println(tag, "bonds: none")
		return peers
	}
	println(tag, "bonds:", len(peers))
	for i, p := range peers {
		println(tag, "bond", i, ble.AddrString(p.Addr), "type", int(p.AddrType))
	}
	return peers
}

func main() {
	println("esp-ble-bond: probe start backend", ble.Backend())
	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	println("READY backend", ble.Backend())

	// Rebuild bonds from NVS before any new pairing occurs.
	bootPeers := dumpBonds("boot")
	println("BOOT_BONDS", len(bootPeers), peersKey(bootPeers))

	// Just Works + bonding: a peer needs no passkey and gets long-term keys
	// it can reconnect with.
	if err := ble.SetSecurityParams(ble.SecurityParams{
		IoCap: ble.IoCapNoInputNoOutput,
		Bond:  true,
	}); err != nil {
		println("FAIL SetSecurityParams:", err.Error())
		return
	}

	svcUUID := ble.UUID16(0xFFF0)
	chrUUID := ble.UUID16(0xFFF1)
	if err := ble.AddService(svcUUID, 4); err != nil {
		println("FAIL AddService:", err.Error())
		return
	}
	if err := ble.AddCharacteristic(svcUUID, chrUUID, ble.PropRead|ble.PropWrite|ble.PropNotify); err != nil {
		println("FAIL AddCharacteristic:", err.Error())
		return
	}
	if err := ble.CommitServices(); err != nil {
		println("FAIL CommitServices:", err.Error())
		return
	}
	if h, err := ble.LocalHandle(chrUUID); err == nil {
		_ = ble.WriteCharValue(h, []byte("llgo-bond"))
		println("gatt characteristic handle", int(h))
	}

	advSub := ble.Subscribe(ble.EvAdvDone)
	defer advSub.Close()
	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-bond-probe", IntervalMs: 100}); err != nil {
		println("FAIL StartAdvertising:", err.Error())
		return
	}
	if ev, err := advSub.Next(8000); err != nil || ev.Status != 0 {
		println("FAIL adv confirm status", int(ev.Status), "err", err != nil)
		return
	}
	println("ADVERTISING as llgo-bond-probe")

	sub := ble.Subscribe(ble.EvPeriphConnect, ble.EvPeriphDisconnect,
		ble.EvCharWrite, ble.EvSubscribed, ble.EvError)
	defer sub.Close()

	last := peersKey(bootPeers)
	for {
		if ev, err := sub.Next(1000); err == nil {
			switch ev.Kind {
			case ble.EvPeriphConnect:
				println("EVT connect conn", int(ev.ConnID), "addr", ble.AddrString(ev.Addr), "type", int(ev.AddrType))
			case ble.EvPeriphDisconnect:
				println("EVT disconnect conn", int(ev.ConnID), "status", int(ev.Status))
			case ble.EvCharWrite:
				println("EVT write handle", int(ev.AttHandle), "len", int(ev.DataLen))
			case ble.EvSubscribed:
				println("EVT subscribed handle", int(ev.AttHandle), "flags", int(ev.Status))
			case ble.EvError:
				println("EVT error status", int(ev.Status))
			}
		}
		peers, err := ble.BondedPeers()
		if err == nil {
			if k := peersKey(peers); k != last {
				last = k
				dumpBonds("updated")
				println("BOND_COUNT", len(peers))
			}
		}
	}
}
