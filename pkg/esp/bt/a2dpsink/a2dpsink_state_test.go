package a2dpsink

import (
	"errors"
	"testing"
	"unsafe"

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
	var b [8]uint8
	var u1, u2, u3 uint32
	if enable() != codeUnsupport || disable() != codeUnsupport ||
		connect(&b[0]) != codeUnsupport || disconnect(&b[0]) != codeUnsupport {
		t.Error("control defaults wrong")
	}
	if read(&b[0], 1) != 0 || stats(&u1, &u2, &u3) != 0 {
		t.Error("data defaults wrong")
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
		codeTimeout:   ErrTimeout,
		codeUnsupport: ErrUnsupported,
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
	t.Run("overflow and foreign kind skipped", func(t *testing.T) {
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
	t.Run("deinit status is failure", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvProfState), Status: 0})
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); codeOf(err) != 0x103 {
			t.Fatalf("Enable(status 0) = %v, want 0x103", err)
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
	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &connect, func(a *uint8) int32 { return 0x103 })
		if err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("connected", func(t *testing.T) {
		var gotAddr [6]uint8
		sub := newFakeSub(bt.Event{Kind: int32(EvConnected), Handle: 7})
		readyBT(t, sub)
		noWait(t)
		override(t, &connect, func(a *uint8) int32 {
			for i := 0; i < 6; i++ {
				gotAddr[i] = *(*uint8)(unsafe.Add(unsafe.Pointer(a), i))
			}
			return 0
		})
		if err := Connect(addr, 100); err != nil || !sub.closed {
			t.Fatalf("Connect = %v closed=%v", err, sub.closed)
		}
		if gotAddr != addr {
			t.Fatalf("connect addr = %v, want %v", gotAddr, addr)
		}
	})
	t.Run("disconnected while connecting", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvDisconnected), Status: 1})
		readyBT(t, sub)
		noWait(t)
		override(t, &connect, func(a *uint8) int32 { return 0 })
		if err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v, want 0x103", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		noWait(t)
		advancingClock(t, 60)
		override(t, &connect, func(a *uint8) int32 { return 0 })
		if err := Connect(addr, 50); err != ErrTimeout {
			t.Fatalf("Connect = %v, want ErrTimeout", err)
		}
	})
}

func TestDisconnect(t *testing.T) {
	initSentinels()
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	override(t, &btReady, func() bool { return false })
	if err := Disconnect(addr, 100); err != ErrNotReady {
		t.Fatalf("Disconnect(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &disconnect, func(a *uint8) int32 { return 0x103 })
		if err := Disconnect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Disconnect = %v", err)
		}
	})
	t.Run("disconnected", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvDisconnected)})
		readyBT(t, sub)
		noWait(t)
		override(t, &disconnect, func(a *uint8) int32 { return 0 })
		if err := Disconnect(addr, 100); err != nil || !sub.closed {
			t.Fatalf("Disconnect = %v closed=%v", err, sub.closed)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		noWait(t)
		advancingClock(t, 60)
		override(t, &disconnect, func(a *uint8) int32 { return 0 })
		if err := Disconnect(addr, 50); err != ErrTimeout {
			t.Fatalf("Disconnect = %v, want ErrTimeout", err)
		}
	})
}

func TestRead(t *testing.T) {
	initSentinels()
	if n, err := Read(nil, 0); n != 0 || err != nil {
		t.Fatalf("Read(empty) = %d, %v", n, err)
	}
	t.Run("immediate data", func(t *testing.T) {
		override(t, &read, func(p *uint8, n int32) int32 {
			*(*uint8)(unsafe.Pointer(p)) = 0x5a
			return 4
		})
		buf := make([]byte, 8)
		if n, err := Read(buf, 0); n != 4 || err != nil || buf[0] != 0x5a {
			t.Fatalf("Read = %d, %v buf0=%#x", n, err, buf[0])
		}
	})
	t.Run("non-blocking empty", func(t *testing.T) {
		override(t, &read, func(p *uint8, n int32) int32 { return 0 })
		if n, err := Read(make([]byte, 8), 0); n != 0 || err != nil {
			t.Fatalf("Read = %d, %v", n, err)
		}
	})
	t.Run("wait then data", func(t *testing.T) {
		noWait(t)
		var calls int
		override(t, &read, func(p *uint8, n int32) int32 {
			calls++
			if calls < 2 {
				return 0
			}
			return 3
		})
		if n, err := Read(make([]byte, 8), 100); n != 3 || err != nil {
			t.Fatalf("Read = %d, %v", n, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		noWait(t)
		advancingClock(t, 60)
		override(t, &read, func(p *uint8, n int32) int32 { return 0 })
		if n, err := Read(make([]byte, 8), 50); n != 0 || err != ErrTimeout {
			t.Fatalf("Read = %d, %v, want ErrTimeout", n, err)
		}
	})
}

func TestStats(t *testing.T) {
	override(t, &stats, func(r, d, x *uint32) int32 {
		*r, *d, *x = 100, 80, 20
		return 0
	})
	r, d, x := Stats()
	if r != 100 || d != 80 || x != 20 {
		t.Fatalf("Stats = %d/%d/%d", r, d, x)
	}
}
