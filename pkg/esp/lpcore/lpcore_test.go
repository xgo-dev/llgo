// Host-build tests for the LP core surface. A host build has no LP core,
// so nothing here claims a program runs: the tests pin what the pure-Go
// layer owns - the image and wakeup validation, the forwarding to the
// backend bindings, the error mapping and the honest-stub contract.
package lpcore

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestLoadValidation(t *testing.T) {
	bad := [][]byte{nil, {}, make([]byte, minImageSize-1), make([]byte, RamSize+1)}
	for _, img := range bad {
		err := Load(img)
		if !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("Load(len=%d) = %v, want ErrInvalidImage", len(img), err)
		}
		if esperr.Code(err) != errInvalidImage {
			t.Fatalf("Load(len=%d) code = %#x, want %#x", len(img), esperr.Code(err), errInvalidImage)
		}
	}
	// The edge lengths are accepted by the validator; the host stub then
	// answers errUnsupported.
	for _, n := range []int{minImageSize, RamSize} {
		err := Load(make([]byte, n))
		if esperr.Code(err) != errUnsupported {
			t.Fatalf("Load(len=%d) = %v code=%#x, want the unsupported stub", n, err, esperr.Code(err))
		}
	}
}

func TestLoadForwardsImage(t *testing.T) {
	var got []byte
	override(t, &hwLoad, func(image []byte) int32 {
		got = image
		return 0
	})
	img := make([]byte, minImageSize+16)
	if err := Load(img); err != nil {
		t.Fatalf("Load = %v", err)
	}
	if len(got) != len(img) || &got[0] != &img[0] {
		t.Fatalf("Load did not hand the image through unchanged")
	}
}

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

func TestStopForwards(t *testing.T) {
	calls := 0
	override(t, &hwStop, func() { calls++ })
	Stop()
	Stop()
	if calls != 2 {
		t.Fatalf("Stop calls = %d, want 2", calls)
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

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Fatalf("errOf(0) != nil")
	}
	if !errors.Is(errOf(errInvalidImage), ErrInvalidImage) {
		t.Fatalf("errOf(errInvalidImage) = %v", errOf(errInvalidImage))
	}
	if !errors.Is(errOf(errInvalidWakeup), ErrInvalidWakeup) {
		t.Fatalf("errOf(errInvalidWakeup) = %v", errOf(errInvalidWakeup))
	}
	err := errOf(0x102)
	if err == nil || esperr.Code(err) != 0x102 {
		t.Fatalf("errOf(0x102) = %v code=%#x", err, esperr.Code(err))
	}
	if ErrInvalidImage == nil || ErrInvalidWakeup == nil {
		t.Fatalf("sentinels not built")
	}
}

// override swaps a package-level backend binding for the duration of a test.
func override[V any](t *testing.T, target *V, fake V) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}
