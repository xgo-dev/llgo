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

func TestStopForwards(t *testing.T) {
	calls := 0
	override(t, &hwStop, func() { calls++ })
	Stop()
	Stop()
	if calls != 2 {
		t.Fatalf("Stop calls = %d, want 2", calls)
	}
}

func TestSetTimerPeriodValidation(t *testing.T) {
	bad := []uint32{0, maxTimerPeriod + 1, 0xFFFFFFFF}
	for _, cycles := range bad {
		err := SetTimerPeriod(cycles)
		if !errors.Is(err, ErrInvalidPeriod) {
			t.Fatalf("SetTimerPeriod(%d) = %v, want ErrInvalidPeriod", cycles, err)
		}
		if esperr.Code(err) != errInvalidPeriod {
			t.Fatalf("SetTimerPeriod(%d) code = %#x, want %#x", cycles, esperr.Code(err), errInvalidPeriod)
		}
	}
	for _, cycles := range []uint32{1, maxTimerPeriod} {
		err := SetTimerPeriod(cycles)
		if esperr.Code(err) != errUnsupported {
			t.Fatalf("SetTimerPeriod(%d) = %v code=%#x, want the unsupported stub", cycles, err, esperr.Code(err))
		}
	}
}

func TestSetTimerPeriodForwards(t *testing.T) {
	var got uint32
	calls := 0
	override(t, &hwSetTimerPeriod, func(cycles uint32) int32 {
		calls++
		got = cycles
		return 0
	})
	if err := SetTimerPeriod(1234); err != nil {
		t.Fatalf("SetTimerPeriod = %v", err)
	}
	if calls != 1 || got != 1234 {
		t.Fatalf("SetTimerPeriod calls=%d cycles=%d, want 1, 1234", calls, got)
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
	if !errors.Is(errOf(errInvalidPeriod), ErrInvalidPeriod) {
		t.Fatalf("errOf(errInvalidPeriod) = %v", errOf(errInvalidPeriod))
	}
	err := errOf(0x102)
	if err == nil || esperr.Code(err) != 0x102 {
		t.Fatalf("errOf(0x102) = %v code=%#x", err, esperr.Code(err))
	}
	if ErrInvalidImage == nil || ErrInvalidWakeup == nil || ErrInvalidPeriod == nil {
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
