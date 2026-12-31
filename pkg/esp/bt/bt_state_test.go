// Host-build state-machine tests for bt: the stub bindings are function
// values, so each test replaces the ones it needs with a scripted fake and
// drives the real lifecycle, SPP, GAP and A2DP paths. The poller is kept
// parked (pollerStarted) so dispatch runs synchronously in the test goroutine.
package bt

import (
	"errors"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestMain(m *testing.M) {
	initSentinels()
	pollerStarted = true // keep Subscribe from spawning the poller goroutine
	os.Exit(m.Run())
}

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func setReadyBT(t *testing.T) {
	t.Helper()
	override(t, &readyBT, func() int32 { return 1 })
}

func advanceClockBT(t *testing.T) {
	t.Helper()
	clock := int32(0)
	override(t, &nowMs, func() uint32 {
		clock += 10000
		return uint32(clock)
	})
}

func codeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

func TestHostBindingDefaults(t *testing.T) {
	cConsoleTrace("x", 0)
	if got := glueABI(); got != glueABIVersion {
		t.Errorf("glueABI = %d, want %d", got, glueABIVersion)
	}
	if initBT() != codeUnsupport || deinitBT() != codeUnsupport || readyBT() != 0 {
		t.Error("lifecycle defaults wrong")
	}
	if diagDump() != 0 || clkDump() != 0 {
		t.Error("dump defaults wrong")
	}
	var a, b, c, d uint32 = 9, 9, 9, 9
	if btStats(&a, &b, &c, &d) != 0 || a != 0 || b != 0 || c != 0 || d != 0 {
		t.Error("btStats default wrong")
	}
	var buf [64]uint8
	if setName(&buf[0], 3) != codeUnsupport || setScanMode(1) != codeUnsupport {
		t.Error("name/scan defaults wrong")
	}
	if sppInit() != codeUnsupport || sppStartSrv(1, &buf[0], 1) != codeUnsupport ||
		sppConnect(1, &buf[0]) != codeUnsupport || sppDisconnect(1) != codeUnsupport {
		t.Error("SPP control defaults wrong")
	}
	if gapStartDiscovery(1, 1) != codeUnsupport || gapCancelDiscovery() != codeUnsupport {
		t.Error("GAP defaults wrong")
	}
	if sppWrite(1, &buf[0], 1) != codeUnsupport || sppRead(1, &buf[0], 1) != 0 {
		t.Error("SPP data defaults wrong")
	}
	if a2dpEnable(1, 2, 3, 4, 5, 6) != codeUnsupport || a2dpDisable() != codeUnsupport ||
		a2dpVolumeSet(1) != codeUnsupport {
		t.Error("A2DP defaults wrong")
	}
	if a2dpStats(&a, &b, &c) != 0 || a != 0 || b != 0 || c != 0 {
		t.Error("a2dpStats default wrong")
	}
	var k, s, aux int32
	var h uint32
	if poll(&k, &s, &h, &aux, &buf[0]) != 0 {
		t.Error("poll default wrong")
	}
	if nowMs() == 0 {
		t.Error("nowMs default returned 0")
	}
	var name [8]byte
	if got := backendName(&name[0], int32(len(name))); got != 4 || string(name[:4]) != "none" {
		t.Errorf("backendName = %d %q", got, name[:4])
	}
	if got := backendName(&name[0], 0); got != 0 {
		t.Errorf("backendName(0) = %d", got)
	}
	if got := backendName(&name[0], 1<<21); got != 0 {
		t.Errorf("backendName(huge) = %d, want 0", got)
	}
	vTaskDelay(0)
	gosched()
}

func TestInitAndDeinit(t *testing.T) {
	override(t, &glueABI, func() int32 { return 99 })
	if err := Init(); err != ErrGlueABI {
		t.Fatalf("Init(abi mismatch) = %v, want ErrGlueABI", err)
	}
	override(t, &glueABI, func() int32 { return glueABIVersion })
	override(t, &initBT, func() int32 { return 0x103 })
	if err := Init(); codeOf(err) != 0x103 {
		t.Fatalf("Init = %v, want 0x103", err)
	}
	override(t, &initBT, func() int32 { return 0 })
	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}

	// Deinit invalidates every tracked connection even on an error.
	c1 := &SPPConn{handle: 1}
	c2 := &SPPConn{handle: 2}
	conns = []*SPPConn{c1, c2}
	t.Cleanup(func() { conns = nil })
	override(t, &deinitBT, func() int32 { return 0x103 })
	if err := Deinit(); codeOf(err) != 0x103 {
		t.Fatalf("Deinit = %v, want 0x103", err)
	}
	if !c1.closed || !c2.closed || len(conns) != 0 {
		t.Fatalf("Deinit left conns: c1=%v c2=%v len=%d", c1.closed, c2.closed, len(conns))
	}
	override(t, &deinitBT, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
}

func TestReadyAndBackend(t *testing.T) {
	if Ready() {
		t.Fatal("Ready() true on stub")
	}
	setReadyBT(t)
	if !Ready() {
		t.Fatal("Ready() false with readyBT=1")
	}
	override(t, &backendName, func(buf *uint8, n int32) int32 { return 0 })
	if got := Backend(); got != "unknown" {
		t.Fatalf("Backend() = %q, want unknown", got)
	}
	override(t, &backendName, func(buf *uint8, n int32) int32 {
		copy(unsafe.Slice(buf, int(n)), "bluedroid")
		return 9
	})
	if got := Backend(); got != "bluedroid" {
		t.Fatalf("Backend() = %q, want bluedroid", got)
	}
}

func TestDebugHelpers(t *testing.T) {
	dumps, clocks := 0, 0
	override(t, &diagDump, func() int32 { dumps++; return 0 })
	override(t, &clkDump, func() int32 { clocks++; return 0 })
	DebugEMS()
	DebugClock()
	if dumps != 1 || clocks != 1 {
		t.Fatalf("dumps=%d clocks=%d", dumps, clocks)
	}
	override(t, &btStats, func(callouts, traps, mallocs, frees *uint32) int32 {
		*callouts, *traps, *mallocs, *frees = 1, 2, 3, 4
		return 0
	})
	a, b, c, d := DebugStats()
	if a != 1 || b != 2 || c != 3 || d != 4 {
		t.Fatalf("DebugStats = %d/%d/%d/%d", a, b, c, d)
	}
}

func TestSetNameAndDiscoverable(t *testing.T) {
	if err := SetName("x"); err != ErrNotReady {
		t.Fatalf("SetName before ready = %v", err)
	}
	if err := SetDiscoverable(true); err != ErrNotReady {
		t.Fatalf("SetDiscoverable before ready = %v", err)
	}
	setReadyBT(t)
	var gotName string
	var gotLen int32
	override(t, &setName, func(name *uint8, n int32) int32 {
		gotLen = n
		gotName = string(unsafe.Slice(name, int(n)))
		return 0
	})
	if err := SetName("llgo-bt"); err != nil {
		t.Fatalf("SetName = %v", err)
	}
	if gotName != "llgo-bt" || gotLen != 7 {
		t.Fatalf("setName got %q len %d", gotName, gotLen)
	}
	long := make([]byte, 300)
	for i := range long {
		long[i] = 'a'
	}
	if err := SetName(string(long)); err != nil {
		t.Fatalf("SetName(long) = %v", err)
	}
	if gotLen != 248 {
		t.Fatalf("setName(long) len = %d, want 248", gotLen)
	}
	override(t, &setName, func(name *uint8, n int32) int32 { return 0x102 })
	if err := SetName("x"); codeOf(err) != 0x102 {
		t.Fatalf("SetName error = %v, want 0x102", err)
	}

	var gotMode int32 = -1
	override(t, &setScanMode, func(mode int32) int32 { gotMode = mode; return 0 })
	if err := SetDiscoverable(true); err != nil || gotMode != 1 {
		t.Fatalf("SetDiscoverable(true) = %v mode=%d", err, gotMode)
	}
	if err := SetDiscoverable(false); err != nil || gotMode != 0 {
		t.Fatalf("SetDiscoverable(false) = %v mode=%d", err, gotMode)
	}
	override(t, &setScanMode, func(mode int32) int32 { return 0x102 })
	if err := SetDiscoverable(true); codeOf(err) != 0x102 {
		t.Fatalf("SetDiscoverable error = %v, want 0x102", err)
	}
}

func TestSPPListen(t *testing.T) {
	if err := SPPListen(SPPOptions{}); err != ErrNotReady {
		t.Fatalf("SPPListen before ready = %v", err)
	}
	setReadyBT(t)
	if err := SPPListen(SPPOptions{SCN: 31}); codeOf(err) != 0x102 {
		t.Fatalf("SPPListen(scn 31) = %v, want wrapped 0x102", err)
	}

	t.Run("sppInit error", func(t *testing.T) {
		override(t, &sppInit, func() int32 { return 0x103 })
		if err := SPPListen(SPPOptions{}); codeOf(err) != 0x103 {
			t.Fatalf("SPPListen = %v, want 0x103", err)
		}
	})
	t.Run("init wait timeout", func(t *testing.T) {
		advanceClockBT(t)
		override(t, &sppInit, func() int32 { return 0 })
		if err := SPPListen(SPPOptions{}); err != ErrTimeout {
			t.Fatalf("SPPListen = %v, want ErrTimeout", err)
		}
	})
	t.Run("init overflow skipped", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvOverflow)})
			dispatch(Event{Kind: int32(EvSPPInit), Status: 0})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 {
			dispatch(Event{Kind: int32(EvSPPListen), Status: 0, Aux: scn})
			return 0
		})
		if err := SPPListen(SPPOptions{}); err != nil {
			t.Fatalf("SPPListen = %v", err)
		}
	})
	t.Run("unexpected first event", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPListen), Status: 0})
			return 0
		})
		if err := SPPListen(SPPOptions{}); codeOf(err) != 0x103 {
			t.Fatalf("SPPListen = %v, want wrapped 0x103", err)
		}
	})
	t.Run("init status error", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit), Status: 5})
			return 0
		})
		if err := SPPListen(SPPOptions{}); codeOf(err) != 5 {
			t.Fatalf("SPPListen = %v, want 5", err)
		}
	})
	t.Run("sppStartSrv error", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 { return 0x103 })
		if err := SPPListen(SPPOptions{}); codeOf(err) != 0x103 {
			t.Fatalf("SPPListen = %v, want 0x103", err)
		}
	})
	t.Run("listen wait timeout", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 { return 0 })
		advanceClockBT(t)
		if err := SPPListen(SPPOptions{}); err != ErrTimeout {
			t.Fatalf("SPPListen = %v, want ErrTimeout", err)
		}
	})
	t.Run("unexpected second event", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		if err := SPPListen(SPPOptions{}); codeOf(err) != 0x103 {
			t.Fatalf("SPPListen = %v, want wrapped 0x103", err)
		}
	})
	t.Run("listen status error", func(t *testing.T) {
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 {
			dispatch(Event{Kind: int32(EvSPPListen), Status: 4})
			return 0
		})
		if err := SPPListen(SPPOptions{}); codeOf(err) != 4 {
			t.Fatalf("SPPListen = %v, want 4", err)
		}
	})
	t.Run("defaults and truncation", func(t *testing.T) {
		var gotSCN int32
		var gotName string
		override(t, &sppInit, func() int32 {
			dispatch(Event{Kind: int32(EvSPPInit)})
			return 0
		})
		override(t, &sppStartSrv, func(scn int32, name *uint8, nameLen int32) int32 {
			gotSCN = scn
			gotName = string(unsafe.Slice(name, int(nameLen)))
			dispatch(Event{Kind: int32(EvSPPListen)})
			return 0
		})
		if err := SPPListen(SPPOptions{}); err != nil {
			t.Fatalf("SPPListen = %v", err)
		}
		if gotSCN != DefaultSCN || gotName != DefaultSPPName {
			t.Fatalf("defaults scn=%d name=%q", gotSCN, gotName)
		}
		long := make([]byte, 100)
		for i := range long {
			long[i] = 'n'
		}
		if err := SPPListen(SPPOptions{SCN: 7, Name: string(long)}); err != nil {
			t.Fatalf("SPPListen = %v", err)
		}
		if gotSCN != 7 || len(gotName) != 64 {
			t.Fatalf("custom scn=%d namelen=%d", gotSCN, len(gotName))
		}
		if err := SPPListen(SPPOptions{SCN: -1}); err != nil {
			t.Fatalf("SPPListen(scn -1) = %v", err)
		}
		if gotSCN != DefaultSCN {
			t.Fatalf("scn -1 gave %d, want default %d", gotSCN, DefaultSCN)
		}
	})
}

