// Host-build state-machine tests for a2dpsrc: the stub bindings are function
// values and the bt readiness/subscribe seams are indirections, so each test
// scripts a fake stack and drives the real control paths.
package a2dpsrc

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

// fakeSub feeds scripted events through Next and reports ErrTimeout when
// empty.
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
	var u1, u2 uint32
	if enable() != codeUnsupport || disable() != codeUnsupport ||
		connect(&b[0]) != codeUnsupport || disconnect(1) != codeUnsupport ||
		mediaCtrl(1, 1) != codeUnsupport || setPrefMCC(1, 44100, 2, 2, 53) != codeUnsupport ||
		volumeSet(1) != codeUnsupport {
		t.Error("control defaults wrong")
	}
	if write(&b[0], 1) != 0 || stats(&u1, &u2, &u1, &u2) != 0 {
		t.Error("data defaults wrong")
	}
	if nowMs() == 0 {
		t.Error("nowMs default returned 0")
	}
	vTaskDelay(0)
	gosched()
	arenaStats(&u1, &u2)
	if u1 != 0 || u2 != 0 {
		t.Error("arenaStats default wrong")
	}
}

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	if got := errOf(0x102); codeOf(got) != 0x102 {
		t.Fatalf("errOf = %v", got)
	}
}

func TestEnable(t *testing.T) {
	initSentinels()
	override(t, &abi, func() int32 { return 99 })
	if err := Enable(); err != ErrGlueABI {
		t.Fatalf("Enable(abi mismatch) = %v", err)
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
	t.Run("init status failure", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvProfState), Status: 0})
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); err != nil {
			t.Fatalf("Enable(status 0) = %v, want nil", err)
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
	if _, err := Connect(addr, 100); err != ErrNotReady {
		t.Fatalf("Connect(not ready) = %v", err)
	}
	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &connect, func(a *uint8) int32 { return 0x103 })
		if _, err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("connected", func(t *testing.T) {
		var gotAddr [6]uint8
		override(t, &connect, func(a *uint8) int32 {
			copy(gotAddr[:], unsafe.Slice(a, 6))
			return 0
		})
		sub := newFakeSub(
			bt.Event{Kind: int32(bt.EvOverflow)},
			bt.Event{Kind: int32(EvConnected), Handle: 0x55},
		)
		readyBT(t, sub)
		h, err := Connect(addr, 100)
		if err != nil || h != 0x55 || gotAddr != addr || !sub.closed {
			t.Fatalf("Connect = %#x, %v addr=%v closed=%v", h, err, gotAddr, sub.closed)
		}
	})
	t.Run("disconnected during wait", func(t *testing.T) {
		readyBT(t, newFakeSub(bt.Event{Kind: int32(EvDisconnected), Status: 3}))
		override(t, &connect, func(a *uint8) int32 { return 0 })
		if _, err := Connect(addr, 100); codeOf(err) != 3 {
			t.Fatalf("Connect = %v, want status 3", err)
		}
	})
	t.Run("normal disconnect is still a failed connect", func(t *testing.T) {
		readyBT(t, newFakeSub(bt.Event{Kind: int32(EvDisconnected), Status: 0}))
		override(t, &connect, func(a *uint8) int32 { return 0 })
		if h, err := Connect(addr, 100); err == nil || h != 0 {
			t.Fatalf("Connect = %#x, %v; want error", h, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &connect, func(a *uint8) int32 { return 0 })
		if _, err := Connect(addr, 100); err != ErrTimeout {
			t.Fatalf("Connect = %v, want ErrTimeout", err)
		}
	})
}

func TestDisconnect(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := Disconnect(1, 100); err != ErrNotReady {
		t.Fatalf("Disconnect(not ready) = %v", err)
	}
	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &disconnect, func(conn uint32) int32 { return 0x103 })
		if err := Disconnect(1, 100); codeOf(err) != 0x103 {
			t.Fatalf("Disconnect = %v", err)
		}
	})
	t.Run("confirmed", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvDisconnected)})
		readyBT(t, sub)
		var gotConn uint32
		override(t, &disconnect, func(conn uint32) int32 { gotConn = conn; return 0 })
		if err := Disconnect(7, 100); err != nil || gotConn != 7 || !sub.closed {
			t.Fatalf("Disconnect = %v conn=%d closed=%v", err, gotConn, sub.closed)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &disconnect, func(conn uint32) int32 { return 0 })
		if err := Disconnect(7, 100); err != ErrTimeout {
			t.Fatalf("Disconnect = %v, want ErrTimeout", err)
		}
	})
}

