// Wake word -> record -> Opus round trip -> speaker playback loop on the
// ESP32-S31 Function-CoreBoard-1.
//
// The analog microphone (ES8311, 16 kHz mono) is fed to the ESP-SR WakeNet
// engine in 512-sample chunks. When the wake word is detected, the demo
// records the following utterance with a simple RMS VAD (300 ms silence or
// 2 s maximum), encodes it with Opus, decodes it back, and plays it through
// the speaker. Then it re-arms and listens again.
//
// For unattended runs, a synthetic 440 Hz tone is used when no speech is
// detected during the record window, and the embedded "你好小智" utterance is
// fed to WakeNet when the microphone does not hear a wake word within the
// listen window.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/wakenet/wakewordpcm"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/bmperf"
	"github.com/xgo-dev/llgo/pkg/esp/es8311"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/i2s"
	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/opus"
	"github.com/xgo-dev/llgo/pkg/esp/tls"
	"github.com/xgo-dev/llgo/pkg/esp/wakenet"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
	"github.com/xgo-dev/llgo/pkg/esp/ws"
)

const (
	rate          = 16000
	frameSamples  = 320 // 20 ms at 16 kHz
	frameBytes    = frameSamples * 2
	micListen     = 125 // 4 s of 32 ms chunks
	waitFrames    = 100 // 2 s wait for speech after the wake word
	maxRecord     = 100 // 2 s maximum recorded utterance
	silenceFrames = 15  // 300 ms of silence ends an utterance
	vadThreshold  = 80  // RMS threshold; raw mic noise floor is ~10
	maxCycles     = 2
	mclkHz        = 4096000
	i2cSDA        = i2c.Pin(51)
	i2cSCL        = i2c.Pin(50)
	i2sMCLK       = i2s.Pin(52)
	i2sBCLK       = i2s.Pin(53)
	i2sWS         = i2s.Pin(55)
	i2sDOUT       = i2s.Pin(56)
	i2sDIN        = i2s.Pin(54)
	paGPIO        = gpio.Pin(57)
	peer          = "192.168.1.101"
	wsPort        = 18082
	tlsPort       = 19443
)

var voiceWS *ws.WSConn

var toneTab = [64]int16{
	0, 784, 1561, 2322, 3061, 3771, 4445, 5075,
	5657, 6184, 6652, 7055, 7391, 7656, 7846, 7961,
	8000, 7961, 7846, 7656, 7391, 7055, 6652, 6184,
	5657, 5075, 4445, 3771, 3061, 2322, 1561, 784,
	0, -784, -1561, -2322, -3061, -3771, -4445, -5075,
	-5657, -6184, -6652, -7055, -7391, -7656, -7846, -7961,
	-8000, -7961, -7846, -7656, -7391, -7055, -6652, -6184,
	-5657, -5075, -4445, -3771, -3061, -2322, -1561, -784,
}

func main() {
	println("voice-loop: start")
	defer println("voice-loop: DONE")
	if err := run(); err != nil {
		println("voice-loop: failed:", err.Error())
	}
}

func run() error {
	bus, err := i2c.NewBus(i2cSDA, i2cSCL)
	if err != nil {
		return err
	}
	defer bus.Close()
	dev, err := bus.Device(es8311.Addr, 100000)
	if err != nil {
		return err
	}
	defer dev.Close()
	codec, err := es8311.New(dev)
	if err != nil {
		return err
	}
	if err := codec.Init(es8311.Config{SampleRate: rate, MCLKHz: mclkHz}); err != nil {
		return err
	}
	if err := codec.SetVolume(100); err != nil {
		return err
	}
	if err := codec.SetMicGain(es8311.MicGain24dB); err != nil {
		return err
	}
	println("voice-loop: codec init ok")

	if err := setupNetwork(); err != nil {
		return err
	}

	if err := paGPIO.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		return err
	}
	if err := paGPIO.SetLevel(false); err != nil {
		return err
	}

	if err := wakenet.Init(wakenet.Config{
		Model:          wakenet.ModelNihaoXiaozhi,
		ThresholdMilli: 500,
	}); err != nil {
		return err
	}
	defer wakenet.Close()
	println("voice-loop: wakenet init ok model=", wakenet.ModelName(),
		"chunk=", wakenet.ChunkSamples(), "rate=", wakenet.SampleRate())

	for cycle := 0; cycle < maxCycles; cycle++ {
		println("voice-loop: cycle", cycle, "armed")
		if err := voiceCycle(cycle); err != nil {
			return err
		}
	}
	return nil
}

