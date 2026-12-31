package hfpclient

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
	ch     chan bt.Event
	closed bool
	err    error
}

func newFakeSub(events ...bt.Event) *fakeSub {
	s := &fakeSub{ch: make(chan bt.Event, len(events)+1)}
	for _, ev := range events {
		s.ch <- ev
	}
	return s
}

func (f *fakeSub) Next(timeoutMs int32) (bt.Event, error) {
	if f.err != nil {
		return bt.Event{}, f.err
	}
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

func TestEnable(t *testing.T) {
	initSentinels()
	override(t, &abi, func() int32 { return 99 })
	if err := Enable(); !errors.Is(err, ErrGlueABI) {
		t.Fatalf("Enable(abi) = %v", err)
	}
	override(t, &abi, func() int32 { return glueABIVersion })
	override(t, &btReady, func() bool { return false })
	if err := Enable(); !errors.Is(err, ErrNotReady) {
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
	t.Run("overflow, foreign, already", func(t *testing.T) {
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
		if err := Enable(); !errors.Is(err, ErrInitFailed) {
			t.Fatalf("Enable = %v, want ErrInitFailed", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &enable, func() int32 { return 0 })
		if err := Enable(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Enable = %v, want ErrTimeout", err)
		}
	})
}

func TestDisable(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := Disable(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Disable(not ready) = %v", err)
	}
	t.Run("disable error", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &disable, func() int32 { return 0x103 })
		if err := Disable(); codeOf(err) != 0x103 || !sub.closed {
			t.Fatalf("Disable = %v", err)
		}
	})
	for _, st := range []int32{3, 4} {
		t.Run("deinit success", func(t *testing.T) {
			sub := newFakeSub(
				bt.Event{Kind: int32(bt.EvOverflow)},
				bt.Event{Kind: 999},
				bt.Event{Kind: int32(EvProfState), Status: st},
			)
			readyBT(t, sub)
			override(t, &disable, func() int32 { return 0 })
			if err := Disable(); err != nil {
				t.Fatalf("Disable(%d) = %v", st, err)
			}
		})
	}
	t.Run("deinit failed", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvProfState), Status: 5})
		readyBT(t, sub)
		override(t, &disable, func() int32 { return 0 })
		if err := Disable(); !errors.Is(err, ErrDeinitFailed) {
			t.Fatalf("Disable = %v, want ErrDeinitFailed", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &disable, func() int32 { return 0 })
		if err := Disable(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Disable = %v", err)
		}
	})
}

func TestIsConnected(t *testing.T) {
	initSentinels()
	override(t, &connected, func() int32 { return 0 })
	if IsConnected() {
		t.Fatal("IsConnected = true for 0")
	}
	override(t, &connected, func() int32 { return 1 })
	if !IsConnected() {
		t.Fatal("IsConnected = false for 1")
	}
}

func TestConnect(t *testing.T) {
	initSentinels()
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	other := [6]uint8{9, 9, 9, 9, 9, 9}
	override(t, &btReady, func() bool { return false })
	if err := Connect(addr, 100); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Connect(not ready) = %v", err)
	}
	t.Run("command error", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &connect, func(*uint8) int32 { return 0x103 })
		if err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("slc connected", func(t *testing.T) {
		noWait(t)
		sub := newFakeSub(
			bt.Event{Kind: int32(EvConnState), Status: 3, Addr: other},
			bt.Event{Kind: int32(EvConnState), Status: 1, Addr: addr},
			bt.Event{Kind: int32(EvConnState), Status: 3, Addr: addr},
		)
		readyBT(t, sub)
		override(t, &connect, func(*uint8) int32 { return 0 })
		if err := Connect(addr, 100); err != nil {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("disconnected", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvConnState), Status: 0, Addr: addr})
		readyBT(t, sub)
		override(t, &connect, func(*uint8) int32 { return 0 })
		if err := Connect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Connect = %v", err)
		}
	})
	t.Run("zero addr, nonmatching kind, timeout", func(t *testing.T) {
		noWait(t)
		advancingClock(t, 100)
		sub := newFakeSub(
			bt.Event{Kind: 999},
			bt.Event{Kind: int32(EvConnState), Status: 3, Addr: other},
		)
		readyBT(t, sub)
		override(t, &connect, func(*uint8) int32 { return 0 })
		if err := Connect([6]uint8{}, 10); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Connect zero = %v", err)
		}
		sub = newFakeSub(bt.Event{Kind: int32(EvConnState), Status: 3, Addr: other})
		readyBT(t, sub)
		if err := Connect([6]uint8{}, 100); err != nil {
			t.Fatalf("Connect zero accept = %v", err)
		}
	})
	t.Run("sub error", func(t *testing.T) {
		noWait(t)
		advancingClock(t, 100)
		sub := newFakeSub()
		sub.err = errors.New("next failed")
		readyBT(t, sub)
		override(t, &connect, func(*uint8) int32 { return 0 })
		if err := Connect(addr, 10); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Connect sub error = %v", err)
		}
	})
}

