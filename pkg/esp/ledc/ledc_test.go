//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build tests for the LEDC surface. A host build has no LEDC register
// window, so the tests pin what the pure-Go layer owns: the divider math, the
// validation/state machine, the error vocabulary (sentinels + esp_err names)
// and the honest-stub contract.
package ledc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func resetState() {
	s_timerSet = [MaxTimers]bool{}
	s_timerRes = [MaxTimers]uint32{}
	s_chanSet = [MaxChannels]bool{}
	s_chanTimer = [MaxChannels]Timer{}
}

type fakeLEDC struct {
	tmr      int32
	div, res uint32
	ch, pin  int32
	chTimer  int32
	dutyCh   int32
	duty     uint32
	stopCh   int32
	stopIdle int32
	readCh   int32
	readVal  uint32
	ret      int32 // returned by every non-read binding when non-zero
	readRet  int32
	calls    int
}

func installFake(t *testing.T, f *fakeLEDC) {
	t.Helper()
	oldTimer := configureTimer_
	oldChan := configureChannel_
	oldDuty := setDuty_
	oldStop := stop_
	oldRead := readDuty_
	t.Cleanup(func() {
		configureTimer_ = oldTimer
		configureChannel_ = oldChan
		setDuty_ = oldDuty
		stop_ = oldStop
		readDuty_ = oldRead
	})
	configureTimer_ = func(timer int32, clkDiv uint32, dutyRes uint32) int32 {
		f.calls++
		f.tmr, f.div, f.res = timer, clkDiv, dutyRes
		return f.ret
	}
	configureChannel_ = func(ch int32, pin int32, timer int32) int32 {
		f.calls++
		f.ch, f.pin, f.chTimer = ch, pin, timer
		return f.ret
	}
	setDuty_ = func(ch int32, duty uint32) int32 {
		f.calls++
		f.dutyCh, f.duty = ch, duty
		return f.ret
	}
	stop_ = func(ch int32, idleHigh int32) int32 {
		f.calls++
		f.stopCh, f.stopIdle = ch, idleHigh
		return f.ret
	}
	readDuty_ = func(ch int32, out *uint32) int32 {
		f.calls++
		f.readCh = ch
		if f.readRet == 0 {
			*out = f.readVal
		}
		return f.readRet
	}
}

// TestDefaultStubBindings pins the injectable stub bodies.
func TestDefaultStubBindings(t *testing.T) {
	var v uint32
	if configureTimer_(0, 256, 1) != errUnsupported {
		t.Error("configureTimer_ default body")
	}
	if configureChannel_(0, 0, 0) != errUnsupported {
		t.Error("configureChannel_ default body")
	}
	if setDuty_(0, 0) != errUnsupported {
		t.Error("setDuty_ default body")
	}
	if stop_(0, 0) != errUnsupported {
		t.Error("stop_ default body")
	}
	if readDuty_(0, &v) != errUnsupported {
		t.Error("readDuty_ default body")
	}
}