func TestSetConfig(t *testing.T) {
	initSentinels()
	if err := SetConfig(1, 22050, 2); codeOf(err) != 0x102 {
		t.Fatalf("SetConfig(bad rate) = %v", err)
	}
	if err := SetConfig(1, 44100, 3); codeOf(err) != 0x102 {
		t.Fatalf("SetConfig(bad channels) = %v", err)
	}
	override(t, &btReady, func() bool { return false })
	if err := SetConfig(1, 44100, 2); err != ErrNotReady {
		t.Fatalf("SetConfig(not ready) = %v", err)
	}
	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &setPrefMCC, func(conn uint32, rateHz, channels, minBP, maxBP int32) int32 { return 0x103 })
		if err := SetConfig(1, 44100, 2); codeOf(err) != 0x103 {
			t.Fatalf("SetConfig = %v", err)
		}
	})
	t.Run("success skips foreign", func(t *testing.T) {
		sub := newFakeSub(
			bt.Event{Kind: int32(bt.EvOverflow)},
			bt.Event{Kind: 999},
			bt.Event{Kind: int32(EvSetCfg), Status: 0},
		)
		readyBT(t, sub)
		var gotConn uint32
		var gotRate, gotCh, gotMinBP, gotMaxBP int32
		override(t, &setPrefMCC, func(conn uint32, rateHz, channels, minBP, maxBP int32) int32 {
			gotConn, gotRate, gotCh, gotMinBP, gotMaxBP = conn, rateHz, channels, minBP, maxBP
			return 0
		})
		if err := SetConfig(4, 48000, 1); err != nil || gotConn != 4 || gotRate != 48000 || gotCh != 1 ||
			gotMinBP != sbcMinBitpool || gotMaxBP != sbcMaxBitpool {
			t.Fatalf("SetConfig = %v args %d/%d/%d bp %d..%d", err, gotConn, gotRate, gotCh, gotMinBP, gotMaxBP)
		}
	})
	t.Run("status failure", func(t *testing.T) {
		readyBT(t, newFakeSub(bt.Event{Kind: int32(EvSetCfg), Status: 2}))
		override(t, &setPrefMCC, func(conn uint32, rateHz, channels, minBP, maxBP int32) int32 { return 0 })
		if err := SetConfig(1, 44100, 2); codeOf(err) != 2 {
			t.Fatalf("SetConfig = %v, want status 2", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &setPrefMCC, func(conn uint32, rateHz, channels, minBP, maxBP int32) int32 { return 0 })
		if err := SetConfig(1, 44100, 2); err != ErrTimeout {
			t.Fatalf("SetConfig = %v, want ErrTimeout", err)
		}
	})
}

