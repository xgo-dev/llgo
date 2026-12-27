// Zero-script baremetal ESP32-S31 Classic Bluetooth (SPP) + Bluedroid BLE
// dual-mode probe using pkg/esp/bt and pkg/esp/ble on a single shared
// Bluedroid BTDM stack (no NimBLE, no FreeRTOS, no ESP-IDF project).
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

func main() {
	println("=== esp32s31 baremetal pkg/esp/bt + pkg/esp/ble (shared Bluedroid BTDM) ===")

	// Gate B1: Classic BT Init (acquires shared BTDM controller + Bluedroid Host)
	if err := bt.Init(); err != nil {
		println("B1 FAIL bt.Init:", err.Error())
		return
	}
	println("B1 PASS bt.Init backend=", bt.Backend(), "ready=", bt.Ready())

	// Gate B2: BLE Init on the EXACT SAME Bluedroid Host (zero NimBLE linked)
	if err := ble.Init(); err != nil {
		println("B2 FAIL ble.Init:", err.Error())
		return
	}
	println("B2 PASS ble.Init backend=", ble.Backend(), "ready=", ble.Ready())

	// Radio-TX discriminator: BLE advertising exercises the same radio
	// silicon as classic inquiry responses. If the pi4 lescan sees this,
	// the radio is alive and the classic-only path is the problem.
	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-ble-probe"}); err != nil {
		println("B2 FAIL adv:", err.Error())
	} else {
		println("B2 adv started")
	}
	time.Sleep(2 * time.Second)
	println("DTM rc=", ble.DtmRc())

	// RX reverse-verification: the pi4 advertises, the board scans. If the
	// pi4's adv lands here the RX path lives and the carrier silence is a
	// TX-only problem; if nothing is heard the whole RF chain is dead.
	sub := ble.Subscribe(ble.EvAdv, ble.EvScanDone)
	if _, err := ble.StartScan(ble.ScanOptions{DurationMs: 15000}); err != nil {
		println("RX FAIL StartScan:", err.Error())
	} else {
		println("RX scanning 15s for pi4 adv")
		seen := 0
		for i := 0; i < 20; i++ {
			ev, err := sub.Next(1200)
			if err != nil {
				break
			}
			if ev.Kind == ble.EvScanDone {
				println("RX scan done")
				break
			}
			if ev.Kind == ble.EvAdv {
				seen++
			}
		}
		println("RX scan devices=", seen)
	}

	// Gate B3: Classic GAP device name + discoverable + SPP server listen (SCN 1)
	println("B3 pre SetName")
	if err := bt.SetName("llgo-classic"); err != nil {
		println("B3 FAIL SetName:", err.Error())
		return
	}
	println("B3 pre SetDiscoverable")
	if err := bt.SetDiscoverable(true); err != nil {
		println("B3 FAIL SetDiscoverable:", err.Error())
		return
	}
	println("B3 pre SPPListen")
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-classic-spp"}); err != nil {
		println("B3 FAIL SPPListen:", err.Error())
		return
	}
	println("B3 PASS SPP server listening on SCN 1")

	// Soak: discoverable with the SPP server listening, one heartbeat line
	// every 5 s for 10 minutes - the peer (pi4) watches presence and the
	// serial log must stay panic-free for the whole window.
	for i := 0; i < 24; i++ {
		time.Sleep(5 * time.Second)
		println("idle", i)
	}

	// Gate B4: Accept peer connection (bt-spp-peer on the pi4), verify
	// 25 x 512 B stream, write 1 KiB marker back, and close cleanly.
	conn, err := bt.SPPAccept(180000)
	if err != nil {
		println("B4 FAIL SPPAccept:", err.Error())
		return
	}
	println("B4 PASS peer connected handle=", int(conn.Handle()), "addr=", conn.AddrString())

	const wantBytes = 25 * 512
	buf := make([]byte, 1024)
	got := 0
	bad := 0
	markerSent := false
	streamDeadline := time.Now().Add(30 * time.Second)

	for got < wantBytes && time.Now().Before(streamDeadline) {
		n, rerr := conn.Read(buf, 500)
		if n > 0 {
			for i := 0; i < n; i++ {
				want := byte(0x30 + (((got + i) / 512) % 10))
				if buf[i] != want {
					bad++
				}
			}
			got += n
			if !markerSent && got >= 6400 {
				marker := make([]byte, 1024)
				for i := range marker {
					marker[i] = byte(0x40 + (i % 10))
				}
				if _, werr := conn.Write(marker, 5000); werr != nil {
					println("B4 FAIL SPP Write marker:", werr.Error())
					return
				}
				markerSent = true
				println("B4 marker 1024B sent at rx=", got)
			}
			continue
		}
		if rerr != nil && rerr != bt.ErrTimeout {
			println("B4 read stopped:", rerr.Error())
			break
		}
	}

	println("B4 rx=", got, "bad=", bad, "markerSent=", markerSent)
	if got != wantBytes || bad != 0 || !markerSent {
		println("B4 FAIL stream mismatch")
		return
	}
	if err := conn.Close(); err != nil {
		println("B4 close note:", err.Error())
	}
	time.Sleep(500 * time.Millisecond)

	if err := ble.Deinit(); err != nil {
		println("B5 FAIL ble.Deinit:", err.Error())
		return
	}
	if err := bt.Deinit(); err != nil {
		println("B5 FAIL bt.Deinit:", err.Error())
		return
	}
	println("B5 PASS dual-mode deinit clean")
	println("=== ALL DONE (S31 BTDM SPP+BLE B1-B5 PASS) ===")
}
