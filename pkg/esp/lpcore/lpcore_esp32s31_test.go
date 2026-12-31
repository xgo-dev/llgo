//go:build !esp32s3

// Host checks for the ESP32-S31 LP core surface (the default target, which
// host builds also compile): the S31 wakeup constants and validation.
package lpcore

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestRunValidation(t *testing.T) {
	bad := []Wakeup{0, 1 << 0, 1 << 2, 1 << 31, WakeupTimer1 | 1<<20}
	for _, w := range bad {
		err := Run(w)
		if !errors.Is(err, ErrInvalidWakeup) {
			t.Fatalf("Run(%#x) = %v, want ErrInvalidWakeup", w, err)
		}
		if esperr.Code(err) != errInvalidWakeup {
			t.Fatalf("Run(%#x) code = %#x, want %#x", w, esperr.Code(err), errInvalidWakeup)
		}
	}
	// Every documented source is accepted; the host stub answers
	// errUnsupported.
	for _, w := range []Wakeup{WakeupHPTrigger, WakeupGPIO, WakeupUART, WakeupTimer0, WakeupETM, WakeupTimer1} {
		err := Run(w)
		if esperr.Code(err) != errUnsupported {
			t.Fatalf("Run(%#x) = %v code=%#x, want the unsupported stub", w, err, esperr.Code(err))
		}
	}
}

func TestRunForwardsWakeup(t *testing.T) {
	var got uint32
	calls := 0
	override(t, &hwRun, func(wakeup uint32) int32 {
		calls++
		got = wakeup
		return 0
	})
	w := WakeupHPTrigger | WakeupTimer1
	if err := Run(w); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if calls != 1 || got != uint32(w) {
		t.Fatalf("Run calls=%d wakeup=%#x, want %#x", calls, got, uint32(w))
	}
}

func TestWakeupConstants(t *testing.T) {
	// The Wakeup values are the PMU LP-core wakeup-enable bits
	// (LP_CORE_LL_WAKEUP_SOURCE_* in hal/lp_core_ll.h).
	checks := []struct {
		name string
		got  Wakeup
		want Wakeup
	}{
		{"HP trigger", WakeupHPTrigger, 1 << 1},
		{"GPIO", WakeupGPIO, 1 << 9},
		{"UART", WakeupUART, 1 << 10},
		{"timer 0", WakeupTimer0, 1 << 13},
		{"ETM", WakeupETM, 1 << 17},
		{"timer 1", WakeupTimer1, 1 << 18},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s wakeup = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if validWakeupMask != (1<<1)|(1<<9)|(1<<10)|(1<<13)|(1<<17)|(1<<18) {
		t.Fatalf("validWakeupMask = %#x", validWakeupMask)
	}
	if RamSize != 0x8000 || minImageSize != 0x80 {
		t.Fatalf("RamSize = %#x, minImageSize = %#x", RamSize, minImageSize)
	}
}
