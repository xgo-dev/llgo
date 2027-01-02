//go:build esp32s3

// Host checks for the ESP32-S3 ULP-RISC-V surface: the chip-tagged constants
// and the timer-period entry point (the host build substitutes the backend).
package lpcore

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestS3Constants(t *testing.T) {
	if RamSize != 0x2000 || minImageSize != 4 {
		t.Fatalf("RamSize = %#x, minImageSize = %#x", RamSize, minImageSize)
	}
	if WakeupTimer != 1<<31 || WakeupGPIO != 1<<29 {
		t.Fatalf("WakeupTimer = %#x, WakeupGPIO = %#x", WakeupTimer, WakeupGPIO)
	}
	if validWakeupMask != (1<<31)|(1<<29) {
		t.Fatalf("validWakeupMask = %#x", validWakeupMask)
	}
}

func TestS3LoadValidation(t *testing.T) {
	for _, img := range [][]byte{nil, {}, make([]byte, 3), make([]byte, RamSize+1)} {
		if err := Load(img); !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("Load(len=%d) = %v, want ErrInvalidImage", len(img), err)
		}
	}
	for _, n := range []int{minImageSize, RamSize} {
		if err := Load(make([]byte, n)); esperr.Code(err) != errUnsupported {
			t.Fatalf("Load(len=%d) = %v code=%#x, want the unsupported stub", n, err, esperr.Code(err))
		}
	}
}

func TestS3RunValidation(t *testing.T) {
	for _, w := range []Wakeup{0, 1 << 0, 1 << 30, WakeupTimer | 1<<0} {
		if err := Run(w); !errors.Is(err, ErrInvalidWakeup) {
			t.Fatalf("Run(%#x) = %v, want ErrInvalidWakeup", w, err)
		}
	}
	for _, w := range []Wakeup{WakeupTimer, WakeupGPIO, WakeupTimer | WakeupGPIO} {
		if err := Run(w); esperr.Code(err) != errUnsupported {
			t.Fatalf("Run(%#x) = %v code=%#x, want the unsupported stub", w, err, esperr.Code(err))
		}
	}
}