func TestDisconnect(t *testing.T) {
	initSentinels()
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	other := [6]uint8{9, 9, 9, 9, 9, 9}
	override(t, &btReady, func() bool { return false })
	if err := Disconnect(addr, 100); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Disconnect(not ready) = %v", err)
	}
	noWait(t)
	t.Run("error", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &disconnect, func(*uint8) int32 { return 0x103 })
		if err := Disconnect(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("Disconnect = %v", err)
		}
	})
	t.Run("success", func(t *testing.T) {
		sub := newFakeSub(
			bt.Event{Kind: 999},
			bt.Event{Kind: int32(EvConnState), Status: 0, Addr: other},
			bt.Event{Kind: int32(EvConnState), Status: 3, Addr: addr},
			bt.Event{Kind: int32(EvConnState), Status: 0, Addr: addr},
		)
		readyBT(t, sub)
		override(t, &disconnect, func(*uint8) int32 { return 0 })
		if err := Disconnect(addr, 100); err != nil {
			t.Fatalf("Disconnect = %v", err)
		}
	})
	t.Run("zero addr timeout", func(t *testing.T) {
		advancingClock(t, 100)
		sub := newFakeSub(bt.Event{Kind: int32(EvConnState), Status: 3, Addr: other})
		readyBT(t, sub)
		override(t, &disconnect, func(*uint8) int32 { return 0 })
		if err := Disconnect([6]uint8{}, 10); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Disconnect = %v", err)
		}
		sub = newFakeSub(bt.Event{Kind: int32(EvConnState), Status: 0, Addr: other})
		readyBT(t, sub)
		if err := Disconnect([6]uint8{}, 10); err != nil {
			t.Fatalf("Disconnect zero = %v", err)
		}
	})
}

