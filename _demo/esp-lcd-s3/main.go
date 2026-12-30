// Command esp-lcd-s3 brings up a 240x240 ST7789 SPI panel and draws a few
// rectangles. Wire MOSI=11, SCLK=12, CS=10, DC=13, RST=14 (3.3 V logic) and
// the panel will show a red rectangle on a black background. Without a panel
// the probe still runs the full command/data sequence and prints done.
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import "github.com/xgo-dev/llgo/pkg/esp/lcd"

func main() {
	println("esp-lcd-s3: start")
	err := lcd.Init(lcd.Config{
		Controller: lcd.ST7789,
		Width:      240,
		Height:     240,
		MOSI:       11,
		SCLK:       12,
		CS:         10,
		DC:         13,
		RST:        14,
		BGR:        true,
		Invert:     true,
	})
	if err != nil {
		println("FAIL lcd.Init:", err.Error())
		return
	}
	if err := lcd.Fill(0x0000); err != nil {
		println("FAIL Fill:", err.Error())
		return
	}
	if err := lcd.DrawRect(20, 20, 200, 100, lcd.RGB565(255, 0, 0)); err != nil {
		println("FAIL DrawRect:", err.Error())
		return
	}
	if err := lcd.SetPixel(120, 120, 0xFFFF); err != nil {
		println("FAIL SetPixel:", err.Error())
		return
	}
	if err := lcd.Flush(); err != nil {
		println("FAIL Flush:", err.Error())
		return
	}
	if err := lcd.Deinit(); err != nil {
		println("FAIL Deinit:", err.Error())
		return
	}
	println("esp-lcd-s3: done")
}