func voiceCycle(cycle int) error {
	rx, err := i2s.NewChannelRole(false, i2s.RoleMaster)
	if err != nil {
		return err
	}
	if err := rx.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: -1, DIN: i2sDIN,
		Bits: i2s.Bits16, Stereo: false, SampleRate: rate,
	}); err != nil {
		rx.Close()
		return err
	}
	if err := rx.Enable(); err != nil {
		rx.Close()
		return err
	}
	// The ES8311 analog microphone bias/ADC needs ~1 s to settle.
	bmperf.SpinCycles(1000 * 320000)

	wakeSource, err := listenWake(rx)
	if err != nil {
		_ = rx.Disable()
		rx.Close()
		return err
	}
	println("voice-loop: cycle", cycle, "wake source=", wakeSource)

	pcm, recSource, rms, peak, err := recordAfterWake(rx)
	if err != nil {
		_ = rx.Disable()
		rx.Close()
		return err
	}
	if err := rx.Disable(); err != nil {
		rx.Close()
		return err
	}
	if err := rx.Close(); err != nil {
		return err
	}
	println("voice-loop: cycle", cycle, "record source=", recSource,
		"frames=", len(pcm)/frameSamples, "rms=", rms, "peak=", peak)

	packetCount, packetBytes, decoded, err := codecNetworkRoundTrip(pcm)
	if err != nil {
		return err
	}
	println("voice-loop: cycle", cycle, "opus packets=", packetCount,
		"bytes=", packetBytes, "decoded_samples=", len(decoded),
		"duration_ms=", len(decoded)*1000/rate)

	if err := playback(decoded); err != nil {
		return err
	}
	println("voice-loop: cycle", cycle, "played")
	return nil
}

func listenWake(rx *i2s.Channel) (string, error) {
	n := int(wakenet.ChunkSamples())
	if n <= 0 {
		n = 512
	}
	raw := make([]byte, n*2)
	pcm := make([]int16, n)
	for i := 0; i < micListen; i++ {
		got, err := readFull(rx, raw)
		if err != nil {
			return "", err
		}
		for j := 0; j < n && 2*j+1 < got; j++ {
			pcm[j] = int16(uint16(raw[2*j]) | uint16(raw[2*j+1])<<8)
		}
		for j := got / 2; j < n; j++ {
			pcm[j] = 0
		}
		st, err := wakenet.Detect(pcm)
		if err != nil {
			return "", err
		}
		if st == wakenet.StateDetected {
			println("voice-loop: DETECTED source=mic chunk=", i)
			return "mic", nil
		}
	}

	// No microphone wake word: replay the embedded utterance so the rest of
	// the pipeline can still be verified without someone speaking.
	total := len(wakewordpcm.Raw) / 2
	detected := false
	for off := 0; off < total; off += n {
		cnt := n
		if off+cnt > total {
			cnt = total - off
		}
		for i := 0; i < cnt; i++ {
			j := 2 * (off + i)
			pcm[i] = int16(uint16(wakewordpcm.Raw[j]) | uint16(wakewordpcm.Raw[j+1])<<8)
		}
		for i := cnt; i < n; i++ {
			pcm[i] = 0
		}
		st, err := wakenet.Detect(pcm)
		if err != nil {
			return "", err
		}
		if st == wakenet.StateDetected {
			println("voice-loop: DETECTED source=embedded chunk=", off/n)
			detected = true
			break
		}
	}
	if !detected {
		return "", errNoWake
	}
	return "embedded", nil
}

var errNoWake = &voiceError{"no wake word detected"}

type voiceError struct{ s string }

func (e *voiceError) Error() string { return e.s }

