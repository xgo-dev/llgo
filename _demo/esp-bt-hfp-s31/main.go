// Baremetal ESP32-S31 HFP Hands-Free client (HF) probe: bring up Bluedroid,
// enable the HFP client profile, optionally connect to an audio gateway at
// peerAddr (edit it to your phone's BD address; zero leaves it unconnected),
// and print the connection, call, and indicator events.
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/hfpclient"
)

// peerAddr is the AG (phone) address in Bluedroid byte order (MSB first).
// Leave it zero to only enable the profile and observe incoming events.
var peerAddr [6]uint8

func main() {
	println("=== esp32s31 baremetal HFP hands-free client ===")
	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	if err := bt.SetName("llgo-hfp"); err != nil {
		println("FAIL SetName:", err.Error())
		return
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
		return
	}
	if err := hfpclient.Enable(); err != nil {
		println("FAIL hfpclient.Enable:", err.Error())
		return
	}
	if err := hfpclient.StartAudio(); err != nil {
		println("FAIL hfpclient.StartAudio:", err.Error())
		return
	}
	println("HFP client ready, connected=", hfpclient.IsConnected())

	events := bt.Subscribe()
	defer events.Close()
	if peerAddr != [6]uint8{} {
		if err := hfpclient.Connect(peerAddr, 15000); err != nil {
			println("Connect err:", err.Error())
		} else {
			println("SLC connected")
		}
	}
	for {
		ev, err := events.Next(1000)
		if err != nil {
			continue
		}
		pcm := make([]byte, 320)
		if n, err := hfpclient.ReadAudio(pcm, 0); err == nil && n > 0 {
			// A speaker/I2S pump would write pcm[:n] here (8 kHz, S16 LE mono).
		}
		switch bt.EventKind(ev.Kind) {
		case hfpclient.EvConnState:
			println("EVT conn state", int(ev.Status), "peer_feat", int(ev.Aux), "addr", ev.AddrString())
		case hfpclient.EvAudioState:
			println("EVT audio state", int(ev.Status), "handle", int(ev.Handle), "frame", int(ev.Aux))
			rx, del, drop, queued, sent := hfpclient.AudioStats()
			println("audio stats", int(rx), int(del), int(drop), int(queued), int(sent))
		case hfpclient.EvCall:
			println("EVT call", int(ev.Status))
		case hfpclient.EvCallSetup:
			println("EVT call setup", int(ev.Status))
			if ev.Status == 1 {
				println("incoming call from", hfpclient.LastText())
			}
		case hfpclient.EvCallHeld:
			println("EVT call held", int(ev.Status))
		case hfpclient.EvRing:
			println("EVT ring")
		case hfpclient.EvClip:
			println("EVT clip", hfpclient.LastText())
		case hfpclient.EvCcwa:
			println("EVT call waiting", hfpclient.LastText())
		case hfpclient.EvCnum:
			println("EVT subscriber", hfpclient.LastText())
		case hfpclient.EvOperator:
			println("EVT operator", hfpclient.LastText())
		case hfpclient.EvAtResponse:
			println("EVT AT response", int(ev.Status), "cme", int(ev.Aux))
		case hfpclient.EvVolumeControl:
			println("EVT volume target", int(ev.Status), "gain", int(ev.Aux))
		case hfpclient.EvProfState:
			println("EVT profile state", int(ev.Status))
		}
	}
}
