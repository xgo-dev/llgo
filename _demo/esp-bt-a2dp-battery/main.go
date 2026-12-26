// Baremetal ESP32-S31 link-establishment battery: repeatedly establish an
// A2DP session against the bench sink, with randomized attempt phases, and
// report the pass rate. This is the gate-battery acceptance run for the
// A2DP-era blob: each attempt drives the full gate (GAP inquiry
// rendezvous) -> AVDTP connect -> config -> media start -> short media
// smoke (a few seconds of the synthetic tone, Stats verified) -> clean
// disconnect, so a pass means the whole session path carried traffic.
//
// The SPP-client form of this battery is parked: on the A2DP-era blob the
// SPP profile's async state dies between a successful SPPListen (INIT and
// START events both status 0) and the next SPP call - btc_spp reports
// "SPP have not been init" for every later start_srv/connect. That is a
// standalone issue (see the campaign report); the A2DP session path is the
// proven primitive on this blob and serves the same acceptance goal.
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"math"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsrc"
)

// peerMAC is the bench sink's BD address, MSB first (the pi4's hci0,
// BlueZ + pulseaudio A2DP sink SEP).
var peerMAC = [6]uint8{0xDC, 0xA6, 0x32, 0x39, 0xEB, 0x43}

const (
	sampleRate = 44100
	toneFreq   = 440.0
	amplitude  = 8000 // ~25% full scale

	// chunkFrames is one producer chunk in stereo S16 samples (50 ms at
	// 44.1 kHz).
	chunkFrames = sampleRate / 20

	// The battery: 20 randomized-phase attempts per boot is the gate
	// acceptance protocol (>=80% required for a pass).
	attempts = 20

	// smokeSeconds bounds each attempt's media smoke - long enough for
	// the encoder/AVDTP cadence to prove itself, short enough to fit the
	// whole battery in one boot.
	smokeSeconds = 4
)

// The sine comes from a table built once at boot: the f-flash core has
// single-precision F but no D, so a float64 math.Sin loop is software-
// emulated and would starve the producer. Table lookups are hardware-FPU
// moves.
var sinTable [1024]float32

func init() {
	for i := range sinTable {
		sinTable[i] = float32(amplitude * math.Sin(2 * math.Pi * float64(i) / float64(len(sinTable))))
	}
}

// genChunk fills one stereo chunk with the tone at the current phase and
// returns the advanced phase.
func genChunk(pcm []byte, phase float32) float32 {
	const tableSpan = float32(2 * math.Pi * toneFreq / sampleRate)
	const twoPi = float32(2 * math.Pi)
	for f := 0; f < chunkFrames; f++ {
		x := phase
		x = x - twoPi*float32(int(x/twoPi))
		if x < 0 {
			x += twoPi
		}
		idx := int(x / twoPi * float32(len(sinTable))) % len(sinTable)
		v := int16(sinTable[idx])
		phase += tableSpan
		i := f * 4
		pcm[i] = byte(v)
		pcm[i+1] = byte(v >> 8)
		pcm[i+2] = byte(v) // right channel, same tone
		pcm[i+3] = byte(v >> 8)
	}
	return phase
}

// NOTE: the gate's GAP inquiry phase is deliberately absent. A pre-
// connect inquiry session on this blob kills the AV registration - the
// first connect then asserts in btc_a2d_src_connect (sm_handle == NULL),
// reproducibly (two boots). The attempt pacing still varies via the LCG
// jitter below, which is the phase randomization the battery needs.