func recordAfterWake(rx *i2s.Channel) (pcm []int16, source string, rms, peak int32, err error) {
	raw := make([]byte, frameBytes)
	frame := make([]int16, frameSamples)
	pcm = make([]int16, 0, maxRecord*frameSamples)
	triggered := false
	silent := 0
	var maxRms, maxPeak int32
	for i := 0; i < waitFrames+maxRecord; i++ {
		got, e := readFull(rx, raw)
		if e != nil {
			return nil, "", 0, 0, e
		}
		for j := 0; j < frameSamples && 2*j+1 < got; j++ {
			frame[j] = int16(uint16(raw[2*j]) | uint16(raw[2*j+1])<<8)
		}
		frms, fpeak := stats(frame)
		if !triggered {
			if frms >= vadThreshold {
				triggered = true
				println("voice-loop: speech trigger at frame=", i, "rms=", frms, "peak=", fpeak)
			} else if i >= waitFrames {
				break
			} else {
				continue
			}
		}
		pcm = append(pcm, frame...)
		if frms > maxRms {
			maxRms = frms
		}
		if fpeak > maxPeak {
			maxPeak = fpeak
		}
		if frms < vadThreshold/2 {
			silent++
		} else {
			silent = 0
		}
		if len(pcm) >= maxRecord*frameSamples || silent >= silenceFrames {
			break
		}
	}
	if !triggered {
		tone := make([]int16, 50*frameSamples)
		var phase uint32
		const step = uint32(440 * 64 * 65536 / rate)
		for i := range tone {
			tone[i] = toneTab[(phase>>16)&63]
			phase += step
		}
		rms, peak = stats(tone)
		return tone, "synthetic-tone", rms, peak, nil
	}
	return pcm, "mic", maxRms, maxPeak, nil
}

func readFull(rx *i2s.Channel, buf []byte) (int, error) {
	got := 0
	for got < len(buf) {
		n, err := rx.Read(buf[got:])
		if err != nil {
			return got, err
		}
		if n <= 0 {
			break
		}
		got += n
	}
	return got, nil
}

func setupNetwork() error {
	println("voice-net: wifi start")
	if err := wifi.Setup(); err != nil {
		return err
	}
	if err := wifi.EventsRegister(); err != nil {
		return err
	}
	if err := wifi.SetModeSTA(); err != nil {
		return err
	}
	if err := wifi.Start(); err != nil {
		return err
	}
	var target wifi.ApInfo
	found := false
	for tries := 0; tries < 20 && !found; tries++ {
		if rc := wifi.ScanFill(); rc != 0 {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		aps, err := wifi.ScanFetch(16)
		if err == nil {
			for _, ap := range aps {
				if ap.SsidString() == wifiSSID {
					target, found = ap, true
					break
				}
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		return errNoNet("ssid not found")
	}
	for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
		_ = wifi.ScanFill()
		time.Sleep(100 * time.Millisecond)
	}
	wifi.LockBSSID(target.Bssid, int(target.Channel))
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		return err
	}
	wifi.SetSweepDwell(250)
	wifi.AuthTimerStretch(true)
	events := wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	defer events.Close()
	guard := wifi.NewDirectConnectGuard(target.Bssid, int(target.Channel))
	defer guard.Close()
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	if rc := guard.Arm(); rc != 0 {
		return errNoNet("direct connect failed")
	}
	for ip == 0 && time.Now().Before(deadline) {
		for {
			ev, err := events.Next(0)
			if err != nil {
				break
			}
			if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
				ip = ev.IP
				break
			}
			if ev.Kind == wifi.EvStaDisconnected {
				println("voice-net: wifi disconnected reason", int(ev.Aux))
			}
		}
		if ip != 0 {
			break
		}
		if rc, rearmed := guard.Poll(3000); rearmed {
			println("voice-net: wifi rearm rc", int(rc))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ip == 0 {
		return errNoNet("no ip")
	}
	println("voice-net: wifi GOT_IP", wifi.IPString(ip))

	// Verify the TLS path once before opening the WS transport.
	c, err := tls.Dial(peer+":19443", 20000, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return err
	}
	st := c.State()
	println("voice-net: TLS OK", st.Version, st.CipherSuite, "certs", len(st.PeerCerts))
	_ = c.SetDeadline(5000)
	_, _ = c.Write([]byte("GET / HTTP/1.0\r\nHost: " + peer + "\r\nConnection: close\r\n\r\n"))
	var tbuf [64]byte
	if n, err := c.Read(tbuf[:]); err == nil {
		println("voice-net: TLS READ", string(tbuf[:n]))
	}
	_ = c.Close()

	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), wsPort, 5000)
	if err != nil {
		return err
	}
	wc, err := ws.HandshakeURL(conn, peer+":18082", "/", 5000)
	if err != nil {
		_ = conn.Close()
		return err
	}
	voiceWS = wc
	println("voice-net: WS connected")
	return nil
}