func TestAudio(t *testing.T) {
	initSentinels()
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	other := [6]uint8{9, 9, 9, 9, 9, 9}
	override(t, &btReady, func() bool { return false })
	if err := ConnectAudio(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Fatalf("ConnectAudio(not ready) = %v", err)
	}
	if err := DisconnectAudio(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Fatalf("DisconnectAudio(not ready) = %v", err)
	}
	noWait(t)
	t.Run("connect errors and success", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &connectAudio, func(*uint8) int32 { return 0x103 })
		if err := ConnectAudio(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("ConnectAudio = %v", err)
		}
	})
	for _, st := range []int32{2, 3} {
		t.Run("connected", func(t *testing.T) {
			sub := newFakeSub(
				bt.Event{Kind: 999},
				bt.Event{Kind: int32(EvAudioState), Status: st, Addr: other},
				bt.Event{Kind: int32(EvAudioState), Status: st, Addr: addr},
			)
			readyBT(t, sub)
			override(t, &connectAudio, func(*uint8) int32 { return 0 })
			if err := ConnectAudio(addr, 100); err != nil {
				t.Fatalf("ConnectAudio(%d) = %v", st, err)
			}
		})
	}
	t.Run("audio disconnected error", func(t *testing.T) {
		sub := newFakeSub(bt.Event{Kind: int32(EvAudioState), Status: 0, Addr: addr})
		readyBT(t, sub)
		override(t, &connectAudio, func(*uint8) int32 { return 0 })
		if err := ConnectAudio(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("ConnectAudio = %v", err)
		}
	})
	t.Run("connect timeout and zero addr", func(t *testing.T) {
		advancingClock(t, 100)
		sub := newFakeSub(bt.Event{Kind: int32(EvAudioState), Status: 2, Addr: other})
		readyBT(t, sub)
		override(t, &connectAudio, func(*uint8) int32 { return 0 })
		if err := ConnectAudio(addr, 10); !errors.Is(err, ErrTimeout) {
			t.Fatalf("ConnectAudio timeout = %v", err)
		}
		sub = newFakeSub(bt.Event{Kind: int32(EvAudioState), Status: 2, Addr: other})
		readyBT(t, sub)
		if err := ConnectAudio([6]uint8{}, 100); err != nil {
			t.Fatalf("ConnectAudio zero = %v", err)
		}
	})
	t.Run("disconnect", func(t *testing.T) {
		sub := newFakeSub()
		readyBT(t, sub)
		override(t, &disconnectAudio, func(*uint8) int32 { return 0x103 })
		if err := DisconnectAudio(addr, 100); codeOf(err) != 0x103 {
			t.Fatalf("DisconnectAudio = %v", err)
		}
		sub = newFakeSub(
			bt.Event{Kind: 999},
			bt.Event{Kind: int32(EvAudioState), Status: 0, Addr: other},
			bt.Event{Kind: int32(EvAudioState), Status: 2, Addr: addr},
			bt.Event{Kind: int32(EvAudioState), Status: 0, Addr: addr},
		)
		readyBT(t, sub)
		override(t, &disconnectAudio, func(*uint8) int32 { return 0 })
		if err := DisconnectAudio(addr, 100); err != nil {
			t.Fatalf("DisconnectAudio = %v", err)
		}
		advancingClock(t, 100)
		sub = newFakeSub(bt.Event{Kind: int32(EvAudioState), Status: 2, Addr: other})
		readyBT(t, sub)
		if err := DisconnectAudio([6]uint8{}, 10); !errors.Is(err, ErrTimeout) {
			t.Fatalf("DisconnectAudio timeout = %v", err)
		}
		sub = newFakeSub(bt.Event{Kind: int32(EvAudioState), Status: 0, Addr: other})
		readyBT(t, sub)
		if err := DisconnectAudio([6]uint8{}, 10); err != nil {
			t.Fatalf("DisconnectAudio zero = %v", err)
		}
	})
}

