// Command esp-camera-s3 exercises the ESP32-S3 DVP camera init path. With no
// sensor wired the 100 ms capture returns ErrTimeout; with an 8-bit DVP sensor
// on these pins and its SCCB/format configured separately it captures one
// 320x240 raw frame into the static buffer.
//
// Wiring: D0..D7 = GPIO4,5,6,7,15,16,17,18; VSYNC=3, DE=2, PCLK=1, XCLK=0.
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import "github.com/xgo-dev/llgo/pkg/esp/camera"

var frame [camera.MaxFrameBytes]byte

func main() {
	println("esp-camera-s3: start")
	cfg := camera.Config{
		Width:  320,
		Height: 240,
		Data:   [8]int32{4, 5, 6, 7, 15, 16, 17, 18},
		VSYNC:  3,
		DE:     2,
		PCLK:   1,
		XCLK:   0,
	}
	if err := camera.Init(cfg); err != nil {
		println("FAIL camera.Init:", err.Error())
		return
	}
	n, err := camera.Capture(frame[:], 100)
	if err != nil {
		println("camera.Capture:", err.Error())
	} else {
		println("camera captured bytes:", n, "first:", int(frame[0]))
	}
	if err := camera.Deinit(); err != nil {
		println("FAIL camera.Deinit:", err.Error())
		return
	}
	println("esp-camera-s3: done")
}
