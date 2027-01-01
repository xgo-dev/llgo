// Board bring-up probe for the ES8311 codec + I2S audio path on the
// ESP32-S31 Function-CoreBoard-1.
//
// It initializes the ES8311 over I2C (SDA 51 / SCL 50), records a short
// mono 16 kHz microphone block through I2S RX, prints its RMS/peak/DC, then
// plays a 440 Hz stereo tone through I2S TX with the NS4150B amplifier
// enabled (GPIO 57). The two directions are enabled one at a time because
// the board's full-duplex pair shares the MCLK/BCLK/WS pins and the ES8311
// is configured as a slave.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/bmperf"
	"github.com/xgo-dev/llgo/pkg/esp/es8311"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/i2s"
)

const (
	rate     = 16000
	frameN   = 512 // 32 ms at 16 kHz
	rxFrames = 4
	txFrames = 16 // 512 ms tone
	mclkHz   = 4096000
	i2cSDA   = i2c.Pin(51)
	i2cSCL   = i2c.Pin(50)
	i2sMCLK  = i2s.Pin(52)
	i2sBCLK  = i2s.Pin(53)
	i2sWS    = i2s.Pin(55)
	i2sDOUT  = i2s.Pin(56)
	i2sDIN   = i2s.Pin(54)
	paGPIO   = gpio.Pin(57) // NS4150B amp enable, high = on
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
	println("audio: start")
	defer println("audio: DONE")
	if err := run(); err != nil {
		println("audio: failed:", err.Error())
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
	if _, err := codec.Probe(); err != nil {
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
	println("audio: codec init ok")

	if err := paGPIO.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		return err
	}
	if err := paGPIO.SetLevel(false); err != nil {
		return err
	}

	tx, err := i2s.NewChannelRole(true, i2s.RoleMaster)
	if err != nil {
		return err
	}
	defer tx.Close()
	if err := tx.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: i2sDOUT, DIN: -1,
		Bits: i2s.Bits16, Stereo: true, SampleRate: rate,
	}); err != nil {
		return err
	}
	rx, err := i2s.NewChannelRole(false, i2s.RoleMaster)
	if err != nil {
		return err
	}
	defer rx.Close()
	if err := rx.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: -1, DIN: i2sDIN,
		Bits: i2s.Bits16, Stereo: false, SampleRate: rate,
	}); err != nil {
		return err
	}

	// Capture: RX owns the clock pins while TX is disabled.
	if err := rx.Enable(); err != nil {
		return err
	}
	// The ES8311 analog microphone bias/ADC needs ~1 s to settle; a shorter
	// wait reads digital silence (peak 1) instead of the ~40-LSB noise floor.
	bmperf.SpinCycles(1000 * 320000) // ~1 s at S31's 320 MHz cycle counter
	rbuf := make([]byte, 4096)
	got := 0
	for got < len(rbuf) {
		n, err := rx.Read(rbuf[got:])
		if err != nil {
			println("audio: rx read n=", n, "err=", err.Error())
			break
		}
		if n <= 0 {
			break
		}
		got += n
	}
	rms, peak, dc := stats(rbuf[:got])
	println("audio: rx bytes=", got, "rms=", rms, "peak=", peak, "dc=", dc)
	if err := rx.Disable(); err != nil {
		return err
	}

	// Playback: TX owns the clock pins while RX is disabled.
	if err := tx.Enable(); err != nil {
		return err
	}
	if err := paGPIO.SetLevel(true); err != nil {
		return err
	}
	// Let the codec/DAC settle before the first frame.
	bmperf.SpinCycles(20 * 320000) // ~20 ms at S31's 320 MHz cycle counter
	stereo := make([]byte, frameN*4)
	var phase uint32
	const step = uint32(440 * 64 * 65536 / rate)
	written := 0
	for f := 0; f < txFrames; f++ {
		for i := 0; i < frameN; i++ {
			v := toneTab[(phase>>16)&63]
			phase += step
			b := i * 4
			stereo[b] = byte(v)
			stereo[b+1] = byte(v >> 8)
			stereo[b+2] = byte(v)
			stereo[b+3] = byte(v >> 8)
		}
		for off := 0; off < len(stereo); {
			n, err := tx.Write(stereo[off:])
			if err != nil {
				println("audio: tx write n=", n, "err=", err.Error())
				break
			}
			off += n
			written += n
		}
	}
	if err := tx.Disable(); err != nil {
		return err
	}
	if err := paGPIO.SetLevel(false); err != nil {
		return err
	}
	println("audio: tx bytes=", written, "frames=", txFrames)
	return nil
}

func stats(b []byte) (rms, peak, dc int32) {
	n := len(b) / 2
	if n == 0 {
		return 0, 0, 0
	}
	var sum, sumsq int64
	var pk int32
	for i := 0; i < n; i++ {
		v := int32(int16(uint16(b[2*i]) | uint16(b[2*i+1])<<8))
		sum += int64(v)
		sumsq += int64(v) * int64(v)
		a := v
		if a < 0 {
			a = -a
		}
		if a > pk {
			pk = a
		}
	}
	// Integer RMS avoids dragging float formatting into the probe.
	rms = int32(isqrt(uint64(sumsq / int64(n))))
	dc = int32(sum / int64(n))
	return rms, pk, dc
}

// isqrt returns floor(sqrt(x)) without importing math.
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
