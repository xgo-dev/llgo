// Baremetal ESP32-S31 WiFi + classic-BT coexistence probe (the small-xiaozhi
// shape): the BT stack runs an A2DP source streaming to a speaker while the
// WiFi STA stays associated and drives TCP/DNS traffic. Every stage prints
// the SRAM budget probes (blob arena level, Go heap, fiber pool pressure) so
// the coexistence budget lands as measured numbers, not estimates.
//
// Build:
//
//	llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
//
// WiFi credentials come from creds_local.go (gitignored); without them the
// demo runs the BT half only, which still exercises the full SRAM shape.
package main

import (
	"math"
	"net"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsrc"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

// peerMAC is the sink's BD address, MSB first (the bt package's storage
// order). EDIT ME: the demo connects to exactly this device (the bench peer
// is the pi4's hci0, BlueZ + pulseaudio A2DP sink).
var peerMAC = [6]uint8{0xDC, 0xA6, 0x32, 0x39, 0xEB, 0x43}

const (
	sampleRate = 44100
	toneFreq   = 440.0
	amplitude  = 8000

	chunkFrames = sampleRate / 20 // one 50 ms producer chunk
)

func genChunk(pcm []byte, phase float64) float64 {
	const step = 2 * math.Pi * toneFreq / sampleRate
	for f := 0; f < chunkFrames; f++ {
		v := int16(amplitude * math.Sin(phase))
		phase += step
		i := f * 4
		pcm[i] = byte(v)
		pcm[i+1] = byte(v >> 8)
		pcm[i+2] = byte(v)
		pcm[i+3] = byte(v >> 8)
	}
	return phase
}

func arenaLine(tag string) {
	u, t := a2dpsrc.ArenaStats()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	println(tag, "arena:", int(u), "/", int(t), " gcHeap:", int(m.HeapAlloc), "/", int(m.Sys))
}

func main() {
	println("=== esp32s31 WiFi+BT coex probe (xiaozhi shape) ===")
	arenaLine("stage0 boot:")

	// ---- BT first (it brings PSRAM and the coex module up; its bring-up
	// wants the modem domain uncontended, matching the bt-only demos). ----
	if err := bt.Init(); err != nil {
		arenaLine("FAIL bt.Init:")
		println("FAIL bt.Init:", err.Error())
		return
	}
	arenaLine("stage1 bt.Init:")
	if err := bt.SetName("llgo-coex-src"); err != nil {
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
	arenaLine("stage2 a2dpsrc.Enable:")

	// ---- WiFi up: associate + DHCP + one HTTP fetch so lwip's pools and
	// the WiFi blob allocations are all live before the media path starts.
	// ----
	wifiUp := false
	if wifiSSID != "" {
		if err := wifi.Setup(); err != nil {
			println("FAIL wifi.Setup:", err.Error())
			return
		}
		if err := wifi.EventsRegister(); err != nil {
			println("FAIL wifi.EventsRegister:", err.Error())
			return
		}
		if err := wifi.SetModeSTA(); err != nil {
			println("FAIL wifi.SetModeSTA:", err.Error())
			return
		}
		if err := wifi.Start(); err != nil {
			println("FAIL wifi.Start:", err.Error())
			return
		}
		if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
			println("FAIL wifi.SetSTA:", err.Error())
			return
		}
		if err := wifi.Connect(); err != nil {
			println("FAIL wifi.Connect:", err.Error())
			return
		}
		ip := waitIP()
		if ip == "" {
			println("FAIL no DHCP lease")
			return
		}
		println("PASS wifi associated, ip", ip)
		wifiUp = true
		arenaLine("stage3 wifi up:")
	} else {
		println("no creds_local.go - BT-only shape")
	}

	// ---- A2DP connect + stream (the BT peak class) while WiFi traffic
	// runs in the background. ----
	events := bt.Subscribe()
	conn, err := a2dpsrc.Connect(peerMAC, 15000)
	if err != nil {
		println("FAIL Connect:", err.Error())
		return
	}
	println("PASS a2dp connected, handle:", int(conn))
	if err := a2dpsrc.SetConfig(conn, sampleRate, 2); err != nil {
		println("FAIL SetConfig:", err.Error())
		return
	}
	if err := a2dpsrc.MediaStart(conn, 5000); err != nil {
		println("FAIL MediaStart:", err.Error())
		return
	}
	arenaLine("stage4 a2dp streaming:")

	// The WiFi worker: one HTTP fetch every two seconds while the A2DP
	// media task consumes the ring. The fetch failure (not the stream) is
	// the coexistence failure signal this probe watches. A running
	// wifi.Scan takes the STA off its channel, so a fetch that falls in
	// that window is expected to fail: it is counted separately and does
	// not mask the coexistence signal.
	type churnStats struct{ tries, fails, duringScan int }
	var scanning int32
	churnStop := make(chan bool)
	churnErrs := make(chan churnStats, 1)
	go func() {
		var st churnStats
		for {
			select {
			case <-churnStop:
				churnErrs <- st
				return
			default:
			}
			if wifiUp {
				st.tries++
				if !httpFetch() {
					if atomic.LoadInt32(&scanning) != 0 {
						st.duringScan++
					} else {
						st.fails++
					}
				}
			}
			time.Sleep(2 * time.Second)
		}
	}()

	// ---- coexistence probes: a classic-BT inquiry and a WiFi scan while
	// the A2DP stream and the WiFi churn loop stay live. Both workers carry
	// their own bounded waits, so the channel receives below always settle.
	type probeResult struct {
		n   int
		err error
	}
	gapRes := make(chan probeResult, 1)
	scanRes := make(chan probeResult, 1)
	go func() {
		sub := bt.Subscribe(bt.EvGapDiscResult, bt.EvGapDiscState)
		defer sub.Close()
		if err := bt.GapDiscovery(4, 8); err != nil {
			gapRes <- probeResult{0, err}
			return
		}
		n := 0
		for {
			// The inquiry window is 4 s and the closing state event can
			// trail it; a 15 s bound leaves room without hanging.
			ev, err := sub.Next(15000)
			if err != nil {
				gapRes <- probeResult{n, err}
				return
			}
			switch ev.Kind {
			case int32(bt.EvGapDiscResult):
				n++
			case int32(bt.EvGapDiscState):
				if ev.Aux == 0 {
					gapRes <- probeResult{n, nil}
					return
				}
			}
		}
	}()
	go func() {
		atomic.StoreInt32(&scanning, 1)
		aps, err := wifi.Scan(wifi.ScanOptions{Max: 16, TimeoutMs: 8000})
		atomic.StoreInt32(&scanning, 0)
		scanRes <- probeResult{len(aps), err}
	}()

	// The producer: one chunk per 50 ms, pre-filling the ring first so the
	// stream starts against full slack (the a2dpsrc demo's cadence).
	pcm := make([]byte, chunkFrames*4)
	phase := 0.0
	for {
		phase = genChunk(pcm, phase)
		if n := a2dpsrc.Write(pcm); n != len(pcm) {
			break
		}
	}
	for s := 0; s < 10; s++ {
		time.Sleep(1 * time.Second)
		phase = genChunk(pcm, phase)
		for i := 0; i < 4; i++ {
			a2dpsrc.Write(pcm)
			time.Sleep(12 * time.Millisecond)
		}
		if s == 4 {
			arenaLine("stage5 mid-stream:")
		}
	}
	close(churnStop)
	st := <-churnErrs
	arenaLine("stage6 done:")
	if st.fails == 0 {
		println("PASS wifi churn 0 fails during stream, tries:", st.tries)
	} else {
		println("NOTE wifi churn fails:", st.fails, "of", st.tries)
	}
	if st.duringScan > 0 {
		println("NOTE wifi churn fetches in the wifi.Scan off-channel window:", st.duringScan)
	}
	gr := <-gapRes
	if gr.err != nil {
		println("NOTE bt inquiry during stream err:", gr.err.Error(), "peers:", gr.n)
	} else {
		println("PASS bt inquiry during stream peers:", gr.n)
	}
	sr := <-scanRes
	if sr.err != nil {
		println("NOTE wifi scan during stream err:", sr.err.Error(), "aps:", sr.n)
	} else {
		println("PASS wifi scan during stream aps:", sr.n)
	}
	_ = events
	println("=== coex probe done ===")
}

func waitIP() string {
	sub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer sub.Close()
	for attempt := 0; attempt < 3; attempt++ {
		ev, err := sub.Next(15000)
		if err != nil {
			continue
		}
		if ev.Kind == wifi.EvGotIP {
			return formatIP(ev.IP)
		}
		_ = wifi.Connect()
	}
	return ""
}

func formatIP(ip uint32) string {
	return itoa(int(ip&0xff)) + "." + itoa(int((ip>>8)&0xff)) + "." +
		itoa(int((ip>>16)&0xff)) + "." + itoa(int((ip>>24)&0xff))
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [4]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// httpFetch drives the lwip stack through DNS + TCP connect + read + close,
// the xiaozhi WS-shape chatter in miniature.
func httpFetch() bool {
	conn, err := net.DialTimeout("tcp", churnAddr, 3*time.Second)
	if err != nil {
		return false
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte("GET / HTTP/1.0\r\nHost: probe\r\n\r\n")); err != nil {
		conn.Close()
		return false
	}
	buf := make([]byte, 256)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = conn.Read(buf)
	conn.Close()
	return true
}