func TestCommands(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return true })
	override(t, &answer, func() int32 { return 0 })
	override(t, &reject, func() int32 { return 0 })
	override(t, &dial, func(p *uint8) int32 { return 0 })
	override(t, &dialMemory, func(int32) int32 { return 0 })
	override(t, &sendCHLD, func(cmd, idx int32) int32 { return 0 })
	override(t, &sendBTRH, func(int32) int32 { return 0 })
	override(t, &setVolume, func(target, volume int32) int32 { return 0 })
	override(t, &startVR, func() int32 { return 0 })
	override(t, &stopVR, func() int32 { return 0 })
	override(t, &queryCalls, func() int32 { return 0 })
	override(t, &queryOperator, func() int32 { return 0 })
	override(t, &retrieveSubscriber, func() int32 { return 0 })
	override(t, &sendDTMF, func(int32) int32 { return 0 })
	override(t, &sendNREC, func() int32 { return 0 })
	override(t, &requestLastVoiceTag, func() int32 { return 0 })

	if err := Answer(); err != nil {
		t.Fatal(err)
	}
	if err := Reject(); err != nil {
		t.Fatal(err)
	}
	if err := StartVoiceRecognition(); err != nil {
		t.Fatal(err)
	}
	if err := StopVoiceRecognition(); err != nil {
		t.Fatal(err)
	}
	if err := QueryCurrentCalls(); err != nil {
		t.Fatal(err)
	}
	if err := QueryOperator(); err != nil {
		t.Fatal(err)
	}
	if err := RetrieveSubscriberInfo(); err != nil {
		t.Fatal(err)
	}
	if err := SendNREC(); err != nil {
		t.Fatal(err)
	}
	if err := RequestLastVoiceTag(); err != nil {
		t.Fatal(err)
	}
	if err := Dial("123"); err != nil {
		t.Fatal(err)
	}
	if err := DialMemory(2); err != nil {
		t.Fatal(err)
	}
	if err := SendCHLD(2, 1); err != nil {
		t.Fatal(err)
	}
	if err := SendBTRH(1); err != nil {
		t.Fatal(err)
	}
	if err := SetVolume(1, 15); err != nil {
		t.Fatal(err)
	}
	for _, code := range []byte{'0', '9', '*', '#'} {
		if err := SendDTMF(code); err != nil {
			t.Fatalf("SendDTMF(%q) = %v", code, err)
		}
	}

	// Argument validation.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"dial empty", Dial("")},
		{"dial long", Dial(string(make([]byte, 33)))},
		{"dial nul", Dial("12\x003")},
		{"dial memory", DialMemory(-1)},
		{"chld cmd low", SendCHLD(-1, 0)},
		{"chld cmd high", SendCHLD(7, 0)},
		{"chld idx", SendCHLD(0, -1)},
		{"btrh low", SendBTRH(-1)},
		{"btrh high", SendBTRH(3)},
		{"volume target", SetVolume(2, 0)},
		{"volume low", SetVolume(0, -1)},
		{"volume high", SetVolume(0, 16)},
		{"dtmf", SendDTMF('x')},
	} {
		if !errors.Is(tc.err, ErrInvalidArg) {
			t.Errorf("%s = %v, want ErrInvalidArg", tc.name, tc.err)
		}
	}

	// Raw C error forwarding.
	override(t, &answer, func() int32 { return 0x105 })
	if codeOf(Answer()) != 0x105 {
		t.Error("Answer raw error not forwarded")
	}
	override(t, &reject, func() int32 { return 0x105 })
	if codeOf(Reject()) != 0x105 {
		t.Error("Reject raw error not forwarded")
	}
	override(t, &dial, func(*uint8) int32 { return 0x105 })
	if codeOf(Dial("1")) != 0x105 {
		t.Error("Dial raw error not forwarded")
	}
	override(t, &dialMemory, func(int32) int32 { return 0x105 })
	if codeOf(DialMemory(1)) != 0x105 {
		t.Error("DialMemory raw error not forwarded")
	}
	override(t, &sendCHLD, func(int32, int32) int32 { return 0x105 })
	if codeOf(SendCHLD(0, 0)) != 0x105 {
		t.Error("SendCHLD raw error not forwarded")
	}
	override(t, &sendBTRH, func(int32) int32 { return 0x105 })
	if codeOf(SendBTRH(0)) != 0x105 {
		t.Error("SendBTRH raw error not forwarded")
	}
	override(t, &setVolume, func(int32, int32) int32 { return 0x105 })
	if codeOf(SetVolume(0, 0)) != 0x105 {
		t.Error("SetVolume raw error not forwarded")
	}
	override(t, &startVR, func() int32 { return 0x105 })
	if codeOf(StartVoiceRecognition()) != 0x105 {
		t.Error("StartVR raw error not forwarded")
	}
	override(t, &stopVR, func() int32 { return 0x105 })
	if codeOf(StopVoiceRecognition()) != 0x105 {
		t.Error("StopVR raw error not forwarded")
	}
	override(t, &queryCalls, func() int32 { return 0x105 })
	if codeOf(QueryCurrentCalls()) != 0x105 {
		t.Error("QueryCurrentCalls raw error not forwarded")
	}
	override(t, &queryOperator, func() int32 { return 0x105 })
	if codeOf(QueryOperator()) != 0x105 {
		t.Error("QueryOperator raw error not forwarded")
	}
	override(t, &retrieveSubscriber, func() int32 { return 0x105 })
	if codeOf(RetrieveSubscriberInfo()) != 0x105 {
		t.Error("RetrieveSubscriber raw error not forwarded")
	}
	override(t, &sendDTMF, func(int32) int32 { return 0x105 })
	if codeOf(SendDTMF('1')) != 0x105 {
		t.Error("SendDTMF raw error not forwarded")
	}
	override(t, &sendNREC, func() int32 { return 0x105 })
	if codeOf(SendNREC()) != 0x105 {
		t.Error("SendNREC raw error not forwarded")
	}
	override(t, &requestLastVoiceTag, func() int32 { return 0x105 })
	if codeOf(RequestLastVoiceTag()) != 0x105 {
		t.Error("RequestLastVoiceTag raw error not forwarded")
	}
}