func TestSPPAccept(t *testing.T) {
	acceptBusy = true
	t.Cleanup(func() { acceptBusy = false })
	if _, err := SPPAccept(1); err != ErrBusy {
		t.Fatalf("SPPAccept while busy = %v, want ErrBusy", err)
	}
	acceptBusy = false
	if _, err := SPPAccept(1); err != ErrNotReady {
		t.Fatalf("SPPAccept before ready = %v", err)
	}
	setReadyBT(t)

	t.Run("timeout", func(t *testing.T) {
		advanceClockBT(t)
		if _, err := SPPAccept(100); err != ErrTimeout {
			t.Fatalf("SPPAccept = %v, want ErrTimeout", err)
		}
		if acceptBusy {
			t.Fatal("timed-out SPPAccept left acceptBusy set")
		}
	})
	t.Run("overflow then open", func(t *testing.T) {
		calls := 0
		override(t, &gosched, func() {
			calls++
			if calls == 1 {
				dispatch(Event{Kind: int32(EvOverflow)})
			} else if calls == 2 {
				dispatch(Event{Kind: int32(EvSPPConnOpen), Handle: 0x31, Addr: [6]uint8{1, 2, 3, 4, 5, 6}})
			}
		})
		c, err := SPPAccept(1000)
		if err != nil {
			t.Fatalf("SPPAccept = %v", err)
		}
		t.Cleanup(func() { c.Close() })
		if c.Handle() != 0x31 || c.Addr() != [6]uint8{1, 2, 3, 4, 5, 6} {
			t.Fatalf("conn = %#x %v", c.Handle(), c.Addr())
		}
		if c.AddrString() != "01:02:03:04:05:06" {
			t.Fatalf("AddrString = %q", c.AddrString())
		}
		if c.closeSub == nil || c.closeSub.closeHandle != 0x31 {
			t.Fatal("close subscription not filtered to the connection handle")
		}
		if len(conns) == 0 || conns[len(conns)-1] != c {
			t.Fatal("accepted conn not tracked")
		}
	})
}

