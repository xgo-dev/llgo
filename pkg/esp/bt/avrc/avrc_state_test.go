package avrc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

type fakeSub struct {
	ch      chan bt.Event
	closed  bool
	nextArg []int32
}

func newFakeSub(events ...bt.Event) *fakeSub {
	s := &fakeSub{ch: make(chan bt.Event, len(events)+1)}
	for _, ev := range events {
		s.ch <- ev
	}
	return s
}

func (f *fakeSub) Next(timeoutMs int32) (bt.Event, error) {
	f.nextArg = append(f.nextArg, timeoutMs)
	select {
	case ev := <-f.ch:
		return ev, nil
	default:
		return bt.Event{}, ErrTimeout
	}
}

func (f *fakeSub) Close() { f.closed = true }

func readyBT(t *testing.T, sub subscription) {
	t.Helper()
	override(t, &btReady, func() bool { return true })
	override(t, &btSubscribe, func(kinds ...bt.EventKind) subscription { return sub })
}

func noWait(t *testing.T) {
	t.Helper()
	override(t, &gosched, func() {})
	override(t, &vTaskDelay, func(uint32) {})
}

func advancingClock(t *testing.T, step int32) {
	t.Helper()
	var now int32
	override(t, &nowMs, func() int32 {
		now += step
		return now
	})
}

func codeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

func TestHostBindingDefaults(t *testing.T) {
	if abi() != glueABIVersion {
		t.Error("abi default mismatch")
	}
	if enable() != codeUnsupport || disable() != codeUnsupport ||
		setVolume(1) != codeUnsupport || passthrough(1) != codeUnsupport ||
		getPlayStatus() != codeUnsupport {
		t.Error("control defaults wrong")
	}
	if connected() != 0 {
		t.Error("connected default nonzero")
	}
	if nowMs() == 0 {
		t.Error("nowMs default returned 0")
	}
	vTaskDelay(0)
	gosched()
}

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	for code, want := range map[int32]error{
		codeTimeout:    ErrTimeout,
		codeInitFailed: ErrInitFailed,
		codeUnsupport:  ErrUnsupported,
	} {
		if got := errOf(code); !errors.Is(got, want) {
			t.Errorf("errOf(%#x) = %v, want %v", code, got, want)
		}
	}
	if got := errOf(0x102); codeOf(got) != 0x102 {
		t.Fatalf("errOf = %v", got)
	}
}

func TestEnable(t *testing.T) {
	initSentinels()
	override(t, &abi, func() int32 { return 99 })
	if err := Enable(); err != ErrGlueABI {
		t.Fatalf("Enable(abi) = %v", err)
	}
	override(t, &abi, func() int32 { return glueABIVersion })
	override(t, &btReady, func() bool { return false })
	if err := Enable(); err != ErrNotReady {
		t.Fatalf("Enable(not ready) = %v", err)
	}
	t.Run("enable error", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0x103 })
		if err := Enable(); codeOf(err) != 0x103 || !sub.closed {
			t.Fatalf("Enable = %v closed=%v", err, sub.closed)
		}
	})
	t.Run("overflow, foreign, already initialized", func(t *testing.T) {
		sub := newFakeSub(
			bt.Event{Kind: int32(bt.EvOverflow)},
			bt.Event{Kind: 999},
			bt.Event{Kind: int32(EvProfState), Status: 1},
		)
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); err != nil || !sub.closed {
			t.Fatalf("Enable = %v closed=%v", err, sub.closed)
		}
	})
	t.Run("init success", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvProfState), Status: 0})
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); err != nil {
			t.Fatalf("Enable = %v", err)
		}
	})
	t.Run("init failed", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvProfState), Status: 2})
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); err != ErrInitFailed {
			t.Fatalf("Enable = %v, want ErrInitFailed", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); err != ErrTimeout {
			t.Fatalf("Enable = %v, want ErrTimeout", err)
		}
	})
}