func TestMediaHandshake(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := MediaStart(1, 100); err != ErrNotReady {
		t.Fatalf("MediaStart(not ready) = %v", err)
	}
	if err := MediaSuspend(1, 100); err != ErrNotReady {
		t.Fatalf("MediaSuspend(not ready) = %v", err)
	}
	override(t, &vTaskDelay, func(uint32) {})
	override(t, &gosched, func() {})

	t.Run("submit error", func(t *testing.T) {
		readyBT(t, newFakeSub())
		override(t, &mediaCtrl, func(conn uint32, ctrl int32) int32 { return 0x103 })
		if err := MediaStart(1, 100); codeOf(err) != 0x103 {
			t.Fatalf("MediaStart = %v", err)
		}
	})
	t.Run("busy then success", func(t *testing.T) {
		sub := newFakeSub(
			bt.Event{Kind: int32(EvMediaAck), Aux: mediaCheckRdy, Status: 2}, // busy
			bt.Event{Kind: 999}, // foreign ack
			bt.Event{Kind: int32(EvMediaAck), Aux: mediaCheckRdy, Status: 0},
			bt.Event{Kind: int32(EvMediaAck), Aux: mediaStartCmd, Status: 0},
		)
		readyBT(t, sub)
		var cmds []int32
		override(t, &mediaCtrl, func(conn uint32, ctrl int32) int32 {
			cmds = append(cmds, ctrl)
			return 0
		})
		if err := MediaStart(1, 100); err != nil {
			t.Fatalf("MediaStart = %v", err)
		}
		want := []int32{mediaCheckRdy, mediaCheckRdy, mediaStartCmd}
		if len(cmds) != len(want) {
			t.Fatalf("mediaCtrl cmds = %v, want %v", cmds, want)
		}
		for i := range want {
			if cmds[i] != want[i] {
				t.Fatalf("mediaCtrl cmds = %v, want %v", cmds, want)
			}
		}
	})
	t.Run("suspend ack failure", func(t *testing.T) {
		readyBT(t, newFakeSub(bt.Event{Kind: int32(EvMediaAck), Aux: mediaSuspendCmd, Status: 1}))
		override(t, &mediaCtrl, func(conn uint32, ctrl int32) int32 { return 0 })
		if err := MediaSuspend(1, 100); codeOf(err) != 1 {
			t.Fatalf("MediaSuspend = %v, want status 1", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		clock := int32(0)
		override(t, &nowMs, func() int32 {
			clock += 10000
			return clock
		})
		readyBT(t, newFakeSub())
		override(t, &mediaCtrl, func(conn uint32, ctrl int32) int32 { return 0 })
		if err := MediaSuspend(1, 100); err != ErrTimeout {
			t.Fatalf("MediaSuspend = %v, want ErrTimeout", err)
		}
	})
}

func TestAudioPathBindings(t *testing.T) {
	initSentinels()
	var gotData []byte
	var gotN int32
	override(t, &write, func(pcm *uint8, n int32) int32 {
		gotN = n
		gotData = append([]byte{}, unsafe.Slice(pcm, int(n))...)
		return 42
	})
	if n := Write([]byte{1, 2, 3}); n != 42 || gotN != 3 || len(gotData) != 3 || gotData[0] != 1 {
		t.Fatalf("Write = %d n=%d data=%v", n, gotN, gotData)
	}

	override(t, &stats, func(requested, delivered, silence, pushDrop *uint32) int32 {
		*requested, *delivered, *silence, *pushDrop = 10, 8, 2, 1
		return 0
	})
	r, d, s, p := Stats()
	if r != 10 || d != 8 || s != 2 || p != 1 {
		t.Fatalf("Stats = %d/%d/%d/%d", r, d, s, p)
	}

	override(t, &arenaStats, func(used, total *uint32) {
		*used, *total = 100, 200
	})
	u, tot := ArenaStats()
	if u != 100 || tot != 200 {
		t.Fatalf("ArenaStats = %d/%d", u, tot)
	}
}

func TestSetVolume(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := SetVolume(10); err != ErrNotReady {
		t.Fatalf("SetVolume(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	var got int32 = -1
	override(t, &volumeSet, func(volume int32) int32 { got = volume; return 0 })
	if err := SetVolume(100); err != nil || got != 100 {
		t.Fatalf("SetVolume = %v vol=%d", err, got)
	}
	override(t, &volumeSet, func(volume int32) int32 { return 0x103 })
	if err := SetVolume(100); codeOf(err) != 0x103 {
		t.Fatalf("SetVolume error = %v", err)
	}
}

func TestBoundAndWaitHelpers(t *testing.T) {
	if got := bound(100); got != 100 {
		t.Fatalf("bound(100) = %d", got)
	}
	if got := bound(0); got != pollQuantumMs {
		t.Fatalf("bound(0) = %d", got)
	}
	if got := bound(-5); got != pollQuantumMs {
		t.Fatalf("bound(-5) = %d", got)
	}

	// waitEvent skips overflow records and returns the first real event.
	sub := newFakeSub(
		bt.Event{Kind: int32(bt.EvOverflow)},
		bt.Event{Kind: int32(EvVolume), Aux: 7},
	)
	ev, err := waitEvent(sub, 100)
	if err != nil || ev.Kind != int32(EvVolume) || ev.Aux != 7 {
		t.Fatalf("waitEvent = %+v, %v", ev, err)
	}
	if len(sub.nextArg) == 0 || sub.nextArg[0] != 100 {
		t.Fatalf("Next arg = %v, want 100", sub.nextArg)
	}
	if _, err := waitEvent(newFakeSub(), 50); !errors.Is(err, ErrTimeout) {
		t.Fatalf("waitEvent timeout = %v", err)
	}

	// pollRest yields and delays.
	delays, scheds := 0, 0
	override(t, &gosched, func() { scheds++ })
	override(t, &vTaskDelay, func(uint32) { delays++ })
	pollRest()
	if scheds != 1 || delays != 1 {
		t.Fatalf("pollRest calls = sched %d delay %d", scheds, delays)
	}
}
