// Command esp-dac-s3 exercises the ESP32-S3 register-level DAC backend:
// enables both RTC DAC pads (GPIO17/18), writes a small ramp and reads the
// code back from the RTC_IO PAD_DAC register. A scope or a jumper from GPIO17
// or GPIO18 to an ADC input is needed to measure the analog voltage; the
// readback proves the register path without test equipment.
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/dac"
)

func main() {
	println("esp-dac-s3: start")
	if err := dac.Init(); err != nil {
		println("FAIL dac.Init:", err.Error())
		return
	}
	for ch := dac.Channel(0); ch < dac.NumChannels; ch++ {
		if err := dac.Enable(ch); err != nil {
			println("FAIL Enable:", int(ch), err.Error())
			return
		}
		for _, v := range []uint8{0, 64, 128, 192, 255} {
			if err := dac.Write(ch, v); err != nil {
				println("FAIL Write:", int(ch), err.Error())
				return
			}
			got, err := dac.Readback(ch)
			if err != nil {
				println("FAIL Readback:", int(ch), err.Error())
				return
			}
			println("dac ch", int(ch), "write", int(v), "readback", int(got))
		}
		if err := dac.Disable(ch); err != nil {
			println("FAIL Disable:", int(ch), err.Error())
			return
		}
	}
	println("esp-dac-s3: done")
}
