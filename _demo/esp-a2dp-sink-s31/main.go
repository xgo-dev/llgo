// Baremetal ESP32-S31 A2DP sink probe: wait for an A2DP source (a phone,
// laptop, or BlueZ on Linux), let Bluedroid decode SBC to PCM, drain the
// PCM ring, and print control events plus received/delivered/dropped byte
// counters. The PCM is validated and counted here; an I2S/ES8311 playback
// pump can consume the same a2dpsink.Read stream.
//
// Build:
//
//	llgo build -force-esp-clang -target esp32s31-f-flash-radio -obin -o a2dp-sink.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsink"
	"github.com/xgo-dev/llgo/pkg/esp/bt/avrc"
)

const name = "llgo-a2dp-sink"

func main() {
	println("=== esp32s31 baremetal A2DP sink ===")
	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("a2dp: bt init ok backend =", bt.Backend())
	if err := bt.SetName(name); err != nil {
		println("FAIL SetName:", err.Error())
		return
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
		return
	}
	// Bluedroid requires AVRCP to initialize before A2DP.
	if err := avrc.Enable(); err != nil {
		println("FAIL avrc.Enable:", err.Error())
		return
	}
	if err := a2dpsink.Enable(); err != nil {
		println("FAIL a2dpsink.Enable:", err.Error())
		return
	}
	// Profile initialization clears the controller scan mode; re-arm
	// discoverability after it so peers can page us for pairing/connect.
	time.Sleep(time.Second)
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL re-discoverable after profiles:", err.Error())
		return
	}
	println("a2dp: READY name =", name, "waiting for a source")

	events := bt.Subscribe()
	defer events.Close()

	pcm := make([]byte, 2048)
	var lastRecv, lastDeliv, lastDrop uint32
	var localBytes uint32
	var peak int32
	var sumSquares int64
	var samples int64
	lastPrint := time.Now()
	for {
		for {
			ev, err := events.Next(0)
			if err != nil {
				break
			}
			handleEvent(ev)
		}
		// Drain all currently buffered PCM without blocking.
		for {
			n, err := a2dpsink.Read(pcm, 0)
			if err != nil || n <= 0 {
				break
			}
			localBytes += uint32(n)
			updatePCMStats(pcm[:n], &sumSquares, &samples, &peak)
		}
		if time.Since(lastPrint) >= 2*time.Second {
			recv, deliv, drop := a2dpsink.Stats()
			rms := int32(0)
			if samples > 0 {
				rms = int32(isqrt(uint64(sumSquares / samples)))
			}
			println("a2dp: stats recv=", recv, "deliv=", deliv, "drop=", drop,
				"delta recv=", recv-lastRecv, "deliv=", deliv-lastDeliv,
				"drop=", drop-lastDrop, "local=", localBytes,
				"rms=", rms, "peak=", peak)
			lastRecv, lastDeliv, lastDrop = recv, deliv, drop
			sumSquares, samples, peak = 0, 0, 0
			lastPrint = time.Now()
		}
		// A real sleep yields the scheduler like the rest of the S31 demos;
		// a busy Gosched loop starves the vendor Bluetooth tasks.
		time.Sleep(10 * time.Millisecond)
	}
}

func handleEvent(ev bt.Event) {
	switch bt.EventKind(ev.Kind) {
	case a2dpsink.EvConnected:
		println("a2dp: EVT connected handle=", int(ev.Handle), "addr=", ev.AddrString())
	case a2dpsink.EvDisconnected:
		println("a2dp: EVT disconnected status=", int(ev.Status), "addr=", ev.AddrString())
	case a2dpsink.EvAudioCfg:
		println("a2dp: EVT audio cfg rate=", int(ev.Aux), "channels=", int(ev.Status))
	case a2dpsink.EvAudioState:
		println("a2dp: EVT audio state=", int(ev.Aux))
	case a2dpsink.EvVolume:
		println("a2dp: EVT volume=", int(ev.Aux))
	case avrc.EvAvrcConn:
		println("a2dp: EVT avrc conn=", int(ev.Aux), "addr=", ev.AddrString())
	case avrc.EvVolume:
		println("a2dp: EVT avrc volume=", int(ev.Aux))
	case avrc.EvPlayStatus:
		println("a2dp: EVT avrc play status=", int(ev.Aux))
	case bt.EvOverflow:
		println("a2dp: EVT overflow ctrl=", int(ev.Status), "data=", int(ev.Aux))
	case bt.EvACLDisconnect:
		// Pairing bond setup disconnects the ACL; re-arm page/inquiry scan
		// so the peer can reconnect immediately without a board reset.
		println("a2dp: EVT acl disconnect reason=", int(ev.Aux))
		if err := bt.SetDiscoverable(true); err != nil {
			println("FAIL re-discoverable:", err.Error())
		}
	}
}

func updatePCMStats(p []byte, sumSquares *int64, samples *int64, peak *int32) {
	for i := 0; i+1 < len(p); i += 2 {
		v := int32(int16(uint16(p[i]) | uint16(p[i+1])<<8))
		*sumSquares += int64(v) * int64(v)
		*samples++
		a := v
		if a < 0 {
			a = -a
		}
		if a > *peak {
			*peak = a
		}
	}
}

// isqrt returns floor(sqrt(x)) without pulling math into the probe.
func isqrt(x uint64) uint64 {
	var r uint64
	bit := uint64(1) << 62
	for bit > x {
		bit >>= 2
	}
	for bit != 0 {
		if x >= r+bit {
			x -= r + bit
			r = (r >> 1) + bit
		} else {
			r >>= 1
		}
		bit >>= 2
	}
	return r
}
