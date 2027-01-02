// Mic -> simple RMS VAD -> Opus encode -> Opus decode -> speaker playback
// on the ESP32-S31 Function-CoreBoard-1.
//
// The capture path uses the board's ES8311 analog microphone at 16 kHz
// mono, 20 ms frames (320 samples). The analog microphone bias/ADC needs
// about a second to settle after RX starts. If no speech is detected
// within the listen window, a synthetic 440 Hz tone is used so the
// encode/decode/playback half of the loop can still be verified.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/bmperf"
	"github.com/xgo-dev/llgo/pkg/esp/es8311"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/i2s"
	"github.com/xgo-dev/llgo/pkg/esp/opus"
)

const (
	rate          = 16000
	frameSamples  = 320 // 20 ms at 16 kHz
	frameBytes    = frameSamples * 2
	maxListen     = 300 // 6 s listen window
	maxRecord     = 100 // 2 s maximum recorded utterance
	silenceFrames = 15  // 300 ms of silence ends an utterance
	vadThreshold  = 80  // RMS threshold; raw mic noise floor is ~10
	mclkHz        = 4096000
	i2cSDA        = i2c.Pin(51)
	i2cSCL        = i2c.Pin(50)
	i2sMCLK       = i2s.Pin(52)
	i2sBCLK       = i2s.Pin(53)
	i2sWS         = i2s.Pin(55)
	i2sDOUT       = i2s.Pin(56)
	i2sDIN        = i2s.Pin(54)
	paGPIO        = gpio.Pin(57)
)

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
	println("audio-loop: start")
	defer println("audio-loop: DONE")
	if err := run(); err != nil {
		println("audio-loop: failed:", err.Error())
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
	println("audio-loop: codec init ok")

	if err := paGPIO.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		return err
	}
	if err := paGPIO.SetLevel(false); err != nil {
		return err
	}

	pcm, source, capRms, capPeak, err := capture()
	if err != nil {
		return err
	}
	println("audio-loop: capture source=", source, "frames=", len(pcm)/frameSamples,
		"rms=", capRms, "peak=", capPeak)

	packetCount, packetBytes, decoded, err := codecRoundTrip(pcm)
	if err != nil {
		return err
	}
	println("audio-loop: opus packets=", packetCount, "bytes=", packetBytes,
		"decoded_samples=", len(decoded), "duration_ms=", len(decoded)*1000/rate)

	if err := playback(decoded); err != nil {
		return err
	}
	return nil
}

func capture() (pcm []int16, source string, rms, peak int32, err error) {
	buf := make([]byte, frameBytes)
	frame := make([]int16, frameSamples)
	pcm = make([]int16, 0, maxRecord*frameSamples)
	rx, err := i2s.NewChannelRole(false, i2s.RoleMaster)
	if err != nil {
		return nil, "", 0, 0, err
	}
	if err := rx.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: -1, DIN: i2sDIN,
		Bits: i2s.Bits16, Stereo: false, SampleRate: rate,
	}); err != nil {
		rx.Close()
		return nil, "", 0, 0, err
	}
	if err := rx.Enable(); err != nil {
		rx.Close()
		return nil, "", 0, 0, err
	}
	// The ES8311 analog microphone bias/ADC needs ~1 s to settle.
	bmperf.SpinCycles(1000 * 320000)
	triggered := false
	silent := 0
	var maxRms, maxPeak int32
	for i := 0; i < maxListen; i++ {
		got, e := readFull(rx, buf)
		if e != nil {
			_ = rx.Disable()
			rx.Close()
			return nil, "", 0, 0, e
		}
		for j := 0; j < frameSamples && 2*j+1 < got; j++ {
			frame[j] = int16(uint16(buf[2*j]) | uint16(buf[2*j+1])<<8)
		}
		frms, fpeak := stats(frame)
		if !triggered {
			if frms >= vadThreshold {
				triggered = true
				println("audio-loop: speech trigger at frame=", i, "rms=", frms, "peak=", fpeak)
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
	if err := rx.Disable(); err != nil {
		rx.Close()
		return nil, "", 0, 0, err
	}
	if err := rx.Close(); err != nil {
		return nil, "", 0, 0, err
	}
	if !triggered {
		// No speech: synthesize a 1 s 440 Hz tone so the Opus and
		// playback path still runs end to end.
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

func codecRoundTrip(pcm []int16) (packetCount, packetBytes int, decoded []int16, err error) {
	nFrames := len(pcm) / frameSamples
	packetData := make([]byte, 0, nFrames*256)
	packetLen := make([]int, 0, nFrames)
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
	for off := 0; off+frameSamples <= len(pcm); off += frameSamples {
		pkt, err := enc.Encode(pcm[off : off+frameSamples])
		if err != nil {
			return 0, 0, nil, err
		}
		packetData = append(packetData, pkt...)
		packetLen = append(packetLen, len(pkt))
	}
	dec, err := opus.NewDecoder(rate, 1)
	if err != nil {
		return 0, 0, nil, err
	}
	defer dec.Close()
	off := 0
	for _, l := range packetLen {
		n, err := dec.Decode(packetData[off:off+l], out)
		if err != nil {
			return 0, 0, nil, err
		}
		off += l
		decoded = append(decoded, out[:n]...)
	}
	return len(packetLen), len(packetData), decoded, nil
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

func bytesToSamples(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(uint16(b[2*i]) | uint16(b[2*i+1])<<8)
	}
	return out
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
