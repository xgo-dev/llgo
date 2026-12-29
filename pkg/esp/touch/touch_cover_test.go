//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host coverage tests that drive touch.go through a scripted driver: the
// bindings in touch_stub.go are package-level variables, so each test swaps
// in a fake driver, checks the arguments that cross the boundary and the
// error mapping on the way back.
package touch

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
	var u uint32
	var c, a int32
	if init_(0, 0, 0, 0, 0, 0) != errUnsupported {
		t.Error("init_ default body")
	}
	if configFilter(0, 0, 0, 0, 0, 0) != errUnsupported {
		t.Error("configFilter default body")
	}
	if configChannel(0, 0) != errUnsupported {
		t.Error("configChannel default body")
	}
	if start() != errUnsupported || stop() != errUnsupported {
		t.Error("start/stop default body")
	}
	if readChan_(0, 0, &u) != errUnsupported {
		t.Error("readChan_ default body")
	}
	if calibrate(0) != errUnsupported || setThreshold(0, 0) != errUnsupported {
		t.Error("calibrate/setThreshold default body")
	}
	if pollEvent(&c, &a) {
		t.Error("pollEvent default body returned true")
	}
	if deinit() != errUnsupported {
		t.Error("deinit default body")
	}
}

func TestDriverPaths(t *testing.T) {
	var readVals [2]uint32
	readIdx := 0
	var gotChan, gotType int32
	var thChan, thVal int32
	override(t, &init_, func(a, b, c, d, e, f int32) int32 { return 0 })
	override(t, &configFilter, func(a, b, c, d, e, f int32) int32 { return 0 })
	override(t, &configChannel, func(chanID, thresh int32) int32 { gotChan, gotType = chanID, thresh; return 0 })
	override(t, &start, func() int32 { return 0 })
	override(t, &stop, func() int32 { return 0 })
	override(t, &readChan_, func(chanID int32, dataType int32, out *uint32) int32 {
		gotChan, gotType = chanID, dataType
		*out = readVals[readIdx]
		readIdx++
		return 0
	})
	override(t, &calibrate, func(chanID int32) int32 { return 0 })
	override(t, &setThreshold, func(chanID, thresh int32) int32 { thChan, thVal = chanID, thresh; return 0 })
	override(t, &deinit, func() int32 { return 0 })

	if err := Init(DefaultOpts()); err != nil {
		t.Errorf("Init = %v", err)
	}
	if err := ConfigFilter(DefaultFilter()); err != nil {
		t.Errorf("ConfigFilter = %v", err)
	}
	if err := Config(Chan4, ChanOpts{ActiveThreshold: 500}); err != nil || gotChan != 4 || gotType != 500 {
		t.Errorf("Config = %v args=%d,%d", err, gotChan, gotType)
	}
	if err := Config(ChannelID(99), ChanOpts{}); esperr.Code(err) != 0x102 {
		t.Errorf("Config invalid channel = %v", err)
	}
	if err := Start(); err != nil {
		t.Errorf("Start = %v", err)
	}

	// Read / Baseline forward the data type.
	readVals[0] = 1234
	if v, err := Read(Chan4); err != nil || v != 1234 || gotType != dataTypeSmooth {
		t.Errorf("Read = %d, %v type=%d", v, err, gotType)
	}
	readVals[1] = 1000
	if v, err := Baseline(Chan4); err != nil || v != 1000 || gotType != dataTypeBenchmark {
		t.Errorf("Baseline = %d, %v type=%d", v, err, gotType)
	}
	// Delta: positive and negative excursions.
	readIdx = 0
	readVals[0], readVals[1] = 1500, 1000
	if d, err := Delta(Chan4); err != nil || d != 500 {
		t.Errorf("Delta = %d, %v", d, err)
	}
	readIdx = 0
	readVals[0], readVals[1] = 900, 1000
	if d, err := Delta(Chan4); err != nil || d != -100 {
		t.Errorf("Delta negative = %d, %v", d, err)
	}
	// Invalid channel is rejected before the binding runs.
	if _, err := Read(ChannelID(-1)); esperr.Code(err) != 0x102 {
		t.Errorf("Read invalid channel = %v", err)
	}
	if _, err := Baseline(ChannelID(14)); esperr.Code(err) != 0x102 {
		t.Errorf("Baseline invalid channel = %v", err)
	}
	if _, err := Delta(ChannelID(14)); esperr.Code(err) != 0x102 {
		t.Errorf("Delta invalid channel = %v", err)
	}

	// Recalibrate / SetThreshold success and channel guard.
	if err := Recalibrate(Chan2); err != nil {
		t.Errorf("Recalibrate = %v", err)
	}
	if err := Recalibrate(ChannelID(14)); esperr.Code(err) != 0x102 {
		t.Errorf("Recalibrate invalid = %v", err)
	}
	if err := SetThreshold(Chan3, 800); err != nil || thChan != 3 || thVal != 800 {
		t.Errorf("SetThreshold = %v args=%d,%d", err, thChan, thVal)
	}
	if err := SetThreshold(ChannelID(-1), 1); esperr.Code(err) != 0x102 {
		t.Errorf("SetThreshold invalid = %v", err)
	}

	if err := Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	if err := Deinit(); err != nil {
		t.Errorf("Deinit = %v", err)
	}
}