func TestDisable(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := Disable(); err != ErrNotReady {
		t.Fatalf("Disable(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	override(t, &disable, func() int32 { return 0 })
	if err := Disable(); err != nil {
		t.Fatalf("Disable = %v", err)
	}
	override(t, &disable, func() int32 { return 0x103 })
	if err := Disable(); codeOf(err) != 0x103 {
		t.Fatalf("Disable error = %v", err)
	}
}

func TestConnect(t *testing.T) {
	initSentinels()
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	override(t, &btReady, func() bool { return false })
	if err := Connect(addr, 100); err != ErrNotReady {
		t.Fatalf("Connect(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	t.Run("already connected", func(t *testing.T) {
		override(t, &connected, func() int32 { return 1 })
		if err := Connect(addr, 100); err != nil {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("connected event", func(t *testing.T) {
		override(t, &connected, func() int32 { return 0 })
		sub := newFakeSub(bt.Event{Kind: int32(EvAvrcConn), Aux: 1, Addr: addr})
		readyBT(t, sub)
		noWait(t)
		if err := Connect(addr, 100); err != nil || !sub.closed {
			t.Fatalf("Connect = %v closed=%v", err, sub.closed)
		}
	})
	t.Run("other peer skipped then ours", func(t *testing.T) {
		override(t, &connected, func() int32 { return 0 })
		sub := newFakeSub(
			bt.Event{Kind: int32(EvAvrcConn), Aux: 1, Addr: [6]uint8{9, 9, 9, 9, 9, 9}},
			bt.Event{Kind: int32(EvAvrcConn), Aux: 1, Addr: addr},
		)
		readyBT(t, sub)
		noWait(t)
		if err := Connect(addr, 100); err != nil {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("disconnected while waiting", func(t *testing.T) {
		override(t, &connected, func() int32 { return 0 })
		sub := newFakeSub(bt.Event{Kind: int32(EvAvrcConn), Aux: 0})
		readyBT(t, sub)
		noWait(t)
		if err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v, want 0x103", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		override(t, &connected, func() int32 { return 0 })
		sub := newFakeSub()
		readyBT(t, sub)
		noWait(t)
		advancingClock(t, 60)
		if err := Connect(addr, 50); err != ErrTimeout {
			t.Fatalf("Connect = %v, want ErrTimeout", err)
		}
	})
}

func TestSetVolume(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := SetVolume(10); err != ErrNotReady {
		t.Fatalf("SetVolume(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	var got int32
	override(t, &setVolume, func(v int32) int32 { got = v; return 0 })
	if err := SetVolume(77); err != nil || got != 77 {
		t.Fatalf("SetVolume = %v got=%d", err, got)
	}
	override(t, &setVolume, func(v int32) int32 { return 0x103 })
	if err := SetVolume(1); codeOf(err) != 0x103 {
		t.Fatalf("SetVolume error = %v", err)
	}
}

func TestTransport(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		name string
		fn   func() error
		key  int32
	}{
		{"Play", Play, keyPlay},
		{"Pause", Pause, keyPause},
		{"Next", Next, keyNext},
		{"Prev", Prev, keyPrev},
		{"Stop", Stop, keyStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			override(t, &btReady, func() bool { return true })
			var got int32
			override(t, &passthrough, func(k int32) int32 { got = k; return 0 })
			if err := tc.fn(); err != nil || got != tc.key {
				t.Fatalf("%s = %v key=%#x, want %#x", tc.name, err, got, tc.key)
			}
			override(t, &passthrough, func(k int32) int32 { return 0x103 })
			if err := tc.fn(); codeOf(err) != 0x103 {
				t.Fatalf("%s error = %v", tc.name, err)
			}
		})
	}
}

func TestGetPlayStatus(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return true })
	override(t, &getPlayStatus, func() int32 { return 0 })
	if err := GetPlayStatus(); err != nil {
		t.Fatalf("GetPlayStatus = %v", err)
	}
	override(t, &getPlayStatus, func() int32 { return 0x103 })
	if err := GetPlayStatus(); codeOf(err) != 0x103 {
		t.Fatalf("GetPlayStatus error = %v", err)
	}
}

func TestIsConnected(t *testing.T) {
	initSentinels()
	override(t, &connected, func() int32 { return 1 })
	if !IsConnected() {
		t.Fatal("IsConnected = false")
	}
	override(t, &connected, func() int32 { return 0 })
	if IsConnected() {
		t.Fatal("IsConnected = true")
	}
}
