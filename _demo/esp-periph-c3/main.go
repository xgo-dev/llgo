// esp-periph-c3 is the ESP32-C3 peripheral smoke test for the register-level
// pkg/esp backends (no ESP-IDF, no FreeRTOS, no C glue): UART loopback, SPI
// loopback, LEDC, RMT loopback, I2S channel setup and ADC oneshot.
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
	d, derr := ledc.Duty(ledc.Channel0)
	println("ledc duty read:", d, derr == nil)
	println("ledc stop ok:", ledc.Stop(ledc.Channel0, false) == nil)
	println("ledc ch6 refused:", ledc.ConfigureChannel(ledc.Channel6, 9, ledc.Timer0) != nil)

	// RMT: TX0 and RX0 on the same pad, the input matrix reads the pad the
	// output matrix drives. The C3 has two TX and two RX channels, so TX2 is
	// refused.
	println("rmt tx ok:", rmt.ConfigureTX(rmt.TX0, 5) == nil)
	println("rmt rx ok:", rmt.ConfigureRX(rmt.RX0, 5) == nil)
	if e := rmt.Send(rmt.TX0, []rmt.Symbol{{Dur0: 10, Level0: true, Dur1: 10, Level1: false}}); e != nil {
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
