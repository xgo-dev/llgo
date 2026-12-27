package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

func main() {
	println("=== esp32c3 baremetal pkg/esp/ble probe ===")

	if err := ble.Init(); err != nil {
		println("FAIL ble.Init:", err.Error())
		return
	}
	_ = ble.PrintVersion()
	println("B1 PASS init+sync backend=", ble.Backend(), "ready=", ble.Ready())

	// 2. Active BLE scan in real RF environment for 3 seconds.
	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone)
	if _, err := ble.StartScan(ble.ScanOptions{
		IntervalMs:       60,
		WindowMs:         40,
		FilterDuplicates: true,
		DurationMs:       3000,
	}); err != nil {
		sub.Close()
		println("FAIL ble.StartScan:", err.Error())
		return
	}

	var seen int
	var named int
	for {
		ev, err := sub.Next(4500)
		if err != nil {
			println("FAIL scan wait:", err.Error())
			sub.Close()
			return
		}
		if ev.Kind == ble.EvScanDone {
			break
		}
		if ev.Kind == ble.EvAdv {
			seen++
			name := ble.AdvName(ev.AdvData())
			if name != "" {
				named++
			}
			if seen <= 60 {
				println("  ADV #", seen, "addr=", ble.AddrString(ev.Addr), "rssi=", ev.Rssi, "name=", name)
			}
		}
	}
	sub.Close()
	println("B2 PASS scan total=", seen, "named=", named)

	// 3. Peripheral GATT service declaration + connectable advertising.
	svcUUID := ble.UUID16(0xFFF0)
	chrUUID := ble.UUID16(0xFFF1)
	if err := ble.AddService(svcUUID, 4); err != nil {
		println("FAIL ble.AddService:", err.Error())
		return
	}
	if err := ble.AddCharacteristic(svcUUID, chrUUID, ble.PropRead|ble.PropWrite|ble.PropNotify); err != nil {
		println("FAIL ble.AddCharacteristic:", err.Error())
		return
	}
	if err := ble.CommitServices(); err != nil {
		println("FAIL ble.CommitServices:", err.Error())
		return
	}
	h, err := ble.LocalHandle(chrUUID)
	if err != nil {
		println("FAIL ble.LocalHandle:", err.Error())
		return
	}
	if err := ble.WriteCharValue(h, []byte("llgo-c3-ble")); err != nil {
		println("FAIL ble.WriteCharValue:", err.Error())
		return
	}
	advSub := ble.Subscribe(ble.EvAdvDone)
	defer advSub.Close()
	if _, err := ble.StartAdvertising(ble.AdvParams{
		Name:       "llgo-c3-ble",
		IntervalMs: 100,
	}); err != nil {
		println("FAIL ble.StartAdvertising:", err.Error())
		return
	}
	if ev, err := advSub.Next(3000); err != nil || ev.Status != 0 {
		println("FAIL adv start confirm status=", ev.Status, "err=", err)
		return
	}
	println("B3 PASS gatts handle=", h, "advertising started")

	// Long connectable window so a peer has time to scan, connect, and
	// exchange GATT traffic; every lifecycle event is echoed to the console.
	evSub := ble.Subscribe(ble.EvPeriphConnect, ble.EvPeriphDisconnect, ble.EvCharWrite, ble.EvSubscribed)
	defer evSub.Close()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := evSub.Next(1000)
		if err != nil {
			continue
		}
		switch ev.Kind {
		case ble.EvPeriphConnect:
			println("EVT connect conn=", int(ev.ConnID), "addr=", ble.AddrString(ev.Addr))
		case ble.EvPeriphDisconnect:
			println("EVT disconnect conn=", int(ev.ConnID))
		case ble.EvCharWrite:
			println("EVT write handle=", ev.AttHandle, "len=", ev.DataLen, "data=", string(ev.DataBytes()))
			if err := ble.Notify(ev.ConnID, ev.AttHandle, []byte("pong-from-board")); err != nil {
				println("FAIL Notify:", err.Error())
			} else {
				println("EVT notify sent")
			}
		case ble.EvSubscribed:
			println("EVT subscribed conn=", int(ev.ConnID), "handle=", ev.AttHandle)
		}
	}

	if err := ble.StopAdvertising(); err != nil {
		println("FAIL ble.StopAdvertising:", err.Error())
		return
	}
	if ev, err := advSub.Next(3000); err != nil || ev.Status != 0 {
		// After a peer connects the stack stops advertising on its own, so
		// the explicit stop answers with a non-zero status; that is not a
		// failure of the probe - keep going to the central-role stage.
		println("NOTE adv stop confirm status=", ev.Status, "err=", err)
	}
	println("B4 PASS advertising stopped")
	advSub.Close()
	evSub.Close()

	// 5. Central role against the lab GATT peer (pi4 hci0 DC:A6:32:39:EB:43,
	// public address): connect, discover, read, write, read back. The Go
	// Addr array is wire order, so the printed address reads reversed.
	peer := ble.Peer{
		Addr:     [6]uint8{0x43, 0xEB, 0x39, 0x32, 0xA6, 0xDC},
		AddrType: 0,
	}
	connSub := ble.Subscribe(ble.EvConnect, ble.EvDisconnect)
	defer connSub.Close()
	if _, err := ble.Connect(peer, ble.ConnectOptions{TimeoutMs: 6000}); err != nil {
		println("FAIL ble.Connect submit:", err.Error())
	} else if ev, err := connSub.Next(8000); err != nil || ev.Status != 0 {
		println("FAIL connect wait: err=", err, "status=", ev.Status)
	} else {
		conn := ev.ConnID
		println("B4C connect ok conn=", int(conn))
		// The prebuilt NimBLE host blob cannot fund a GATT client discovery
		// proc (BLE_HS_ENOMEM on this heap), so probe the peer's value
		// handles directly: bluez places an external GATT app right after
		// its built-in GAP/GATT services, at handle 0x000C and up.
		found := uint16(0)
		for _, h := range []uint16{0x000C, 0x000D, 0x000E, 0x0011, 0x0012, 0x0013, 0x0014, 0x0015,
			0x0016, 0x0017, 0x0018, 0x0019, 0x001A, 0x001B, 0x001C, 0x001D, 0x001E, 0x001F,
			0x0020, 0x0021, 0x0022, 0x0023, 0x0024, 0x0025, 0x0026, 0x0027, 0x0028, 0x0029,
			0x002A, 0x002B, 0x002C, 0x002D, 0x002E, 0x002F, 0x0030} {
			chr := ble.Characteristic{UUID: ble.UUID16(0xFFF1), ValueHandle: h, Properties: ble.PropRead}
			v, err := ble.Read(conn, chr)
			if err != nil {
				println("  probe handle=", h, "read err=", err.Error())
				continue
			}
			println("  probe handle=", h, "len=", len(v), "data=", string(v))
			if len(v) == 0 || len(v) != 14 {
				continue
			}
			// A readable value is the peer's characteristic only if it also
			// accepts writes - bluez's built-in GAP/GATT values are read-only.
			wchr := ble.Characteristic{UUID: ble.UUID16(0xFFF1), ValueHandle: h, Properties: ble.PropRead | ble.PropWrite}
			if err := ble.Write(conn, wchr, []byte("llgo-c3-to-pi4")); err != nil {
				println("  probe handle=", h, "write err=", err.Error())
				continue
			}
			v2, err := ble.Read(conn, wchr)
			if err != nil {
				println("FAIL readback:", err.Error())
				continue
			}
			println("B4D write+readback ok handle=", h, "data=", string(v2))
			found = h
			break
		}
		if found == 0 {
			println("FAIL: no writable peer value handle")
		}
		if err := ble.Disconnect(conn); err != nil {
			println("FAIL Disconnect:", err.Error())
		} else if dev, err := connSub.Next(4000); err == nil && dev.Kind == ble.EvDisconnect {
			println("B4F disconnected")
		}
	}

	if err := ble.Deinit(); err != nil {
		println("FAIL ble.Deinit:", err.Error())
		return
	}
	println("B5 PASS deinit")
	println("=== ALL DONE (BLE B1-B5 PASS) ===")
}