// TestDivider pins the fixed-point divider math: divider = round(40MHz * 256
// / (freq * 2^res)) in [256, 0x3FFFF].
func TestDivider(t *testing.T) {
	cases := []struct {
		freq uint32
		res  uint32
		want uint32
		ok   bool
	}{
		{1000, 10, 10000, true},
		{5000, 10, 2000, true},
		{20000, 10, 500, true},
		{20_000_000, 1, 256, true}, // exactly the 1.0 minimum divider
		{1, 20, 9765, true},        // 10,240,000,000 / 1,048,576 = 9765.6 -> 9766? see below
	}
	// 10,240,000,000 / (1 << 20) = 9765.625 -> rounds to 9766.
	cases[4].want = 9766
	for _, tc := range cases {
		got, ok := timerDivider(tc.freq, tc.res)
		if ok != tc.ok || got != tc.want {
			t.Errorf("timerDivider(%d, %d) = %d, %v; want %d, %v", tc.freq, tc.res, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := timerDivider(0, 10); ok {
		t.Error("freq 0 accepted")
	}
	if _, ok := timerDivider(1000, 0); ok {
		t.Error("res 0 accepted")
	}
	if _, ok := timerDivider(1000, MaxResolution+1); ok {
		t.Error("res > max accepted")
	}
	if _, ok := timerDivider(40_000_000, 1); ok {
		t.Error("divider below 1.0 accepted")
	}
	if _, ok := timerDivider(1, 1); ok {
		t.Error("divider above the 18-bit field accepted")
	}
	if _, ok := timerDivider(0, 0); ok {
		t.Error("zero args accepted")
	}
}

// TestStateMachine drives every public entry point through a scripted
// backend and checks both the arguments and the Go-side state guards.
func TestStateMachine(t *testing.T) {
	resetState()
	f := &fakeLEDC{readVal: 512}
	installFake(t, f)

	// Validation before the backend is touched.
	if err := ConfigureTimer(Timer(MaxTimers), TimerConfig{FreqHz: 1000, Resolution: 10}); !errors.Is(err, ErrBadTimer) {
		t.Fatalf("bad timer = %v, want ErrBadTimer", err)
	}
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1000, Resolution: 0}); !errors.Is(err, ErrBadResolution) {
		t.Fatalf("res 0 = %v, want ErrBadResolution", err)
	}
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1000, Resolution: MaxResolution + 1}); !errors.Is(err, ErrBadResolution) {
		t.Fatalf("res max+1 = %v, want ErrBadResolution", err)
	}
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1, Resolution: 1}); !errors.Is(err, ErrBadFrequency) {
		t.Fatalf("unachievable freq = %v, want ErrBadFrequency", err)

	}
	if f.calls != 0 {
		t.Fatalf("validation refusals reached the backend (%d calls)", f.calls)
	}

	// Channel before timer is refused.
	if err := ConfigureChannel(Channel0, 4, Timer0); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("channel before timer = %v, want ErrNotConfigured", err)
	}
	if err := ConfigureTimer(Timer1, TimerConfig{FreqHz: 1000, Resolution: 10}); err != nil {
		t.Fatalf("ConfigureTimer = %v", err)
	}
	if f.tmr != 1 || f.res != 10 || f.div != 10000 {
		t.Fatalf("timer args = %d/%d/%d, want 1/10/10000", f.tmr, f.res, f.div)
	}
	if !s_timerSet[Timer1] || s_timerRes[Timer1] != 10 {
		t.Fatal("timer state not recorded")
	}

	// Channel validation.
	if err := ConfigureChannel(Channel(MaxChannels), 4, Timer1); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel = %v, want ErrBadChannel", err)
	}
	if err := ConfigureChannel(Channel0, 4, Timer(MaxTimers)); !errors.Is(err, ErrBadTimer) {
		t.Fatalf("bad timer = %v, want ErrBadTimer", err)
	}
	if err := ConfigureChannel(Channel0, -1, Timer1); !errors.Is(err, ErrBadPin) {
		t.Fatalf("negative pin = %v, want ErrBadPin", err)
	}
	if err := ConfigureChannel(Channel0, 64, Timer1); !errors.Is(err, ErrBadPin) {
		t.Fatalf("high pin = %v, want ErrBadPin", err)
	}
	if err := ConfigureChannel(Channel2, 5, Timer1); err != nil {
		t.Fatalf("ConfigureChannel = %v", err)
	}
	if f.ch != 2 || f.pin != 5 || f.chTimer != 1 {
		t.Fatalf("channel args = %d/%d/%d", f.ch, f.pin, f.chTimer)
	}
	if !s_chanSet[Channel2] || s_chanTimer[Channel2] != Timer1 {
		t.Fatal("channel state not recorded")
	}

	// Duty validation and success.
	if err := SetDuty(Channel(MaxChannels), 0); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel duty = %v, want ErrBadChannel", err)
	}
	if err := SetDuty(Channel3, 0); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("duty before channel = %v, want ErrNotConfigured", err)
	}
	if err := SetDuty(Channel2, 1025); !errors.Is(err, ErrBadDuty) {
		t.Fatalf("duty over max = %v, want ErrBadDuty", err)
	}
	if err := SetDuty(Channel2, 1024); err != nil {
		t.Fatalf("100%% duty = %v", err)
	}
	if f.dutyCh != 2 || f.duty != 1024 {
		t.Fatalf("duty args = %d/%d", f.dutyCh, f.duty)
	}

	// Stop paths.
	if err := Stop(Channel(MaxChannels), false); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel stop = %v, want ErrBadChannel", err)
	}
	if err := Stop(Channel3, false); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("stop before channel = %v, want ErrNotConfigured", err)
	}
	if err := Stop(Channel2, true); err != nil || f.stopCh != 2 || f.stopIdle != 1 {
		t.Fatalf("Stop = %v args %d/%d", err, f.stopCh, f.stopIdle)
	}
	if err := Stop(Channel2, false); err != nil || f.stopIdle != 0 {
		t.Fatalf("Stop low = %v idle=%d", err, f.stopIdle)
	}

	// Duty readback.
	if _, err := Duty(Channel(MaxChannels)); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel duty read = %v", err)
	}
	if _, err := Duty(Channel3); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("duty read before channel = %v", err)
	}
	if v, err := Duty(Channel2); err != nil || v != 512 || f.readCh != 2 {
		t.Fatalf("Duty = %d, %v ch=%d", v, err, f.readCh)
	}
}