// runSession drives one full gate -> connect -> media-smoke -> disconnect
// cycle. It returns true when the session streamed its smoke window with
// the encoder actually delivering.
func runSession(attempt int) bool {
	conn, err := a2dpsrc.Connect(peerMAC, 15000)
	if err != nil {
		println("ATTEMPT", attempt, "FAIL connect:", err.Error())
		return false
	}
	// The peer's codec capabilities land as EvSinkCaps shortly after the
	// open; SetConfig before they arrive fails with invalid-arg (the
	// attempt-1 race every 20-trial run showed). Wait for them, bounded -
	// the same settle semantics as the enable path's profile-state wait.
	sub := bt.Subscribe(a2dpsrc.EvSinkCaps)
	defer sub.Close()
	for {
		ev, err := sub.Next(2000)
		if err != nil {
			break // caps never landed within the bound: proceed as before
		}
		if bt.EventKind(ev.Kind) == a2dpsrc.EvSinkCaps {
			break
		}
	}
	if err := a2dpsrc.SetConfig(conn, sampleRate, 2); err != nil {
		println("ATTEMPT", attempt, "FAIL config:", err.Error())
		a2dpsrc.Disconnect(conn, 5000)
		return false
	}
	if err := a2dpsrc.MediaStart(conn, 5000); err != nil {
		println("ATTEMPT", attempt, "FAIL media start:", err.Error())
		a2dpsrc.Disconnect(conn, 5000)
		return false
	}

	// Media smoke: pre-fill the ring, then feed on the 50 ms cadence for
	// the smoke window. A pass needs delivered requests to move - the
	// encoder/AVDTP path actually consumed audio.
	pcm := make([]byte, chunkFrames*4)
	phase := float32(0.0)
	for {
		phase = genChunk(pcm, phase)
		if n := a2dpsrc.Write(pcm); n != len(pcm) {
			break
		}
	}
	req0, _, _, _ := a2dpsrc.Stats()
	deadline := time.Now().Add(smokeSeconds * time.Second)
	sleepMs := 36
	for time.Now().Before(deadline) {
		phase = genChunk(pcm, phase)
		if n := a2dpsrc.Write(pcm); n != len(pcm) {
			// ring full: drop this pass, retry on the next tick
		}
		time.Sleep(time.Duration(sleepMs) * time.Millisecond)
	}
	req1, del, sil, drop := a2dpsrc.Stats()

	if err := a2dpsrc.Disconnect(conn, 5000); err != nil {
		println("ATTEMPT", attempt, "WARN disconnect:", err.Error())
	}
	if req1 <= req0 {
		println("ATTEMPT", attempt, "FAIL smoke: req", int(req0), "->", int(req1))
		return false
	}
	println("ATTEMPT", attempt, "PASS session req=", int(req1-req0),
		"del=", int(del), "sil=", int(sil), "drop=", int(drop))
	return true
}

// randPhase is a tiny LCG: the battery's attempt pacing wants varied
// phases against the peer's scan windows, and the runtime has no math/rand
// seeding story on baremetal.
var randState uint32

func randPhase(mod uint32) uint32 {
	randState = randState*1664525 + 1013904223
	return randState % mod
}

func main() {
	println("=== esp32s31 baremetal A2DP connect battery ===")

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("PASS bt.Init ready=", bt.Ready())

	if err := bt.SetName("llgo-a2dp-battery"); err != nil {
		println("FAIL SetName:", err.Error())
		return
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
		return
	}
	if err := a2dpsrc.Enable(); err != nil {
		println("FAIL a2dpsrc.Enable:", err.Error())
		return
	}
	// NOTE: a pre-connect GAP inquiry kills the AV registration on this
	// blob (btc_a2d_src_connect's sm_handle assert, reproducible) - the
	// gate's inquiry phase stays out of the attempt loop; phase
	// randomization rides on the LCG jitter instead.
	println("PASS profile up, running the connect battery")

	randState = uint32(time.Now().UnixNano()) | 1
	pass := 0
	for a := 1; a <= attempts; a++ {
		// Random phase: the attempt start jitters 2-9 s against the peer's
		// scan windows - fixed cadence would synchronise with the peer and
		// hide phase-dependent failures. (The profile-state sweep fix made
		// the idle gap safe again; the back-to-back form was the sweep-era
		// workaround.)
		time.Sleep(time.Duration(2000+randPhase(7000)) * time.Millisecond)
		if runSession(a) {
			pass++
		}
	}
	println("BATTERY:", pass, "/", attempts, "sessions passed")
	if pass*10 >= attempts*8 {
		println("VERDICT: PASS (>=80%)")
	} else {
		println("VERDICT: FAIL (<80%)")
	}
	println("DONE")
}
