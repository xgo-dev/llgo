// Baremetal ESP32-S31 A2DP source: stream a synthetic test tone OUT to a
// Bluetooth speaker or headset (the small-Xiaozhi shape: dialog audio sent
// to an external speaker). The audio is generated on the fly - a 440 Hz
// sine, stereo S16 at the negotiated SBC rate - so the demo needs no audio
// file and no I2S input; the link (SBC encode, AVDTP, radio) is the real
// thing.
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
//
// The peer address below must be edited to the target sink's BD address
// (MSB first - `bluetoothctl info` on the sink, or the phone's BT menu).
package main

import (
	"math"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsrc"
)

// peerMAC is the sink's BD address, MSB first (the bt package's storage
// order). EDIT ME: the demo connects to exactly this device. The bench
// peer is the pi4's hci0 (BlueZ + pulseaudio A2DP sink).
var peerMAC = [6]uint8{0xDC, 0xA6, 0x32, 0x39, 0xEB, 0x43}

const (
	sampleRate = 44100 // SetConfig's rate; the sine generator matches it
	toneFreq   = 440.0
	amplitude  = 8000 // ~25% full scale: audible, far from clipping

	// chunkFrames is one producer chunk in stereo S16 samples (50 ms at
	// 44.1 kHz): small enough that Write's non-blocking returns pace the
	// loop finely, big enough that the per-call overhead is noise.
	chunkFrames   = sampleRate / 20
	streamSeconds = 30
)

// genChunk fills one stereo chunk with the tone at the current phase and
// returns the advanced phase (so consecutive chunks are continuous).
// The sine comes from a table built once at boot: the f-flash core has
// single-precision F but no D, so a float64 math.Sin loop is software-
// emulated and costs ~40 ms per chunk - the producer fell to ~1/3
// real-time and the stream ran with silence gaps. Table lookups are
// hardware-FPU moves and cost microseconds per chunk.
var sinTable [1024]float32

func init() {
	for i := range sinTable {
		sinTable[i] = float32(amplitude * math.Sin(2 * math.Pi * float64(i) / float64(len(sinTable))))
	}
}

