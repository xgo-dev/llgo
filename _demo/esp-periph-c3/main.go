// esp-periph-c3 is the ESP32-C3 peripheral smoke test for the register-level
// pkg/esp backends (no ESP-IDF, no FreeRTOS, no C glue): UART loopback, SPI
// loopback, LEDC, RMT loopback, I2S channel setup + full-duplex DMA loopback
// (exercising the AHB-GDMA ring) and ADC oneshot.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/adc"
	"github.com/xgo-dev/llgo/pkg/esp/i2s"
	"github.com/xgo-dev/llgo/pkg/esp/ledc"
	"github.com/xgo-dev/llgo/pkg/esp/rmt"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
)

func main() {
	println("c3 start")

	// UART0 is the console and is refused; UART1 loops TX into RX on the same
	// pad.
	println("uart0 refused:", uart.Init(uart.UART0, -1, -1, 115200) != nil)
	println("uart1 init ok:", uart.Init(uart.UART1, 4, 4, 115200) == nil)
	n, werr := uart.Write(uart.UART1, []byte("loop"))
	println("uart write:", n, werr == nil)
	_ = uart.FlushOutput(uart.UART1, 50)
	buf := make([]byte, 8)
	got, rerr := uart.Read(uart.UART1, buf, 50)
	println("uart read:", got, rerr == nil)
	if got > 0 {
		println("uart data:", string(buf[:got]))
	}
	println("uart1 deinit ok:", uart.Deinit(uart.UART1) == nil)

	// SPI2 loopback: MOSI and MISO on the same pad.
	println("spi init ok:", spi.Init(6, 6, 7, spi.NoCS, spi.Freq10MHz) == nil)
	tx := []byte{0x55, 0xAA}
	rx := make([]byte, 2)
	_, xerr := spi.Transfer(tx, rx)
	println("spi xfer ok:", xerr == nil, "rx0:", rx[0], "rx1:", rx[1])
	k, kerr := spi.ActualFreqKHz()
	println("spi actual kHz:", k, kerr == nil)
	println("spi deinit ok:", spi.Deinit() == nil)

	// LEDC: timer 0 + channel 0 on GPIO8; channel 6 does not exist on the C3.
	println("ledc timer ok:", ledc.ConfigureTimer(ledc.Timer0, ledc.TimerConfig{FreqHz: 1000, Resolution: 10}) == nil)
	println("ledc channel ok:", ledc.ConfigureChannel(ledc.Channel0, 8, ledc.Timer0) == nil)
	println("ledc duty ok:", ledc.SetDuty(ledc.Channel0, 512) == nil)
	// The active duty register (DUTY_R) follows the duty register at the
	// next timer tick (1 ms at 1 kHz), so poll briefly before reading it
	// back; the emulator model answers immediately.
	var d uint32
	var derr error
	for i := 0; i < 20000; i++ {
		d, derr = ledc.Duty(ledc.Channel0)
	}
	println("ledc duty read:", d, derr == nil)
	println("ledc stop ok:", ledc.Stop(ledc.Channel0, false) == nil)
	println("ledc ch6 refused:", ledc.ConfigureChannel(ledc.Channel6, 9, ledc.Timer0) != nil)

	// RMT: TX0 and RX0 on the same pad, the input matrix reads the pad the
	// output matrix drives. The C3 has two TX and two RX channels, so TX2 is
	// refused.
	println("rmt tx ok:", rmt.ConfigureTX(rmt.TX0, 5) == nil)
	println("rmt rx ok:", rmt.ConfigureRX(rmt.RX0, 5) == nil)
	sym := rmt.Symbol{Dur0: 10, Level0: true, Dur1: 10, Level1: false}
	if e := rmt.Send(rmt.TX0, []rmt.Symbol{sym, sym}); e != nil {
		println("rmt send err:", e.Error())
	} else {
		println("rmt send ok")
	}
	rbuf := make([]rmt.Symbol, 8)
	rn, re := rmt.Receive(rmt.RX0, rbuf, 100)
	println("rmt recv:", rn, re == nil)
	if re != nil {
		println("rmt recv err:", re.Error())
	}
	if rn > 0 {
		println("rmt recv sym0:", rbuf[0].Dur0, rbuf[0].Level0, rbuf[0].Dur1, rbuf[0].Level1)
	}
	if rn > 1 {
		println("rmt recv sym1:", rbuf[1].Dur0, rbuf[1].Level0, rbuf[1].Dur1, rbuf[1].Level1)
	}
	println("rmt tx2 refused:", rmt.ConfigureTX(rmt.TX2, 5) != nil)

	// I2S: one controller on the C3; configure a TX channel (no codec attached).
	ch, cerr := i2s.NewChannel(true)
	println("i2s new ok:", cerr == nil)
	if cerr == nil {
		println("i2s cfg ok:", ch.ConfigureStd(i2s.StdConfig{
			MCLK: -1, BCLK: 10, WS: 11, DOUT: 12, DIN: -1,
			Bits: i2s.Bits16, Stereo: true, SampleRate: 16000,
		}) == nil)
		println("i2s enable ok:", ch.Enable() == nil)
		println("i2s disable ok:", ch.Disable() == nil)
		println("i2s close ok:", ch.Close() == nil)
	}

	// I2S full-duplex loopback: TX and RX share the single controller's
	// BCLK/WS, and DOUT is routed to the pad DIN reads (GPIO12), so the RX
	// DMA captures what TX sends (also exercises the AHB-GDMA path).
	itx, terr := i2s.NewChannel(true)
	irx, rerr := i2s.NewChannel(false)
	println("i2s duplex new ok:", terr == nil, rerr == nil)
	if terr == nil && rerr == nil {
		tc := i2s.StdConfig{MCLK: -1, BCLK: 10, WS: 11, DOUT: 12, DIN: -1,
			Bits: i2s.Bits16, Stereo: true, SampleRate: 16000}
		rc := i2s.StdConfig{MCLK: -1, BCLK: 10, WS: 11, DOUT: -1, DIN: 12,
			Bits: i2s.Bits16, Stereo: true, SampleRate: 16000}
		terr = itx.ConfigureStd(tc)
		rerr = irx.ConfigureStd(rc)
		println("i2s duplex cfg ok:", terr == nil, rerr == nil)
		if terr == nil && rerr == nil {
			println("i2s duplex enable ok:", itx.Enable() == nil, irx.Enable() == nil)
			pat := make([]byte, 256)
			for i := range pat {
				pat[i] = byte(i*7 + 3)
			}
			wn, werr := itx.Write(pat)
			println("i2s duplex write:", wn, werr == nil)
			rb := make([]byte, 512)
			rn, rerr2 := irx.Read(rb)
			println("i2s duplex read:", rn, rerr2 == nil)
			// The serializer/deserializer pipeline delays the loopback by a
			// few frames; look for the pattern anywhere in the readback.
			hit := -1
			for off := 0; off+16 <= rn; off++ {
				ok := true
				for k := 0; k < 16; k++ {
					if rb[off+k] != pat[k] {
						ok = false
						break
					}
				}
				if ok {
					hit = off
					break
				}
			}
			println("i2s duplex match:", hit >= 0, "offset:", hit)
			println("i2s duplex disable ok:", itx.Disable() == nil, irx.Disable() == nil)
			println("i2s duplex close ok:", itx.Close() == nil, irx.Close() == nil)
		}
	}

	// ADC: ADC1 channel 0 is GPIO0.
	println("adc init ok:", adc.Init(adc.Unit1, adc.DefaultOpts()) == nil)
	println("adc cfg ok:", adc.Config(0, adc.Atten11dB) == nil)
	raw, aerr := adc.Read(0)
	println("adc raw:", raw, aerr == nil)
	mv, merr := adc.ReadMillivolts(0)
	println("adc mv:", mv, merr == nil)
	ver, verr := adc.CaliEfuseVersion()
	println("adc efuse ver:", ver, verr == nil)
	println("adc deinit ok:", adc.Deinit(adc.Unit1) == nil)

	println("c3 done")
}