func TestGapDiscovery(t *testing.T) {
	if err := GapDiscovery(5, 10); err != ErrNotReady {
		t.Fatalf("GapDiscovery before ready = %v", err)
	}
	if err := GapDiscoveryCancel(); err != ErrNotReady {
		t.Fatalf("GapDiscoveryCancel before ready = %v", err)
	}
	setReadyBT(t)
	for _, c := range []struct{ dur, n int }{{0, 1}, {-1, 1}, {0x31, 1}, {5, 0}, {5, -1}} {
		if err := GapDiscovery(c.dur, c.n); codeOf(err) != 0x102 {
			t.Errorf("GapDiscovery(%d,%d) = %v, want wrapped 0x102", c.dur, c.n, err)
		}
	}
	var gotN, gotDur int32
	override(t, &gapStartDiscovery, func(numResults, durationS int32) int32 {
		gotN, gotDur = numResults, durationS
		return 0
	})
	if err := GapDiscovery(3, 8); err != nil {
		t.Fatalf("GapDiscovery = %v", err)
	}
	if gotDur != 3 || gotN != 8 {
		t.Fatalf("gapStartDiscovery args = %d/%d, want 8/3", gotN, gotDur)
	}
	override(t, &gapStartDiscovery, func(numResults, durationS int32) int32 { return 0x103 })
	if err := GapDiscovery(3, 8); codeOf(err) != 0x103 {
		t.Fatalf("GapDiscovery = %v, want 0x103", err)
	}
	override(t, &gapCancelDiscovery, func() int32 { return 0 })
	if err := GapDiscoveryCancel(); err != nil {
		t.Fatalf("GapDiscoveryCancel = %v", err)
	}
	override(t, &gapCancelDiscovery, func() int32 { return 0x103 })
	if err := GapDiscoveryCancel(); codeOf(err) != 0x103 {
		t.Fatalf("GapDiscoveryCancel = %v, want 0x103", err)
	}
}