type netError struct{ s string }

func (e *netError) Error() string { return e.s }
func errNoNet(s string) error     { return &netError{s: "voice-net: " + s} }

func codecNetworkRoundTrip(pcm []int16) (packetCount, packetBytes int, decoded []int16, err error) {
	if voiceWS == nil {
		return 0, 0, nil, errNoNet("websocket not connected")
	}
	nFrames := len(pcm) / frameSamples
	decoded = make([]int16, 0, nFrames*frameSamples)
	out := make([]int16, frameSamples)

	enc, err := opus.NewEncoder(rate, 1, opus.AppVoip)
	if err != nil {
		return 0, 0, nil, err
	}
	defer enc.Close()
	if err := enc.SetBitrate(24000); err != nil {
		return 0, 0, nil, err
	}
	if err := enc.SetComplexity(5); err != nil {
		return 0, 0, nil, err
	}
	dec, err := opus.NewDecoder(rate, 1)
	if err != nil {
		return 0, 0, nil, err
	}
	defer dec.Close()
	if err := voiceWS.SetDeadline(5000); err != nil {
		return 0, 0, nil, err
	}
	var echo [512]byte
	for off := 0; off+frameSamples <= len(pcm); off += frameSamples {
		pkt, err := enc.Encode(pcm[off : off+frameSamples])
		if err != nil {
			return 0, 0, nil, err
		}
		packetBytes += len(pkt)
		if _, err := voiceWS.WriteMessage(pkt, ws.OpBinary); err != nil {
			return 0, 0, nil, err
		}
		n, err := voiceWS.ReadMessage(echo[:])
		if err != nil {
			return 0, 0, nil, err
		}
		if n == 0 {
			return 0, 0, nil, errNoNet("empty ws echo")
		}
		samples, err := dec.Decode(echo[:n], out)
		if err != nil {
			return 0, 0, nil, err
		}
		decoded = append(decoded, out[:samples]...)
		packetCount++
	}
	return packetCount, packetBytes, decoded, nil
}

func playback(pcm []int16) error {
	stereo := make([]byte, frameSamples*4)
	tx, err := i2s.NewChannelRole(true, i2s.RoleMaster)
	if err != nil {
		return err
	}
	if err := tx.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: i2sDOUT, DIN: -1,
		Bits: i2s.Bits16, Stereo: true, SampleRate: rate,
	}); err != nil {
		tx.Close()
		return err
	}
	if err := tx.Enable(); err != nil {
		tx.Close()
		return err
	}
	if err := paGPIO.SetLevel(true); err != nil {
		return err
	}
	bmperf.SpinCycles(20 * 320000)
	for off := 0; off+frameSamples <= len(pcm); off += frameSamples {
		for i := 0; i < frameSamples; i++ {
			v := pcm[off+i]
			b := i * 4
			stereo[b] = byte(v)
			stereo[b+1] = byte(v >> 8)
			stereo[b+2] = byte(v)
			stereo[b+3] = byte(v >> 8)
		}
		for pos := 0; pos < len(stereo); {
			n, err := tx.Write(stereo[pos:])
			if err != nil {
				_ = paGPIO.SetLevel(false)
				_ = tx.Disable()
				return err
			}
			pos += n
		}
	}
	// Let the last queued frames drain through the DMA ring.
	bmperf.SpinCycles(300 * 320000)
	if err := paGPIO.SetLevel(false); err != nil {
		return err
	}
	if err := tx.Disable(); err != nil {
		tx.Close()
		return err
	}
	return tx.Close()
}

func stats(pcm []int16) (rms, peak int32) {
	if len(pcm) == 0 {
		return 0, 0
	}
	var sum int64
	var pk int32
	for _, s := range pcm {
		v := int32(s)
		sum += int64(v) * int64(v)
		a := v
		if a < 0 {
			a = -a
		}
		if a > pk {
			pk = a
		}
	}
	return int32(isqrt(uint64(sum / int64(len(pcm))))), pk
}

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