func TestDialCopiesNumber(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return true })
	var got string
	override(t, &dial, func(p *uint8) int32 {
		var b []byte
		if p != nil {
			for _, c := range unsafe.Slice(p, 33) {
				if c == 0 {
					break
				}
				b = append(b, c)
			}
		}
		got = string(b)
		return 0
	})
	if err := Dial("+123"); err != nil || got != "+123" {
		t.Fatalf("Dial: got %q err %v", got, err)
	}
}

func TestLastText(t *testing.T) {
	override(t, &lastText, func(buf *uint8, cap int32) int32 {
		if buf == nil || cap < 3 {
			return 0
		}
		out := unsafe.Slice(buf, cap)
		out[0] = 'h'
		out[1] = 'i'
		return 2
	})
	if got := LastText(); got != "hi" {
		t.Fatalf("LastText = %q", got)
	}
	override(t, &lastText, func(*uint8, int32) int32 { return 0 })
	if got := LastText(); got != "" {
		t.Fatalf("LastText empty = %q", got)
	}
	override(t, &lastText, func(*uint8, int32) int32 { return -1 })
	if got := LastText(); got != "" {
		t.Fatalf("LastText neg = %q", got)
	}
	override(t, &lastText, func(*uint8, int32) int32 { return 64 })
	if got := LastText(); got != "" {
		t.Fatalf("LastText over = %q", got)
	}
}

func TestBound(t *testing.T) {
	if bound(50) != 50 || bound(0) != pollQuantumMs || bound(-1) != pollQuantumMs {
		t.Fatal("bound mismatch")
	}
}

func TestBundleCommandsNotReadyWhenBTFalse(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := Answer(); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
}