func TestSPPConnect(t *testing.T) {
	addr := [6]uint8{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
	if _, err := SPPConnect(addr, 1, 100); err != ErrNotReady {
		t.Fatalf("SPPConnect before ready = %v", err)
	}
	setReadyBT(t)
	if _, err := SPPConnect(addr, 0, 100); codeOf(err) != 0x102 {
		t.Fatalf("SPPConnect(scn 0) = %v, want 0x102", err)
	}
	if _, err := SPPConnect(addr, 31, 100); codeOf(err) != 0x102 {
		t.Fatalf("SPPConnect(scn 31) = %v, want 0x102", err)
	}
	t.Run("submit error", func(t *testing.T) {
		override(t, &sppConnect, func(scn int32, addr *uint8) int32 { return 0x103 })
		if _, err := SPPConnect(addr, 1, 100); codeOf(err) != 0x103 {
			t.Fatalf("SPPConnect = %v, want 0x103", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		advanceClockBT(t)
		override(t, &sppConnect, func(scn int32, addr *uint8) int32 { return 0 })
		if _, err := SPPConnect(addr, 1, 100); err != ErrTimeout {
			t.Fatalf("SPPConnect = %v, want ErrTimeout", err)
		}
	})
	t.Run("overflow then status error", func(t *testing.T) {
		override(t, &sppConnect, func(scn int32, addr *uint8) int32 {
			dispatch(Event{Kind: int32(EvOverflow)})
			dispatch(Event{Kind: int32(EvSPPConnect), Status: 7})
			return 0
		})
		if _, err := SPPConnect(addr, 1, 100); codeOf(err) != 7 {
			t.Fatalf("SPPConnect = %v, want 7", err)
		}
	})
	t.Run("success", func(t *testing.T) {
		var gotSCN int32
		var gotAddr [6]uint8
		override(t, &sppConnect, func(scn int32, a *uint8) int32 {
			gotSCN = scn
			copy(gotAddr[:], unsafe.Slice(a, 6))
			dispatch(Event{Kind: int32(EvSPPConnect), Handle: 0x41, Addr: addr})
			return 0
		})
		c, err := SPPConnect(addr, 5, 1000)
		if err != nil {
			t.Fatalf("SPPConnect = %v", err)
		}
		t.Cleanup(func() { c.Close() })
		if gotSCN != 5 || gotAddr != addr {
			t.Fatalf("sppConnect args scn=%d addr=%v", gotSCN, gotAddr)
		}
		if c.Handle() != 0x41 || c.closeSub == nil || c.closeSub.closeHandle != 0x41 {
			t.Fatalf("conn handle=%#x", c.Handle())
		}
		if len(conns) == 0 || conns[len(conns)-1] != c {
			t.Fatal("connected conn not tracked")
		}
	})
}

func TestRemoveConn(t *testing.T) {
	a, b, c := &SPPConn{handle: 1}, &SPPConn{handle: 2}, &SPPConn{handle: 3}
	conns = []*SPPConn{a, b, c}
	t.Cleanup(func() { conns = nil })
	removeConn(b)
	if len(conns) != 2 {
		t.Fatalf("len(conns) = %d, want 2", len(conns))
	}
	for _, x := range conns {
		if x == b {
			t.Fatal("removeConn left b")
		}
	}
	removeConn(&SPPConn{handle: 99}) // not tracked: no-op
	if len(conns) != 2 {
		t.Fatalf("removeConn(unknown) changed len to %d", len(conns))
	}
}

func TestSPPConnRead(t *testing.T) {
	if _, err := (&SPPConn{closed: true}).Read(make([]byte, 4), 10); !errors.Is(err, esperr.ErrClosed) {
		t.Fatalf("closed Read = %v", err)
	}
	c := &SPPConn{handle: 0x51, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
	if n, err := c.Read(nil, 10); n != 0 || err != nil {
		t.Fatalf("empty Read = %d, %v", n, err)
	}
	t.Run("data", func(t *testing.T) {
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 {
			if handle != 0x51 {
				t.Fatalf("sppRead handle %#x", handle)
			}
			*dst = 'q'
			return 1
		})
		buf := make([]byte, 4)
		n, err := c.Read(buf, 100)
		if n != 1 || err != nil || buf[0] != 'q' {
			t.Fatalf("Read = %d, %v %q", n, err, buf[0])
		}
	})
	t.Run("read cap clamped to maxRecord", func(t *testing.T) {
		var gotCap int32
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 {
			gotCap = cap
			return 1
		})
		if _, err := c.Read(make([]byte, maxRecord+100), 100); err != nil {
			t.Fatalf("Read = %v", err)
		}
		if gotCap != maxRecord {
			t.Fatalf("sppRead cap = %d, want %d", gotCap, maxRecord)
		}
	})
	t.Run("negative read closes conn", func(t *testing.T) {
		cc := &SPPConn{handle: 0x52, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return -1 })
		if _, err := cc.Read(make([]byte, 4), 100); !errors.Is(err, esperr.ErrClosed) || !cc.closed {
			t.Fatalf("Read = %v closed=%v", err, cc.closed)
		}
	})
	t.Run("remote close event", func(t *testing.T) {
		cc := &SPPConn{handle: 0x53, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
		cc.closeSub.ch <- Event{Kind: int32(EvSPPConnClose), Handle: 0x99} // other handle ignored
		cc.closeSub.ch <- Event{Kind: int32(EvSPPConnClose), Handle: 0x53, Aux: 1}
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return 0 })
		if _, err := cc.Read(make([]byte, 4), 100); !errors.Is(err, esperr.ErrEOF) || !cc.remote {
			t.Fatalf("Read = %v remote=%v", err, cc.remote)
		}
	})
	t.Run("local close event ignored", func(t *testing.T) {
		advanceClockBT(t)
		cc := &SPPConn{handle: 0x54, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
		cc.closeSub.ch <- Event{Kind: int32(EvSPPConnClose), Handle: 0x54, Aux: 0}
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return 0 })
		if _, err := cc.Read(make([]byte, 4), 100); err != ErrTimeout || cc.remote {
			t.Fatalf("Read = %v remote=%v, want ErrTimeout", err, cc.remote)
		}
	})
	t.Run("timeout positive", func(t *testing.T) {
		advanceClockBT(t)
		cc := &SPPConn{handle: 0x55, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return 0 })
		if _, err := cc.Read(make([]byte, 4), 100); err != ErrTimeout {
			t.Fatalf("Read = %v, want ErrTimeout", err)
		}
	})
	t.Run("timeout non-positive", func(t *testing.T) {
		advanceClockBT(t)
		cc := &SPPConn{handle: 0x56, closeSub: &Subscription{ch: make(chan Event, SubQueueLen)}}
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return 0 })
		if _, err := cc.Read(make([]byte, 4), 0); !errors.Is(err, esperr.ErrWouldBlock) {
			t.Fatalf("Read = %v, want ErrWouldBlock", err)
		}
	})
}

