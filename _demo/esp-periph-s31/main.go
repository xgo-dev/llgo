// esp-periph-s31: LEDC PWM + PCNT pulse counter + RMT TX/RX loopback smoke
// test on the ESP32-S31, using the register-level pkg/esp backends (no
// ESP-IDF, no FreeRTOS, no C glue).
//
// Both checks loop signals back inside the SoC through the pad itself, so no
// external wiring is needed:
//
//   - LEDC channel 0 drives GPIO4 with a 1 kHz, 10-bit PWM. PCNT unit 0
//     channel 0 takes the same pad as its pulse input and counts rising
//     edges; the demo arms 50% duty, spins ~50 ms and reports the count.
//   - RMT TX0 and RX0 are both routed to GPIO5. The demo sends a three-symbol
//     pulse train (1/2/3 us high, same low), receives it back and checks the
//     summed high duration.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/ledc"
	"github.com/xgo-dev/llgo/pkg/esp/pcnt"
	"github.com/xgo-dev/llgo/pkg/esp/rmt"
)

const (
	pwmPin = 4
	rmtPin = 5

	pwmFreqHz  = 1000
	pwmResBits = 10
	pwmDuty    = 512 // 50% of 2^10

	// The PCNT measurement window comes from the RMT transmitter: eight
	// two-half symbols of 32767 ticks each run for 524272 RMT ticks, i.e.
	// 52.4272 ms at the package's fixed 10 MHz tick. This gives an exact
	// wall-clock window derived from the 40 MHz crystal, independent of the
	// runtime's microsecond-calibration heuristic.
	windowSymCount = 8
	windowSymTicks = 32767
	windowMS       = 52
)

func main() {
	println("esp-periph-s31: ledc + pcnt + rmt, no esp-idf")
	checkLEDCPCNT()
	checkRMT()
	println("esp-periph-s31: done")
}

func checkLEDCPCNT() {
	if err := ledc.ConfigureTimer(ledc.Timer0, ledc.TimerConfig{
		FreqHz:     pwmFreqHz,
		Resolution: pwmResBits,
	}); err != nil {
		println("ledc timer error:", err.Error())
		return
	}
	println("ledc timer ok freq=" + dec(pwmFreqHz) + " res=" + dec(pwmResBits))
	if err := ledc.ConfigureChannel(ledc.Channel0, pwmPin, ledc.Timer0); err != nil {
		println("ledc channel error:", err.Error())
		return
	}
	println("ledc channel0 ok gpio=" + dec(pwmPin))
	if err := ledc.SetDuty(ledc.Channel0, pwmDuty); err != nil {
		println("ledc duty error:", err.Error())
		return
	}
	println("ledc duty armed=" + dec(pwmDuty))

	if err := pcnt.Init(pcnt.Unit0, pcnt.DefaultConfig()); err != nil {
		println("pcnt init error:", err.Error())
		return
	}
	if err := pcnt.ConfigChannel(pcnt.Unit0, pcnt.Channel0, pcnt.ChannelConfig{
		EdgePin:  pwmPin,
		LevelPin: pcnt.PinNone,
		PosEdge:  pcnt.EdgeIncrement,
		NegEdge:  pcnt.EdgeNone,
	}); err != nil {
		println("pcnt channel error:", err.Error())
		return
	}
	if err := pcnt.Start(pcnt.Unit0); err != nil {
		println("pcnt start error:", err.Error())
		return
	}
	println("pcnt unit0 ch0 started edge_gpio=" + dec(pwmPin))

	if err := rmt.ConfigureTX(rmt.TX0, rmtPin); err != nil {
		println("rmt window config error:", err.Error())
		return
	}
	window := make([]rmt.Symbol, windowSymCount)
	for i := range window {
		window[i] = rmt.Symbol{Dur0: windowSymTicks, Level0: true,
			Dur1: windowSymTicks, Level1: false}
	}
	if err := rmt.Send(rmt.TX0, window); err != nil {
		println("rmt window send error:", err.Error())
		return
	}
	n, err := pcnt.Count(pcnt.Unit0)
	if err != nil {
		println("pcnt count error:", err.Error())
		return
	}
	totalTicks := windowSymCount * 2 * windowSymTicks
	println("pcnt window_ticks=" + dec(totalTicks) + " window_ms=" + dec(windowMS))
	d, derr := ledc.Duty(ledc.Channel0)
	if derr != nil {
		println("ledc read duty error:", derr.Error())
	} else {
		println("ledc duty readback=" + dec(int(d)))
	}
	println("pcnt count=" + dec(int(n)) + " expected~=" + dec(windowMS))
	if int(n) >= 45 && int(n) <= 60 {
		println("pcnt count ok")
	} else {
		println("pcnt count mismatch")
	}
	if err := pcnt.Deinit(pcnt.Unit0); err != nil {
		println("pcnt deinit error:", err.Error())
	} else {
		println("pcnt deinit ok")
	}
	if err := ledc.Stop(ledc.Channel0, false); err != nil {
		println("ledc stop error:", err.Error())
	} else {
		println("ledc stop ok")
	}
}

func checkRMT() {
	if err := rmt.ConfigureTX(rmt.TX0, rmtPin); err != nil {
		println("rmt tx config error:", err.Error())
		return
	}
	if err := rmt.ConfigureRX(rmt.RX0, rmtPin); err != nil {
		println("rmt rx config error:", err.Error())
		return
	}
	println("rmt tx0/rx0 configured loopback_gpio=" + dec(rmtPin))
	syms := []rmt.Symbol{
		{Dur0: 10, Level0: true, Dur1: 10, Level1: false}, // 1 us high, 1 us low
		{Dur0: 20, Level0: true, Dur1: 20, Level1: false}, // 2 us high, 2 us low
		{Dur0: 30, Level0: true, Dur1: 30, Level1: false}, // 3 us high, 3 us low
	}
	if err := rmt.Send(rmt.TX0, syms); err != nil {
		println("rmt send error:", err.Error())
		return
	}
	println("rmt sent symbols=" + dec(len(syms)))
	// Give the receiver a moment to observe the idle threshold, then read.
	buf := make([]rmt.Symbol, 8)
	n, err := rmt.Receive(rmt.RX0, buf, 100)
	if err != nil {
		println("rmt recv error:", err.Error())
		return
	}
	println("rmt recv n=" + dec(n))
	highTicks := 0
	lowTicks := 0
	for i := 0; i < n; i++ {
		s := buf[i]
		println("rmt sym" + dec(i) +
			" d0=" + dec(int(s.Dur0)) + " l0=" + boolText(s.Level0) +
			" d1=" + dec(int(s.Dur1)) + " l1=" + boolText(s.Level1))
		if s.Level0 {
			highTicks += int(s.Dur0)
		} else {
			lowTicks += int(s.Dur0)
		}
		if s.Level1 {
			highTicks += int(s.Dur1)
		} else {
			lowTicks += int(s.Dur1)
		}
	}
	println("rmt high_ticks=" + dec(highTicks) + " low_ticks=" + dec(lowTicks))
	if n > 0 && highTicks >= 55 && highTicks <= 65 {
		println("rmt loopback ok")
	} else {
		println("rmt loopback mismatch")
	}
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func dec(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var buf [12]byte
	i := len(buf)
	u := uint64(v)
	if neg {
		u = uint64(-int64(v))
	}
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