func TestAudioAPI(t *testing.T) {
	initSentinels()
	override(t, &btReady, func() bool { return false })
	if err := StartAudio(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("StartAudio(not ready) = %v", err)
	}
	if err := StopAudio(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("StopAudio(not ready) = %v", err)
	}
	override(t, &btReady, func() bool { return true })
	override(t, &audioStart, func() int32 { return 0 })
	override(t, &audioStop, func() int32 { return 0 })
	override(t, &audioConnected, func() int32 { return 0 })
	override(t, &audioRead, func(buf *uint8, n int32) int32 { return 0 })
	override(t, &audioWrite, func(buf *uint8, n int32) int32 { return 0 })
	override(t, &audioStats, func(rxr, rxd, rxdropped, txq, txs *uint32) int32 {
		*rxr, *rxd, *rxdropped, *txq, *txs = 1, 2, 3, 4, 5
		return 0
	})
	if err := StartAudio(); err != nil {
		t.Fatalf("StartAudio = %v", err)
	}
	if err := StopAudio(); err != nil {
		t.Fatalf("StopAudio = %v", err)
	}
	if AudioConnected() {
		t.Fatal("AudioConnected = true")
	}
	override(t, &audioConnected, func() int32 { return 1 })
	if !AudioConnected() {
		t.Fatal("AudioConnected = false")
	}
	if rx, rxd, drop, q, sent := AudioStats(); rx != 1 || rxd != 2 || drop != 3 || q != 4 || sent != 5 {
		t.Fatalf("AudioStats = %d %d %d %d %d", rx, rxd, drop, q, sent)
	}
	if n, err := ReadAudio(nil, 10); n != 0 || err != nil {
		t.Fatalf("ReadAudio empty = %d, %v", n, err)
	}
	if n, err := WriteAudio(nil); n != 0 || err != nil {
		t.Fatalf("WriteAudio empty = %d, %v", n, err)
	}
	if err := audioError(0); err != nil {
		t.Fatal(err)
	}
	if err := audioError(5); err != nil {
		t.Fatal(err)
	}
	for rc, want := range map[int32]error{
		-codeInvalidArg:      ErrInvalidArg,
		-codeUnsupport:       ErrUnsupported,
		-codeAudioNotStarted: ErrAudioNotStarted,
		-0x103:               ErrAudioNotStarted,
	} {
		if got := audioError(rc); !errors.Is(got, want) {
			t.Errorf("audioError(%d) = %v, want %v", rc, got, want)
		}
	}
	if got := audioError(-0x105); codeOf(got) != 0x105 {
		t.Errorf("audioError raw = %v", got)
	}

	t.Run("start and stop errors", func(t *testing.T) {
		override(t, &audioStart, func() int32 { return 0x105 })
		if err := StartAudio(); codeOf(err) != 0x105 {
			t.Fatalf("StartAudio err = %v", err)
		}
		override(t, &audioStop, func() int32 { return 0x106 })
		if err := StopAudio(); codeOf(err) != 0x106 {
			t.Fatalf("StopAudio err = %v", err)
		}
	})
	t.Run("read nonblocking, timeout, negative error", func(t *testing.T) {
		noWait(t)
		override(t, &audioRead, func(buf *uint8, n int32) int32 { return 0 })
		buf := make([]byte, 4)
		if n, err := ReadAudio(buf, 0); n != 0 || err != nil {
			t.Fatalf("ReadAudio nonblocking = %d, %v", n, err)
		}
		advancingClock(t, 100)
		if n, err := ReadAudio(buf, 10); n != 0 || !errors.Is(err, ErrTimeout) {
			t.Fatalf("ReadAudio timeout = %d, %v", n, err)
		}
		override(t, &audioRead, func(buf *uint8, n int32) int32 { return -codeUnsupport })
		if n, err := ReadAudio(buf, 10); n != 0 || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("ReadAudio err = %d, %v", n, err)
		}
		override(t, &audioRead, func(buf *uint8, n int32) int32 { return -codeAudioNotStarted })
		if n, err := ReadAudio(buf, 10); n != 0 || !errors.Is(err, ErrAudioNotStarted) {
			t.Fatalf("ReadAudio not started = %d, %v", n, err)
		}
	})
	t.Run("write success and error", func(t *testing.T) {
		override(t, &audioWrite, func(buf *uint8, n int32) int32 { return n })
		if n, err := WriteAudio([]byte{1, 2, 3}); n != 3 || err != nil {
			t.Fatalf("WriteAudio = %d, %v", n, err)
		}
		override(t, &audioWrite, func(buf *uint8, n int32) int32 { return -codeAudioNotStarted })
		if n, err := WriteAudio([]byte{1}); n != 0 || !errors.Is(err, ErrAudioNotStarted) {
			t.Fatalf("WriteAudio not started = %d, %v", n, err)
		}
		override(t, &audioWrite, func(buf *uint8, n int32) int32 { return -0x106 })
		if n, err := WriteAudio([]byte{1}); n != 0 || codeOf(err) != 0x106 {
			t.Fatalf("WriteAudio raw err = %d, %v", n, err)
		}
	})
}