func TestSPPConnWrite(t *testing.T) {
	if _, err := (&SPPConn{closed: true}).Write([]byte("x"), 10); !errors.Is(err, esperr.ErrClosed) {
		t.Fatalf("closed Write = %v", err)
	}
	c := &SPPConn{handle: 0x61}
	if n, err := c.Write(nil, 10); n != 0 || err != nil {
		t.Fatalf("empty Write = %d, %v", n, err)
	}
	t.Run("chunked write", func(t *testing.T) {
		var sizes []int32
		var firsts []byte
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 {
			sizes = append(sizes, n)
			firsts = append(firsts, *data)
			return 0
		})
		data := make([]byte, 2*MaxMTU+10)
		for i := range data {
			data[i] = byte(i)
		}
		n, err := c.Write(data, 100)
		if n != len(data) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
		if len(sizes) != 3 || sizes[0] != MaxMTU || sizes[1] != MaxMTU || sizes[2] != 10 {
			t.Fatalf("chunk sizes = %v", sizes)
		}
		if firsts[0] != 0 || firsts[1] != data[MaxMTU] || firsts[2] != data[2*MaxMTU] {
			t.Fatalf("chunk offsets wrong: %v", firsts)
		}
	})
	t.Run("congestion then success", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		calls := 0
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 {
			calls++
			if calls == 1 {
				return 0x101 // ESP_ERR_NO_MEM
			}
			return 0
		})
		override(t, &gosched, func() {
			dispatch(Event{Kind: int32(EvSPPCong), Handle: 0x61, Aux: 0})
		})
		if n, err := c.Write([]byte("hi"), 100); n != 2 || err != nil || calls != 2 {
			t.Fatalf("Write = %d, %v calls=%d", n, err, calls)
		}
	})
	t.Run("congestion timeout", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 { return 0x101 })
		// deadline is 0+100; a single pop then a clock at 200 expires it.
		calls := 0
		override(t, &nowMs, func() uint32 {
			calls++
			if calls == 1 {
				return 0
			}
			return 200
		})
		if n, err := c.Write([]byte("hi"), 100); n != 0 || err != ErrTimeout {
			t.Fatalf("Write = %d, %v, want 0, ErrTimeout", n, err)
		}
	})
	t.Run("congestion non-positive timeout", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 { return 0x101 })
		calls := 0
		override(t, &nowMs, func() uint32 {
			calls++
			if calls == 1 {
				return 1000
			}
			return 1100
		})
		if n, err := c.Write([]byte("hi"), 0); n != 0 || !errors.Is(err, esperr.ErrWouldBlock) {
			t.Fatalf("Write = %d, %v, want 0, ErrWouldBlock", n, err)
		}
	})
	t.Run("invalid state closes conn", func(t *testing.T) {
		cc := &SPPConn{handle: 0x62}
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 { return 0x103 })
		if n, err := cc.Write([]byte("hi"), 100); n != 0 || !errors.Is(err, esperr.ErrClosed) || !cc.closed {
			t.Fatalf("Write = %d, %v closed=%v", n, err, cc.closed)
		}
	})
	t.Run("other error after prefix", func(t *testing.T) {
		calls := 0
		override(t, &sppWrite, func(handle uint32, data *uint8, n int32) int32 {
			calls++
			if calls == 1 {
				return 0
			}
			return 0x102
		})
		data := make([]byte, MaxMTU+1)
		if n, err := c.Write(data, 100); n != MaxMTU || codeOf(err) != 0x102 {
			t.Fatalf("Write = %d, %v, want %d, 0x102", n, err, MaxMTU)
		}
	})
	t.Run("waitCong filters stale events", func(t *testing.T) {
		cc := &SPPConn{handle: 0x63}
		cong := &Subscription{ch: make(chan Event, SubQueueLen)}
		cong.ch <- Event{Kind: int32(EvSPPConnect), Handle: 0x63}      // wrong kind
		cong.ch <- Event{Kind: int32(EvSPPCong), Handle: 0x99}         // wrong handle
		cong.ch <- Event{Kind: int32(EvSPPCong), Handle: 0x63, Aux: 1} // wrong aux
		cong.ch <- Event{Kind: int32(EvSPPCong), Handle: 0x63, Aux: 0} // the edge
		if !cc.waitCong(cong, int32(nowMs())+1000) {
			t.Fatal("waitCong did not take the matching edge")
		}
		// Now the queue is empty and the deadline is in the past.
		if cc.waitCong(cong, int32(nowMs())-1) {
			t.Fatal("waitCong returned true on an expired deadline")
		}
	})
}

