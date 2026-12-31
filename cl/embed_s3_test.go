package cl_test

import (
	"path/filepath"
	"testing"
)

// esp32s3ConsoleTarget is the esp32s3 profile: the device C sends the Go
// console to the USB-Serial/JTAG controller, and the ROM boots the app
// image straight from flash offset 0x0 (no second-stage bootloader).
var esp32s3ConsoleTarget = espEmuTarget{
	target:   "esp32s3",
	emuArg:   "esp32s3",
	imageID:  0x0009,
	flashOff: 0,
}

// TestS3HelloGolden runs _demo/esp-hello-s3 under esp-emu and pins the
// goroutine/channel/timer/recover runtime smoke output against its golden
// file.
func TestS3HelloGolden(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	demoDir, err := filepath.Abs(filepath.Join("..", "_demo", "esp-hello-s3"))
	if err != nil {
		t.Fatal(err)
	}
	goldenPath := filepath.Join(demoDir, "golden", "esp32s3.txt")
	elfPath := buildDemoELF(t, "esp32s3", demoDir)
	runEspEmuDemoGolden(t, emu, esp32s3ConsoleTarget, elfPath, goldenPath,
		"esp-hello-s3:", "esp-hello-s3: done")
}

// TestS3PeriphGolden runs _demo/esp-periph-s3 under esp-emu and pins the
// gpio/wdt/uart/i2c/spi register sequence and the model's deterministic
// answers against its golden file (the S3 counterpart of the S31
// TestS31PeriphGolden smoke).
func TestS3PeriphGolden(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	demoDir, err := filepath.Abs(filepath.Join("..", "_demo", "esp-periph-s3"))
	if err != nil {
		t.Fatal(err)
	}
	goldenPath := filepath.Join(demoDir, "golden", "esp32s3.txt")
	elfPath := buildDemoELF(t, "esp32s3", demoDir)
	runEspEmuDemoGolden(t, emu, esp32s3ConsoleTarget, elfPath, goldenPath,
		"m3 start", "m3 done")
}
