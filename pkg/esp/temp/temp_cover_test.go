//go:build !(llgo && baremetal && (esp32s31 || esp32c3 || esp32s3))

// Host coverage tests that drive temp.go through a scripted driver: the
// bindings in temp_stub.go are package-level variables, so each test swaps
// in a fake driver, checks the arguments that cross the boundary and the
// error mapping on the way back.
package temp

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, target *T, fake T) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}

func TestDefaultStubBindings(t *testing.T) {
	var milli int32
	if install(0, 0, 0) != errUnsupported {
		t.Error("install default body")
	}
	if start() != errUnsupported {
		t.Error("start default body")
	}
	if readMilli(&milli) != errUnsupported {
		t.Error("readMilli default body")
	}
	if stop() != errUnsupported {
		t.Error("stop default body")
	}
	if uninstall() != errUnsupported {
		t.Error("uninstall default body")
	}
}

func TestDriverPaths(t *testing.T) {
	var gotMin, gotMax, gotPD int32
	override(t, &install, func(rangeMinC, rangeMaxC, allowPD int32) int32 {
		gotMin, gotMax, gotPD = rangeMinC, rangeMaxC, allowPD
		return 0
	})
	override(t, &start, func() int32 { return 0 })
	override(t, &readMilli, func(out *int32) int32 { *out = 23500; return 0 })
	override(t, &stop, func() int32 { return 0 })
	override(t, &uninstall, func() int32 { return 0 })

	if err := Install(Opts{RangeMinC: -10, RangeMaxC: 80, AllowPD: true}); err != nil {
		t.Fatalf("Install = %v", err)
	}
	if gotMin != -10 || gotMax != 80 || gotPD != 1 {
		t.Errorf("install args = %d,%d,%d", gotMin, gotMax, gotPD)
	}
	if err := Install(DefaultOpts()); err != nil || gotPD != 0 {
		t.Errorf("Install(default) = %v pd=%d", err, gotPD)
	}
	if err := Start(); err != nil {
		t.Errorf("Start = %v", err)
	}
	c, err := Read()
	if err != nil || c != 23.5 {
		t.Errorf("Read = %v, %v", c, err)
	}
	milli, err := ReadMilliC()
	if err != nil || milli != 23500 {
		t.Errorf("ReadMilliC = %d, %v", milli, err)
	}
	if err := Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	if err := Uninstall(); err != nil {
		t.Errorf("Uninstall = %v", err)
	}
}

func TestErrorPaths(t *testing.T) {
	initSentinels()
	if errOf(0) != nil {
		t.Errorf("errOf(0) = %v", errOf(0))
	}
	if !errors.Is(errOf(errNotInstalled), ErrNotInstalled) {
		t.Errorf("errOf(errNotInstalled) = %v", errOf(errNotInstalled))
	}
	if err := errOf(0x55); esperr.Code(err) != 0x55 {
		t.Errorf("errOf(0x55) = %v", err)
	}

	override(t, &install, func(int32, int32, int32) int32 { return 0x102 })
	override(t, &start, func() int32 { return errNotInstalled })
	override(t, &readMilli, func(out *int32) int32 { return errNotInstalled })
	override(t, &stop, func() int32 { return 0x103 })
	override(t, &uninstall, func() int32 { return errNotInstalled })

	if err := Install(DefaultOpts()); esperr.Code(err) != 0x102 {
		t.Errorf("Install error = %v", err)
	}
	if err := Start(); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Start error = %v", err)
	}
	if c, err := Read(); c != 0 || !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Read error = %v, %v", c, err)
	}
	if milli, err := ReadMilliC(); milli != 0 || !errors.Is(err, ErrNotInstalled) {
		t.Errorf("ReadMilliC error = %d, %v", milli, err)
	}
	if err := Stop(); esperr.Code(err) != 0x103 {
		t.Errorf("Stop error = %v", err)
	}
	if err := Uninstall(); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Uninstall error = %v", err)
	}
}