func TestSPPConnClosePaths(t *testing.T) {
	t.Run("clean close with confirmation", func(t *testing.T) {
		sub := &Subscription{kinds: []EventKind{EvSPPConnClose}, ch: make(chan Event, SubQueueLen)}
		sub.closeHandle = 0x71
		c := &SPPConn{handle: 0x71, closeSub: sub}
		conns = []*SPPConn{c}
		t.Cleanup(func() { conns = nil })
		sub.ch <- Event{Kind: int32(EvSPPConnOpen), Handle: 0x71} // wrong kind: skipped
		sub.ch <- Event{Kind: int32(EvSPPConnClose), Handle: 0x71}
		override(t, &sppDisconnect, func(handle uint32) int32 { return 0 })
		drained := 0
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 {
			drained++
			if drained <= 2 {
				return 1
			}
			return 0
		})
		if err := c.Close(); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if !c.closed || c.closeSub != nil || len(conns) != 0 || drained != 3 {
			t.Fatalf("close state closed=%v closeSub=%v conns=%d drained=%d", c.closed, c.closeSub, len(conns), drained)
		}
	})
	t.Run("close confirmation timeout", func(t *testing.T) {
		sub := &Subscription{kinds: []EventKind{EvSPPConnClose}, ch: make(chan Event, SubQueueLen)}
		sub.closeHandle = 0x72
		c := &SPPConn{handle: 0x72, closeSub: sub}
		conns = []*SPPConn{c}
		t.Cleanup(func() { conns = nil })
		override(t, &sppDisconnect, func(handle uint32) int32 { return 0 })
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 { return 0 })
		advanceClockBT(t)
		if err := c.Close(); err != ErrTimeout {
			t.Fatalf("Close = %v, want ErrTimeout", err)
		}
		if !c.closed || len(conns) != 0 {
			t.Fatal("timed-out Close did not clean up")
		}
	})
	t.Run("remote close drains", func(t *testing.T) {
		sub := &Subscription{kinds: []EventKind{EvSPPConnClose}, ch: make(chan Event, SubQueueLen)}
		sub.closeHandle = 0x73
		c := &SPPConn{handle: 0x73, closeSub: sub, remote: true}
		conns = []*SPPConn{c}
		t.Cleanup(func() { conns = nil })
		drained := 0
		override(t, &sppRead, func(handle uint32, dst *uint8, cap int32) int32 {
			drained++
			if drained < dataRingSlots {
				return 1
			}
			return 0
		})
		if err := c.Close(); !errors.Is(err, esperr.ErrClosed) {
			t.Fatalf("Close = %v, want wrapped ErrClosed", err)
		}
		if drained != dataRingSlots || len(conns) != 0 {
			t.Fatalf("drained=%d conns=%d", drained, len(conns))
		}
	})
}

