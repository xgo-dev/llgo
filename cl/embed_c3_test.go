package cl_test

import (
	"path/filepath"
	"testing"
)

// TestC3PeriphGolden runs _demo/esp-periph-c3 under esp-emu and pins the
// uart/spi/ledc/rmt/i2s/adc register-level output against its golden file
// (the C3 counterpart of the S3 TestS3PeriphGolden smoke).
func TestC3PeriphGolden(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	demoDir, err := filepath.Abs(filepath.Join("..", "_demo", "esp-periph-c3"))
	if err != nil {
		t.Fatal(err)
	}
	goldenPath := filepath.Join(demoDir, "golden", "esp32c3.txt")
	elfPath := buildDemoELF(t, "esp32c3-basic", demoDir)
	runEspEmuDemoGolden(t, emu, esp32c3BasicTarget, elfPath, goldenPath,
		"c3 start", "c3 done")
}