func TestPollEventPaths(t *testing.T) {
	var gotChan, gotActive int32
	override(t, &pollEvent, func(outChan *int32, outActive *int32) bool {
		*outChan, *outActive = gotChan, gotActive
		return true
	})
	gotChan, gotActive = 7, 1
	ev, ok := PollEvent()
	if !ok || ev.Channel != 7 || !ev.Active {
		t.Errorf("PollEvent active = %+v, %v", ev, ok)
	}
	gotChan, gotActive = 3, 0
	ev, ok = PollEvent()
	if !ok || ev.Channel != 3 || ev.Active {
		t.Errorf("PollEvent inactive = %+v, %v", ev, ok)
	}
	override(t, &pollEvent, func(outChan *int32, outActive *int32) bool { return false })
	if ev, ok := PollEvent(); ok || ev != (Event{}) {
		t.Errorf("PollEvent empty = %+v, %v", ev, ok)
	}
}

func TestErrorMapping(t *testing.T) {
	initSentinels()
	if errOf(0) != nil {
		t.Errorf("errOf(0) = %v", errOf(0))
	}
	if !errors.Is(errOf(errNotInit), ErrNotInit) {
		t.Errorf("errOf(errNotInit) = %v", errOf(errNotInit))
	}
	if err := errOf(0x55); esperr.Code(err) != 0x55 {
		t.Errorf("errOf(0x55) = %v", err)
	}
	override(t, &start, func() int32 { return errNotInit })
	override(t, &readChan_, func(int32, int32, *uint32) int32 { return 0x103 })
	override(t, &stop, func() int32 { return 0x103 })
	override(t, &deinit, func() int32 { return errNotInit })
	override(t, &calibrate, func(int32) int32 { return 0x103 })
	override(t, &setThreshold, func(int32, int32) int32 { return 0x103 })
	if err := Start(); !errors.Is(err, ErrNotInit) {
		t.Errorf("Start error = %v", err)
	}
	if _, err := Read(Chan4); esperr.Code(err) != 0x103 {
		t.Errorf("Read error = %v", err)
	}
	if err := Stop(); esperr.Code(err) != 0x103 {
		t.Errorf("Stop error = %v", err)
	}
	if err := Deinit(); !errors.Is(err, ErrNotInit) {
		t.Errorf("Deinit error = %v", err)
	}
	if err := Recalibrate(Chan4); esperr.Code(err) != 0x103 {
		t.Errorf("Recalibrate error = %v", err)
	}
	if err := SetThreshold(Chan4, 1); esperr.Code(err) != 0x103 {
		t.Errorf("SetThreshold error = %v", err)
	}
	// Delta propagates a Baseline failure after Read succeeded.
	calls := 0
	override(t, &readChan_, func(chanID, dataType int32, out *uint32) int32 {
		calls++
		if calls == 1 {
			*out = 10
			return 0
		}
		return 0x103
	})
	if _, err := Delta(Chan4); esperr.Code(err) != 0x103 {
		t.Errorf("Delta baseline error = %v", err)
	}
}