func TestA2DPControl(t *testing.T) {
	if err := A2DPEnable(A2DPConfig{}); err != ErrNotReady {
		t.Fatalf("A2DPEnable before ready = %v", err)
	}
	if err := A2DPDisable(); err != ErrNotReady {
		t.Fatalf("A2DPDisable before ready = %v", err)
	}
	if err := A2DPSetVolume(10); err != ErrNotReady {
		t.Fatalf("A2DPSetVolume before ready = %v", err)
	}
	setReadyBT(t)

	var got [6]int32
	override(t, &a2dpEnable, func(mclk, bclk, ws, dout, dmaDesc, dmaFrames int32) int32 {
		got = [6]int32{mclk, bclk, ws, dout, dmaDesc, dmaFrames}
		return 0
	})
	if err := A2DPEnable(A2DPConfig{BclkPin: 1, WsPin: 2, DoutPin: 3, DmaDescNum: 4, DmaFrameNum: 5}); err != nil {
		t.Fatalf("A2DPEnable = %v", err)
	}
	if got[0] != -1 || got[1] != 1 || got[2] != 2 || got[3] != 3 || got[4] != 4 || got[5] != 5 {
		t.Fatalf("a2dpEnable args = %v", got)
	}
	if err := A2DPEnable(A2DPConfig{MCLKPin: 15}); err != nil {
		t.Fatalf("A2DPEnable(mclk) = %v", err)
	}
	if got[0] != 15 {
		t.Fatalf("mclk = %d, want 15", got[0])
	}
	override(t, &a2dpEnable, func(mclk, bclk, ws, dout, dmaDesc, dmaFrames int32) int32 { return 0x106 })
	if err := A2DPEnable(A2DPConfig{}); codeOf(err) != 0x106 {
		t.Fatalf("A2DPEnable error = %v, want 0x106", err)
	}

	override(t, &a2dpDisable, func() int32 { return 0 })
	if err := A2DPDisable(); err != nil {
		t.Fatalf("A2DPDisable = %v", err)
	}
	override(t, &a2dpDisable, func() int32 { return 0x103 })
	if err := A2DPDisable(); codeOf(err) != 0x103 {
		t.Fatalf("A2DPDisable error = %v, want 0x103", err)
	}

	var gotVol int32 = -1
	override(t, &a2dpVolumeSet, func(volume int32) int32 { gotVol = volume; return 0 })
	if err := A2DPSetVolume(100); err != nil || gotVol != 100 {
		t.Fatalf("A2DPSetVolume = %v vol=%d", err, gotVol)
	}
	override(t, &a2dpVolumeSet, func(volume int32) int32 { return 0x103 })
	if err := A2DPSetVolume(100); codeOf(err) != 0x103 {
		t.Fatalf("A2DPSetVolume error = %v, want 0x103", err)
	}

	override(t, &a2dpStats, func(total, written, dropped *uint32) int32 {
		*total, *written, *dropped = 10, 8, 2
		return 0
	})
	tot, wr, dr := A2DPStats()
	if tot != 10 || wr != 8 || dr != 2 {
		t.Fatalf("A2DPStats = %d/%d/%d", tot, wr, dr)
	}
}