func genChunk(pcm []byte, phase float32) float32 {
	const tableSpan = float32(2 * math.Pi * toneFreq / sampleRate)
	// phase accumulates in radians; the table covers [0, 2*pi).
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

func main() {
	println("=== esp32s31 baremetal A2DP source (pkg/esp/bt/a2dpsrc) ===")
	println("peer will be: aa:bb:cc:dd:ee:ff - edit peerMAC in main.go")

	a0, t0 := a2dpsrc.ArenaStats()
	println("arena pre-Init: ", int(a0), "/", int(t0))
	if err := bt.Init(); err != nil {
		a1, t1 := a2dpsrc.ArenaStats()
		println("FAIL bt.Init:", err.Error(), "arena at fail:", int(a1), "/", int(t1))
		return
	}
	a1, t1 := a2dpsrc.ArenaStats()
	println("arena post-Init:", int(a1), "/", int(t1))
	if err := bt.SetName("llgo-a2dp-src"); err != nil {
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
	println("PASS profile up, connecting")

	// Watch the profile's async events (sink caps, volume, link loss)
	// while the main flow drives the connection forward.
	events := bt.Subscribe()

	conn, err := a2dpsrc.Connect(peerMAC, 15000)
	if err != nil {
		println("FAIL Connect:", err.Error())
		return
	}
	println("PASS connected, handle", int(conn))

	if err := a2dpsrc.SetConfig(conn, sampleRate, 2); err != nil {
		println("FAIL SetConfig:", err.Error())
		return
	}
	println("PASS config set:", sampleRate, "Hz stereo")

	if err := a2dpsrc.MediaStart(conn, 5000); err != nil {
		println("FAIL MediaStart:", err.Error())
		return
	}
	println("PASS media started, streaming", streamSeconds, "s of tone")

	// The producer: one chunk per 50 ms of wall clock, matching the air
	// side's consumption rate. A full ring (a stalled stack) drops the
	// chunk and shows up in Stats.pushDrop, never in the stream timing.
	pcm := make([]byte, chunkFrames*4)
	phase := float32(0.0)
	// Pre-fill the ring (about 180 ms of audio) so the media task starts
	// against a full buffer: the 50 ms producer cadence then rides the
	// buffer's slack instead of racing it, and the stream carries no
	// silence gaps.
	for {
		phase = genChunk(pcm, phase)
		if n := a2dpsrc.Write(pcm); n != len(pcm) {
			break
		}
	}
	deadline := time.Now().Add(streamSeconds * time.Second)
	sleepMs := 36
	silPrev, dropPrev := uint32(0), uint32(0)
	lastLog := time.Now()
	chunks := 0
	retries := 0
	for time.Now().Before(deadline) {
		phase = genChunk(pcm, phase)
		if n := a2dpsrc.Write(pcm); n != len(pcm) {
			retries++ // ring full: drop this pass, try again in 50 ms
		} else {
			chunks++
		}
		if time.Since(lastLog) >= 5*time.Second {
			req, del, sil, drop := a2dpsrc.Stats()
			aused, atot := a2dpsrc.ArenaStats()
			println("stats: req=", int(req), "del=", int(del),
				"sil=", int(sil), "pushDrop=", int(drop),
				"chunks=", chunks, "retries=", retries,
				"arena=", int(aused), "/", int(atot))
			lastLog = time.Now()
		}
		// The baremetal sleeper overshoots long parks by ~20 ms (measured:
		// sleep(50ms) returns at ~71 ms while sleep(1ms) is exact); 36 ms
		// lands the loop on the 50 ms real-time cadence.
		// Adaptive pacing: the baremetal sleeper overshoots long parks by
		// a fudge factor that drifts with system state, so a fixed sleep
		// either starves the encoder (silence gaps) or overruns the ring
		// (dropped chunks). Nudge the sleep from the ring's own verdicts:
		// silence growth means feed faster, drop growth means feed slower.
		_, _, silNow, dropNow := a2dpsrc.Stats()
		switch {
		case silNow > silPrev:
			sleepMs -= 2
		case dropNow > dropPrev:
			sleepMs += 2
		}
		silPrev, dropPrev = silNow, dropNow
		if sleepMs < 20 {
			sleepMs = 20
		}
		if sleepMs > 60 {
			sleepMs = 60
		}
		time.Sleep(time.Duration(sleepMs) * time.Millisecond)
	}
	req, del, sil, drop := a2dpsrc.Stats()
	aused, atot := a2dpsrc.ArenaStats()
	println("stream done: req=", int(req), "del=", int(del),
		"sil=", int(sil), "pushDrop=", int(drop),
		"arena=", int(aused), "/", int(atot))

	// Volume round trip: the confirmed value comes back as an EvVolume
	// event; drain what arrived within a second.
	if err := a2dpsrc.SetVolume(100); err != nil {
		println("volume set refused:", err.Error())
	}

	// Drain the event subscription for anything the session produced
	// (sink caps, volume confirmation, disconnects) and summarize.
	for i := 0; i < 10; i++ {
		ev, err := events.Next(200)
		if err != nil {
			break
		}
		logEvent(ev)
	}

	if err := a2dpsrc.MediaSuspend(conn, 5000); err != nil {
		println("FAIL MediaSuspend:", err.Error())
	}
	if err := a2dpsrc.Disconnect(conn, 5000); err != nil {
		println("FAIL Disconnect:", err.Error())
	}
	if err := a2dpsrc.Disable(); err != nil {
		println("FAIL Disable:", err.Error())
	}
	if err := bt.Deinit(); err != nil {
		println("FAIL bt.Deinit:", err.Error())
	}
	println("=== A2DP source session complete ===")
}

// logEvent renders one mailbox record for the bench log.
func logEvent(ev bt.Event) {
	kind := bt.EventKind(ev.Kind)
	switch kind {
	case a2dpsrc.EvSinkCaps:
		println("event: sink caps rate=", int(ev.Aux),
			"ch=", int(ev.Status>>16),
			"bitpool=", int(ev.Status&0xFF), "-", int((ev.Status>>8)&0xFF))
	case a2dpsrc.EvVolume:
		println("event: volume confirmed", int(ev.Aux))
	case a2dpsrc.EvAvrcConn:
		println("event: avrc", ev.Aux)
	case a2dpsrc.EvConnected:
		println("event: connected", ev.AddrString(), "hdl=", int(ev.Handle))
	case a2dpsrc.EvDisconnected:
		println("event: disconnected reason=", int(ev.Status))
	case a2dpsrc.EvProfState:
		println("event: prof state", int(ev.Status))
	default:
		println("event: kind", int(ev.Kind), "status", int(ev.Status))
	}
}