// TestBackendErrors pins the error forwarding: backend sentinel codes map to
// the package sentinels, other esp_err codes forward with their esp_err name,
// and unknown codes render the bare "esp error N" form.
func TestBackendErrors(t *testing.T) {
	resetState()
	f := &fakeLEDC{ret: errBadPin}
	installFake(t, f)
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1000, Resolution: 10}); !errors.Is(err, ErrBadPin) {
		t.Fatalf("backend errBadPin = %v, want ErrBadPin", err)
	}
	// Reset the state the aborted call did not record.
	f.ret = 0
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1000, Resolution: 10}); err != nil {
		t.Fatalf("ConfigureTimer = %v", err)
	}
	f.ret = 0x102
	if err := ConfigureChannel(Channel0, 4, Timer0); err == nil || err.Error() != "ESP_ERR_INVALID_ARG (258)" {
		t.Fatalf("forwarded esp_err = %v, want ESP_ERR_INVALID_ARG (258)", err)
	}
	if !errors.Is(errOf(0x103), &esperr.Error{Code: 0x103}) {
		t.Fatal("forwarded code does not match by code")
	}
	f.ret = 0x999
	if err := ConfigureChannel(Channel0, 4, Timer0); err == nil || err.Error() != "esp error 2457" {
		t.Fatalf("unknown code = %v, want bare esp error 2457", err)
	}
	f.ret = errBadChannel
	if err := ConfigureChannel(Channel0, 4, Timer0); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("errBadChannel = %v", err)
	}
}

// TestErrOfSentinels covers every segment mapping plus the esp_err name
// table.
func TestErrors(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		code int32
		want *esperr.Error
	}{
		{errNotConfigured, ErrNotConfigured},
		{errBadTimer, ErrBadTimer},
		{errBadChannel, ErrBadChannel},
		{errBadPin, ErrBadPin},
		{errBadFrequency, ErrBadFrequency},
		{errBadResolution, ErrBadResolution},
		{errBadDuty, ErrBadDuty},
	} {
		if err := errOf(tc.code); !errors.Is(err, tc.want) {
			t.Errorf("errOf(0x%X) = %v, want %v", tc.code, err, tc.want)
		}
		if esperr.Code(errOf(tc.code)) != tc.code {
			t.Errorf("errOf(0x%X) code annotation lost", tc.code)
		}
	}
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	names := map[int32]string{
		0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x104: "ESP_ERR_INVALID_SIZE",
		0x105: "ESP_ERR_NOT_FOUND", 0x106: "ESP_ERR_NOT_SUPPORTED",
		0x107: "ESP_ERR_TIMEOUT",
	}
	for code, name := range names {
		if got := espErrName(code); got != name {
			t.Errorf("espErrName(0x%X) = %q, want %q", code, got, name)
		}
	}
	if espErrName(0x222) != "" {
		t.Error("unknown code got a name")
	}
}

// TestStubReportsUnsupported pins the honest-stub contract for the public
// API on a host build.
func TestStubReportsUnsupported(t *testing.T) {
	resetState()
	unsupported := &esperr.Error{Code: errUnsupported}
	if err := ConfigureTimer(Timer0, TimerConfig{FreqHz: 1000, Resolution: 10}); !errors.Is(err, unsupported) {
		t.Fatalf("ConfigureTimer = %v, want errUnsupported", err)
	}
	if _, err := Duty(Channel0); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Duty before configure = %v, want ErrNotConfigured", err)
	}
}