func TestSubscriptionPaths(t *testing.T) {
	t.Run("subscribe and close", func(t *testing.T) {
		before := len(subscribers)
		s := Subscribe(EvSPPConnOpen)
		if len(subscribers) != before+1 {
			t.Fatalf("Subscribe did not register (%d -> %d)", before, len(subscribers))
		}
		s.Close()
		s.Close() // idempotent
		if len(subscribers) != before {
			t.Fatalf("Close did not unregister (%d)", len(subscribers))
		}
	})
	t.Run("next receives buffered", func(t *testing.T) {
		s := &Subscription{ch: make(chan Event, 1)}
		s.ch <- Event{Kind: int32(EvSPPConnOpen), Handle: 3}
		ev, err := s.Next(0)
		if err != nil || ev.Handle != 3 {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("next waits then receives", func(t *testing.T) {
		s := &Subscription{ch: make(chan Event, 1)}
		once := false
		override(t, &gosched, func() {
			if !once {
				once = true
				s.ch <- Event{Kind: int32(EvSPPCong), Handle: 7}
			}
		})
		ev, err := s.Next(1000)
		if err != nil || ev.Handle != 7 {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("nextBounded non-positive timeout", func(t *testing.T) {
		advanceClockBT(t)
		s := &Subscription{ch: make(chan Event, 1)}
		if _, err := nextBounded(s, 0); err != ErrTimeout {
			t.Fatalf("nextBounded(0) = %v, want ErrTimeout", err)
		}
	})
	t.Run("delivers filters", func(t *testing.T) {
		all := &Subscription{}
		if !all.delivers(&Event{Kind: int32(EvSPPInit)}) {
			t.Fatal("empty kinds did not match")
		}
		f := &Subscription{kinds: []EventKind{EvSPPInit, EvSPPListen}}
		if !f.delivers(&Event{Kind: int32(EvSPPListen)}) || f.delivers(&Event{Kind: int32(EvSPPCong)}) {
			t.Fatal("kind filter wrong")
		}
		if !f.delivers(&Event{Kind: int32(EvOverflow)}) {
			t.Fatal("overflow not delivered to all")
		}
	})
	t.Run("dispatch drops on full queue", func(t *testing.T) {
		s := &Subscription{ch: make(chan Event, 1)}
		s.ch <- Event{Kind: int32(EvSPPCong), Handle: 1}
		subscribers = append(subscribers, s)
		t.Cleanup(func() { subscribers = subscribers[:0] })
		dispatch(Event{Kind: int32(EvSPPCong), Handle: 2}) // dropped, must not block
		if ev, _ := s.pop(); ev.Handle != 1 {
			t.Fatalf("dropped event displaced the buffered one: %+v", ev)
		}
	})
}

func TestPollerStartsLazily(t *testing.T) {
	pollerStarted = false
	t.Cleanup(func() { pollerStarted = true })
	events := make(chan Event, 1)
	done := make(chan struct{})
	override(t, &poll, func(kind, status *int32, handle *uint32, aux *int32, addr *uint8) int32 {
		select {
		case ev := <-events:
			*kind, *status, *handle, *aux = ev.Kind, ev.Status, ev.Handle, ev.Aux
			copy(unsafe.Slice(addr, 6), ev.Addr[:])
			return 1
		default:
			return 0
		}
	})
	override(t, &vTaskDelay, func(uint32) {
		select {
		case <-done:
			select {} // park the poller once the test has its event
		default:
			time.Sleep(time.Millisecond)
		}
	})
	s := Subscribe(EvSPPConnOpen)
	if !pollerStarted {
		t.Fatal("Subscribe did not mark the poller started")
	}
	events <- Event{Kind: int32(EvSPPConnOpen), Handle: 9, Addr: [6]uint8{1, 2, 3, 4, 5, 6}}
	ev, err := s.Next(2000)
	if err != nil || ev.Handle != 9 || ev.Addr[0] != 1 {
		t.Fatalf("poller event = %+v, %v", ev, err)
	}
	close(done)
	s.Close()
}

func TestErrNameAllBT(t *testing.T) {
	cases := map[int32]string{
		0: "ESP_OK", -1: "ESP_FAIL", 0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x104: "ESP_ERR_INVALID_SIZE",
		0x105: "ESP_ERR_NOT_FOUND", 0x106: "ESP_ERR_NOT_SUPPORTED",
		0x107: "ESP_ERR_TIMEOUT", 1: "ESP_BT_STATUS_FAIL", 2: "ESP_BT_STATUS_NOT_READY",
		3: "ESP_BT_STATUS_NOMEM", 4: "ESP_BT_STATUS_BUSY", 5: "ESP_BT_STATUS_DONE",
		6: "ESP_BT_STATUS_UNSUPPORTED", 7: "ESP_BT_STATUS_PARM_INVALID",
		8: "ESP_BT_STATUS_UNHANDLED", 9: "ESP_BT_STATUS_AUTH_FAILURE",
		10: "ESP_BT_STATUS_RMT_DEV_DOWN", 11: "ESP_BT_STATUS_AUTH_REJECTED",
		12: "ESP_BT_STATUS_INVALID_STATIC_RAND_ADDR", 13: "ESP_BT_STATUS_PENDING",
		14: "ESP_BT_STATUS_UNACCEPT_CONN_INTERVAL", 15: "ESP_BT_STATUS_PARAM_OUT_OF_RANGE",
		16: "ESP_BT_STATUS_TIMEOUT", 17: "ESP_BT_STATUS_PEER_LE_DATA_LEN_UNSUPPORTED",
		18: "ESP_BT_STATUS_CONTROL_LE_DATA_LEN_UNSUPPORTED",
		19: "ESP_BT_STATUS_ERR_ILLEGAL_PARAMETER_FMT", 20: "ESP_BT_STATUS_MEMORY_FULL",
		21: "ESP_BT_STATUS_EIR_TOO_LARGE", 0x100: "ESP_BT_STATUS_HCI_SUCCESS",
		0x108:       "ESP_BT_STATUS_HCI_CONNECTION_TOUT",
		0x109:       "ESP_BT_STATUS_HCI_MAX_NUM_OF_CONNECTIONS",
		0x113:       "ESP_BT_STATUS_HCI_PEER_USER",
		0x116:       "ESP_BT_STATUS_HCI_CONN_CAUSE_LOCAL_HOST",
		codeGlueABI: "BT_ERR_GLUE_ABI", codeNotReady: "BT_ERR_NOT_READY",
		codeBusy: "BT_ERR_BUSY", codeUnsupport: "BT_ERR_UNSUPPORTED",
		0x555555: "esp error 0x555555",
	}
	for code, want := range cases {
		if got := ErrName(code); got != want {
			t.Errorf("ErrName(%#x) = %q, want %q", code, got, want)
		}
	}
}

func TestHex6BT(t *testing.T) {
	if got := hex6(0); got != "000000" {
		t.Errorf("hex6(0) = %q", got)
	}
	if got := hex6(0xabcdef); got != "abcdef" {
		t.Errorf("hex6 = %q", got)
	}
}

func TestAddrStringBT(t *testing.T) {
	if got := addrString([6]uint8{0, 1, 2, 0xaa, 0xff, 9}); got != "00:01:02:aa:ff:09" {
		t.Errorf("addrString = %q", got)
	}
}
