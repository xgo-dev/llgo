// Baremetal ESP32-S31 A2DP sink + AVRCP controller probe: wait for a phone or
// another A2DP source to connect, drain the decoded PCM ring and print the
// audio/control events. The PCM is not sent to I2S here; the reader loop is
// the same one an I2S pump would run.
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsink"
	"github.com/xgo-dev/llgo/pkg/esp/bt/avrc"
)

func main() {
	println("=== esp32s31 baremetal A2DP sink + AVRCP controller ===")
	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	if err := bt.SetName("llgo-a2dp-sink"); err != nil {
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
	println("READY sink, waiting for an A2DP source")

	events := bt.Subscribe()
	defer events.Close()
	lastStats := time.Now()
	pcm := make([]byte, 4096)
	for {
		if ev, err := events.Next(0); err == nil {
			switch bt.EventKind(ev.Kind) {
			case a2dpsink.EvConnected:
				println("EVT connected handle", int(ev.Handle), "addr", ev.AddrString())
			case a2dpsink.EvDisconnected:
				println("EVT disconnected status", int(ev.Status), "addr", ev.AddrString())
			case a2dpsink.EvAudioCfg:
				println("EVT audio cfg rate", int(ev.Aux), "channels", int(ev.Status))
			case a2dpsink.EvAudioState:
				println("EVT audio state", int(ev.Aux))
			case avrc.EvAvrcConn:
				println("EVT avrc conn", int(ev.Aux), "addr", ev.AddrString())
				if ev.Aux == 1 {
					if err := avrc.SetVolume(64); err != nil {
						println("avrc.SetVolume err:", err.Error())
					}
					if err := avrc.Play(); err != nil {
						println("avrc.Play err:", err.Error())
					}
				}
			case avrc.EvVolume:
				println("EVT volume", int(ev.Aux))
			case avrc.EvPlayStatus:
				println("EVT play status", int(ev.Aux), "len", int(ev.Handle), "pos", int(ev.Status))
			case avrc.EvPassThrough:
				println("EVT passthrough key", int(ev.Handle), "state", int(ev.Aux), "rsp", int(ev.Status))
			}
		}
		n, err := a2dpsink.Read(pcm, 10)
		if err == nil && n > 0 {
			// An I2S pump would write pcm[:n] to its channel here.
		}
		if time.Since(lastStats) >= 5*time.Second {
			recv, deliv, drop := a2dpsink.Stats()
			println("stats: recv", int(recv), "read", int(deliv), "drop", int(drop))
			lastStats = time.Now()
		}
	}
}
