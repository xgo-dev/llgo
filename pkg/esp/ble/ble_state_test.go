// Host-build state-machine tests for ble: the stub bindings are function
// values, so each test replaces the ones it needs with a scripted fake and
// drives the real control/GATT/peripheral paths. Events are delivered through
// dispatch (or a scripted poll), exactly the way the poller would.
package ble

import (
	"errors"
	"os"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestMain(m *testing.M) {
	initSentinels()
	os.Exit(m.Run())
}

// override replaces a package-level binding for the duration of the test.
func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func setReady(t *testing.T, v int32) {
	t.Helper()
	override(t, &ready, func() int32 { return v })
}

// advanceClock makes nowMs jump forward on every call so bounded waits
// terminate without real time passing.
func advanceClock(t *testing.T) {
	t.Helper()
	clock := int32(0)
	override(t, &nowMs, func() uint32 {
		clock += 10000
		return uint32(clock)
	})
}

// TestHostBindingDefaults pins the honest default of every host stub: no call
// fakes success.
func TestHostBindingDefaults(t *testing.T) {
	if got := initHost(); got != errUnsupported {
		t.Errorf("initHost = %#x, want errUnsupported", got)
	}
	if got := deinitHost(); got != errUnsupported {
		t.Errorf("deinitHost = %#x, want errUnsupported", got)
	}
	var buf [64]uint8
	if got := bondedPeers(&buf[0], MaxBonds); got != 0 {
		t.Errorf("bondedPeers = %d, want 0", got)
	}
	if got := ready(); got != 0 {
		t.Errorf("ready = %d, want 0", got)
	}
	if got := printVersion(); got != errUnsupported {
		t.Errorf("printVersion = %#x, want errUnsupported", got)
	}
	if got := dtmRc(); got != -32768 {
		t.Errorf("dtmRc = %d, want -32768", got)
	}
	if got := scanStart(100, 50, 0, 0, 0, 1); got != errUnsupported {
		t.Errorf("scanStart = %#x, want errUnsupported", got)
	}
	if got := scanStop(1); got != errUnsupported {
		t.Errorf("scanStop = %#x, want errUnsupported", got)
	}
	if got := connect(&buf[0], 0, 100, 1); got != errUnsupported {
		t.Errorf("connect = %#x, want errUnsupported", got)
	}
	if got := cancel(1); got != errUnsupported {
		t.Errorf("cancel = %#x, want errUnsupported", got)
	}
	if got := disconnect(1); got != errUnsupported {
		t.Errorf("disconnect = %#x, want errUnsupported", got)
	}
	var ev Event
	if got := poll(&ev); got != 0 {
		t.Errorf("poll = %d, want 0", got)
	}
	if got := discSvcs(1, 1); got != errUnsupported {
		t.Errorf("discSvcs = %#x, want errUnsupported", got)
	}
	if got := discChrs(1, 1, 2, 1); got != errUnsupported {
		t.Errorf("discChrs = %#x, want errUnsupported", got)
	}
	if got := readAttr(1, 2, 1); got != errUnsupported {
		t.Errorf("readAttr = %#x, want errUnsupported", got)
	}
	if got := writeAttr(1, 2, &buf[0], 1, 1, 1); got != errUnsupported {
		t.Errorf("writeAttr = %#x, want errUnsupported", got)
	}
	if got := svcCount(1); got != 0 {
		t.Errorf("svcCount = %d, want 0", got)
	}
	var sr svcRec
	if got := svcAt(1, 0, &sr); got != 0 {
		t.Errorf("svcAt = %d, want 0", got)
	}
	if got := chrCount(1); got != 0 {
		t.Errorf("chrCount = %d, want 0", got)
	}
	var cr chrRec
	if got := chrAt(1, 0, &cr); got != 0 {
		t.Errorf("chrAt = %d, want 0", got)
	}
	var mtu int32
	if got := mtuGet(1, &mtu); got != errUnsupported {
		t.Errorf("mtuGet = %#x, want errUnsupported", got)
	}
	if got := advStart(&buf[0], 1, nil, 0, 100, 1, 1); got != errUnsupported {
		t.Errorf("advStart = %#x, want errUnsupported", got)
	}
	if got := advStop(1); got != errUnsupported {
		t.Errorf("advStop = %#x, want errUnsupported", got)
	}
	var svc gsvcWire
	if got := gattsDeclare(&svc, 1, nil, 0, 1); got != errUnsupported {
		t.Errorf("gattsDeclare = %#x, want errUnsupported", got)
	}
	var h uint16
	if got := gattsAttr(0, &h); got != 0 {
		t.Errorf("gattsAttr = %d, want 0", got)
	}
	if got := gattsValue(1, &buf[0], 1); got != errUnsupported {
		t.Errorf("gattsValue = %#x, want errUnsupported", got)
	}
	if got := gattsNotify(1, 2, &buf[0], 1, 0); got != errUnsupported {
		t.Errorf("gattsNotify = %#x, want errUnsupported", got)
	}
	if got := gattsClose(1); got != errUnsupported {
		t.Errorf("gattsClose = %#x, want errUnsupported", got)
	}
	if got := securityParams(0, 0, 0, 0, 16); got != errUnsupported {
		t.Errorf("securityParams = %#x, want errUnsupported", got)
	}
	if got := securityRequest(1); got != errUnsupported {
		t.Errorf("securityRequest = %#x, want errUnsupported", got)
	}
	var name [8]byte
	if got := backendName(&name[0], int32(len(name))); got != 4 || string(name[:4]) != "none" {
		t.Errorf("backendName = %d %q, want 4 \"none\"", got, name[:4])
	}
	if got := backendName(&name[0], 0); got != 0 {
		t.Errorf("backendName(n=0) = %d, want 0", got)
	}
	vTaskDelay(0)
	gosched()
	if nowMs() == 0 {
		t.Error("nowMs returned 0; the host clock should be real")
	}
}

func TestReadyAndBackend(t *testing.T) {
	if Ready() {
		t.Fatal("Ready() = true with the stub ready()")
	}
	setReady(t, 1)
	if !Ready() {
		t.Fatal("Ready() = false with ready() = 1")
	}
	override(t, &backendName, func(buf *byte, n int32) int32 { return 0 })
	if got := Backend(); got != "unknown" {
		t.Fatalf("Backend() with empty name = %q, want unknown", got)
	}
	override(t, &backendName, func(buf *byte, n int32) int32 {
		copy(unsafe.Slice(buf, int(n)), "nimble")
		return 6
	})
	if got := Backend(); got != "nimble" {
		t.Fatalf("Backend() = %q, want nimble", got)
	}
}

func TestPrintVersionAndDtmRc(t *testing.T) {
	override(t, &printVersion, func() int32 { return 0 })
	if err := PrintVersion(); err != nil {
		t.Fatalf("PrintVersion = %v", err)
	}
	override(t, &printVersion, func() int32 { return 0x101 })
	if err := PrintVersion(); errCodeOf(err) != 0x101 {
		t.Fatalf("PrintVersion error = %v, want 0x101", err)
	}
	override(t, &dtmRc, func() int32 { return 7 })
	if got := DtmRc(); got != 7 {
		t.Fatalf("DtmRc = %d, want 7", got)
	}
}

func errCodeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

func TestBondedPeers(t *testing.T) {
	if _, err := BondedPeers(); err != ErrNotReady {
		t.Fatalf("BondedPeers before ready = %v, want ErrNotReady", err)
	}
	setReady(t, 1)
	override(t, &bondedPeers, func(out *uint8, maxPeers int32) int32 { return 0 })
	if peers, err := BondedPeers(); err != nil || peers != nil {
		t.Fatalf("BondedPeers(empty) = %v, %v; want nil, nil", peers, err)
	}
	override(t, &bondedPeers, func(out *uint8, maxPeers int32) int32 {
		buf := unsafe.Slice(out, int(maxPeers)*7)
		for i := 0; i < 2; i++ {
			for j := 0; j < 6; j++ {
				buf[i*7+j] = uint8(i*10 + j)
			}
			buf[i*7+6] = uint8(i + 1)
		}
		return 2
	})
	peers, err := BondedPeers()
	if err != nil || len(peers) != 2 {
		t.Fatalf("BondedPeers = %v, %v; want 2 peers", peers, err)
	}
	if peers[1].Addr[5] != 15 || peers[1].AddrType != 2 {
		t.Fatalf("peer[1] = %+v", peers[1])
	}
	// More than MaxBonds is clamped.
	override(t, &bondedPeers, func(out *uint8, maxPeers int32) int32 { return MaxBonds + 5 })
	peers, err = BondedPeers()
	if err != nil || len(peers) != MaxBonds {
		t.Fatalf("BondedPeers(overflow) = %d peers, %v; want %d", len(peers), err, MaxBonds)
	}
}

func TestInitPaths(t *testing.T) {
	t.Run("init host error", func(t *testing.T) {
		override(t, &initHost, func() int32 { return 0x101 })
		if err := Init(); errCodeOf(err) != 0x101 {
			t.Fatalf("Init = %v, want 0x101", err)
		}
	})
	t.Run("unsupported", func(t *testing.T) {
		override(t, &initHost, func() int32 { return 0x106 })
		if err := Init(); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("Init = %v, want ErrUnsupported", err)
		}
	})
	t.Run("sync ok", func(t *testing.T) {
		override(t, &initHost, func() int32 {
			dispatch(Event{Kind: EvSync, Status: 0})
			return 0
		})
		if err := Init(); err != nil {
			t.Fatalf("Init = %v", err)
		}
	})
	t.Run("sync status error", func(t *testing.T) {
		override(t, &initHost, func() int32 {
			dispatch(Event{Kind: EvSync, Status: 0x03})
			return 0
		})
		if err := Init(); Status(err) != 0x03 {
			t.Fatalf("Init = %v, want status 0x03", err)
		}
	})
	t.Run("reset during wait", func(t *testing.T) {
		override(t, &initHost, func() int32 {
			dispatch(Event{Kind: EvReset})
			return 0
		})
		if err := Init(); Status(err) != StatusECONTROLLER {
			t.Fatalf("Init = %v, want ECONTROLLER", err)
		}
	})
	t.Run("sync timeout", func(t *testing.T) {
		advanceClock(t)
		override(t, &initHost, func() int32 { return 0 })
		if err := Init(); err != ErrTimeout {
			t.Fatalf("Init = %v, want ErrTimeout", err)
		}
	})
}

func TestDeinitClearsState(t *testing.T) {
	gsvcs = []gsvcReg{{uuid: UUID16(0xfff0), numHandles: 2}}
	gchrs = []gchrReg{{svc: 0, uuid: UUID16(0xfff1), props: PropRead}}
	committed = true
	gattBusy = true
	override(t, &deinitHost, func() int32 { return 0x103 })
	if err := Deinit(); errCodeOf(err) != 0x103 {
		t.Fatalf("Deinit = %v, want 0x103", err)
	}
	if gsvcs == nil || gchrs == nil || !committed || !gattBusy {
		t.Fatal("failed Deinit cleared state")
	}
	override(t, &deinitHost, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
	if gsvcs != nil || gchrs != nil || committed || gattBusy {
		t.Fatalf("Deinit left state: svcs=%v chrs=%v committed=%v busy=%v", gsvcs, gchrs, committed, gattBusy)
	}
}

func TestStartScan(t *testing.T) {
	if _, err := StartScan(ScanOptions{}); err != ErrNotReady {
		t.Fatalf("StartScan before ready = %v, want ErrNotReady", err)
	}
	setReady(t, 1)
	override(t, &scanStart, func(itvlMs, windowMs, passive, filterDup, durationMs int32, opID uint32) int32 {
		return 0x03
	})
	if _, err := StartScan(ScanOptions{}); Status(err) != 0x03 {
		t.Fatalf("StartScan error = %v, want status 0x03", err)
	}

	cases := []struct {
		name                  string
		opts                  ScanOptions
		itvl, window, passive int32
		filter, duration      int32
	}{
		{"defaults", ScanOptions{}, 100, 50, 0, 0, 0},
		{"clamped window", ScanOptions{IntervalMs: 40, WindowMs: 80}, 40, 40, 0, 0, 0},
		{"default interval with window", ScanOptions{WindowMs: 20}, 100, 20, 0, 0, 0},
		{"default window with interval", ScanOptions{IntervalMs: 60}, 60, 50, 0, 0, 0},
		{"passive filtered duration", ScanOptions{IntervalMs: 200, WindowMs: 100, Passive: true, FilterDuplicates: true, DurationMs: 500}, 200, 100, 1, 1, 500},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotItvl, gotWindow, gotPassive, gotFilter, gotDuration int32
			var gotOp uint32
			override(t, &scanStart, func(itvlMs, windowMs, passive, filterDup, durationMs int32, opID uint32) int32 {
				gotItvl, gotWindow, gotPassive, gotFilter, gotDuration, gotOp = itvlMs, windowMs, passive, filterDup, durationMs, opID
				return 0
			})
			op, err := StartScan(c.opts)
			if err != nil || op == 0 {
				t.Fatalf("StartScan = %d, %v", op, err)
			}
			if gotItvl != c.itvl || gotWindow != c.window || gotPassive != c.passive ||
				gotFilter != c.filter || gotDuration != c.duration {
				t.Fatalf("scanStart args = %d/%d/%d/%d/%d, want %d/%d/%d/%d/%d",
					gotItvl, gotWindow, gotPassive, gotFilter, gotDuration,
					c.itvl, c.window, c.passive, c.filter, c.duration)
			}
			if OpID(gotOp) != op {
				t.Fatalf("scanStart opID = %d, returned op = %d", gotOp, op)
			}
		})
	}
}

func TestStopScan(t *testing.T) {
	if err := StopScan(); err != ErrNotReady {
		t.Fatalf("StopScan before ready = %v, want ErrNotReady", err)
	}
	setReady(t, 1)
	override(t, &scanStop, func(opID uint32) int32 { return 0x05 })
	if err := StopScan(); Status(err) != 0x05 {
		t.Fatalf("StopScan = %v, want status 0x05", err)
	}
	var gotOp uint32
	override(t, &scanStop, func(opID uint32) int32 { gotOp = opID; return 0 })
	if err := StopScan(); err != nil || gotOp == 0 {
		t.Fatalf("StopScan = %v, op=%d", err, gotOp)
	}
}

func TestConnectControl(t *testing.T) {
	peer := Peer{Addr: [6]uint8{1, 2, 3, 4, 5, 6}, AddrType: 1}
	if _, err := Connect(peer, ConnectOptions{}); err != ErrNotReady {
		t.Fatalf("Connect before ready = %v, want ErrNotReady", err)
	}
	setReady(t, 1)
	override(t, &connect, func(addr *uint8, addrType, timeoutMs int32, opID uint32) int32 { return 0x02 })
	if _, err := Connect(peer, ConnectOptions{}); Status(err) != 0x02 {
		t.Fatalf("Connect error = %v, want status 0x02", err)
	}

	var gotAddr [6]uint8
	var gotType, gotTimeout int32
	var gotOp uint32
	override(t, &connect, func(addr *uint8, addrType, timeoutMs int32, opID uint32) int32 {
		copy(gotAddr[:], unsafe.Slice(addr, 6))
		gotType, gotTimeout, gotOp = addrType, timeoutMs, opID
		return 0
	})
	op, err := Connect(peer, ConnectOptions{})
	if err != nil || op == 0 {
		t.Fatalf("Connect = %d, %v", op, err)
	}
	if gotAddr != peer.Addr || gotType != 1 || gotTimeout != DefaultConnectTimeoutMs || OpID(gotOp) != op {
		t.Fatalf("connect args addr=%v type=%d timeout=%d op=%d", gotAddr, gotType, gotTimeout, gotOp)
	}
	op2, err := Connect(peer, ConnectOptions{TimeoutMs: 1234})
	if err != nil || op2 == op {
		t.Fatalf("Connect explicit = %d, %v", op2, err)
	}
	if gotTimeout != 1234 {
		t.Fatalf("connect timeout = %d, want 1234", gotTimeout)
	}
}

func TestCancelAndDisconnect(t *testing.T) {
	if err := Cancel(1); err != ErrNotReady {
		t.Fatalf("Cancel before ready = %v", err)
	}
	if err := Disconnect(1); err != ErrNotReady {
		t.Fatalf("Disconnect before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &cancel, func(opID uint32) int32 { return 0x05 })
	if err := Cancel(1); Status(err) != 0x05 {
		t.Fatalf("Cancel = %v, want status 0x05", err)
	}
	var gotOp uint32
	override(t, &cancel, func(opID uint32) int32 { gotOp = opID; return 0 })
	if err := Cancel(42); err != nil || gotOp != 42 {
		t.Fatalf("Cancel = %v, op=%d", err, gotOp)
	}
	override(t, &disconnect, func(connID uint32) int32 { return 0x07 })
	if err := Disconnect(7); Status(err) != 0x07 {
		t.Fatalf("Disconnect = %v, want status 0x07", err)
	}
	var gotConn uint32
	override(t, &disconnect, func(connID uint32) int32 { gotConn = connID; return 0 })
	if err := Disconnect(9); err != nil || gotConn != 9 {
		t.Fatalf("Disconnect = %v, conn=%d", err, gotConn)
	}
}

func TestGattGuard(t *testing.T) {
	gattBusy = false
	t.Cleanup(func() { gattBusy = false })
	if err := gattBegin(); err != ErrNotReady {
		t.Fatalf("gattBegin before ready = %v, want ErrNotReady", err)
	}
	if gattBusy {
		t.Fatal("failed gattBegin set the busy flag")
	}
	setReady(t, 1)
	if err := gattBegin(); err != nil || !gattBusy {
		t.Fatalf("gattBegin = %v busy=%v", err, gattBusy)
	}
	if err := gattBegin(); err != ErrBusy {
		t.Fatalf("second gattBegin = %v, want ErrBusy", err)
	}
	gattEnd()
	if gattBusy {
		t.Fatal("gattEnd left the busy flag set")
	}
}

func TestWaitOp(t *testing.T) {
	sub := Subscribe(EvDiscDone, EvError)
	defer sub.Close()
	dispatch(Event{Kind: EvDiscDone, OpID: 7, Status: 1}) // someone else's op
	dispatch(Event{Kind: EvDiscDone, OpID: 9, Status: 0})
	ev, err := waitOp(sub, 9)
	if err != nil || ev.OpID != 9 || ev.Kind != EvDiscDone {
		t.Fatalf("waitOp = %+v, %v", ev, err)
	}

	t.Run("timeout", func(t *testing.T) {
		advanceClock(t)
		sub := Subscribe(EvDiscDone)
		defer sub.Close()
		if _, err := waitOp(sub, 1); err != ErrTimeout {
			t.Fatalf("waitOp = %v, want ErrTimeout", err)
		}
	})
}

func TestServices(t *testing.T) {
	setReady(t, 1)
	t.Run("submit error", func(t *testing.T) {
		override(t, &discSvcs, func(connID, opID uint32) int32 { return 0x03 })
		if _, err := Services(1); Status(err) != 0x03 {
			t.Fatalf("Services = %v, want status 0x03", err)
		}
	})
	t.Run("event error status", func(t *testing.T) {
		override(t, &discSvcs, func(connID, opID uint32) int32 {
			dispatch(Event{Kind: EvDiscDone, OpID: OpID(opID), Status: 0x04})
			return 0
		})
		if _, err := Services(1); Status(err) != 0x04 {
			t.Fatalf("Services = %v, want status 0x04", err)
		}
	})
	t.Run("error event kind", func(t *testing.T) {
		override(t, &discSvcs, func(connID, opID uint32) int32 {
			dispatch(Event{Kind: EvError, OpID: OpID(opID), Status: 0x05})
			return 0
		})
		if _, err := Services(1); Status(err) != 0x05 {
			t.Fatalf("Services = %v, want status 0x05", err)
		}
	})
	t.Run("success with records", func(t *testing.T) {
		var gotConn, gotOp uint32
		override(t, &discSvcs, func(connID, opID uint32) int32 {
			gotConn, gotOp = connID, opID
			dispatch(Event{Kind: EvDiscDone, OpID: OpID(opID)})
			return 0
		})
		override(t, &svcCount, func(connID uint32) int32 { return 3 })
		var vendor [16]uint8
		for i := range vendor {
			vendor[i] = uint8(0x10 + i)
		}
		override(t, &svcAt, func(connID uint32, idx int32, out *svcRec) int32 {
			switch idx {
			case 0:
				out.UUIDLen = 2
				out.UUID[0], out.UUID[1] = 0x0d, 0x18
				out.Start, out.End = 1, 5
				return 1
			case 1:
				out.UUIDLen = 16
				// wire order is little-endian: reverse the canonical bytes
				for i := 0; i < 16; i++ {
					out.UUID[i] = vendor[15-i]
				}
				out.Start, out.End = 6, 9
				return 1
			}
			return 0 // missing third record: loop breaks
		})
		svcs, err := Services(3)
		if err != nil {
			t.Fatalf("Services = %v", err)
		}
		if gotConn != 3 || gotOp == 0 {
			t.Fatalf("discSvcs conn=%d op=%d", gotConn, gotOp)
		}
		if len(svcs) != 2 {
			t.Fatalf("Services returned %d records, want 2", len(svcs))
		}
		if svcs[0].UUID != UUID16(0x180d) || svcs[0].Handle != 1 || svcs[0].End != 5 {
			t.Fatalf("svcs[0] = %+v", svcs[0])
		}
		if svcs[1].UUID != UUID128(vendor) || svcs[1].Handle != 6 || svcs[1].End != 9 {
			t.Fatalf("svcs[1] = %+v", svcs[1])
		}
	})
	t.Run("timeout", func(t *testing.T) {
		advanceClock(t)
		override(t, &discSvcs, func(connID, opID uint32) int32 { return 0 })
		if _, err := Services(1); err != ErrTimeout {
			t.Fatalf("Services = %v, want ErrTimeout", err)
		}
	})
}

func TestCharacteristics(t *testing.T) {
	setReady(t, 1)
	if _, err := Characteristics(1, UUID{}); !errors.Is(err, ErrBadUUID) {
		t.Fatalf("Characteristics(zero) = %v, want ErrBadUUID", err)
	}
	t.Run("not found", func(t *testing.T) {
		override(t, &svcCount, func(connID uint32) int32 { return 1 })
		override(t, &svcAt, func(connID uint32, idx int32, out *svcRec) int32 {
			out.UUIDLen = 2
			out.UUID[0], out.UUID[1] = 0x00, 0x18
			return 1
		})
		if _, err := Characteristics(1, UUID16(0xfff0)); err != ErrNotFound {
			t.Fatalf("Characteristics = %v, want ErrNotFound", err)
		}
		// svcAt reports a missing record: the loop breaks, still not found.
		override(t, &svcAt, func(connID uint32, idx int32, out *svcRec) int32 { return 0 })
		if _, err := Characteristics(1, UUID16(0xfff0)); err != ErrNotFound {
			t.Fatalf("Characteristics = %v, want ErrNotFound", err)
		}
	})
	foundSvc := func(t *testing.T) {
		override(t, &svcCount, func(connID uint32) int32 { return 1 })
		override(t, &svcAt, func(connID uint32, idx int32, out *svcRec) int32 {
			out.UUIDLen = 2
			out.UUID[0], out.UUID[1] = 0xf0, 0xff // fff0
			out.Start, out.End = 10, 20
			return 1
		})
	}
	t.Run("submit error", func(t *testing.T) {
		foundSvc(t)
		override(t, &discChrs, func(connID uint32, startHandle, endHandle uint16, opID uint32) int32 { return 0x03 })
		if _, err := Characteristics(1, UUID16(0xfff0)); Status(err) != 0x03 {
			t.Fatalf("Characteristics = %v, want status 0x03", err)
		}
	})
	t.Run("event status error", func(t *testing.T) {
		foundSvc(t)
		override(t, &discChrs, func(connID uint32, startHandle, endHandle uint16, opID uint32) int32 {
			dispatch(Event{Kind: EvDiscDone, OpID: OpID(opID), Status: 0x04})
			return 0
		})
		if _, err := Characteristics(1, UUID16(0xfff0)); Status(err) != 0x04 {
			t.Fatalf("Characteristics = %v, want status 0x04", err)
		}
	})
	t.Run("success with records", func(t *testing.T) {
		foundSvc(t)
		var gotConn uint32
		var gotStart, gotEnd uint16
		override(t, &discChrs, func(connID uint32, startHandle, endHandle uint16, opID uint32) int32 {
			gotConn, gotStart, gotEnd = connID, startHandle, endHandle
			dispatch(Event{Kind: EvDiscDone, OpID: OpID(opID)})
			return 0
		})
		override(t, &chrCount, func(connID uint32) int32 { return 3 })
		override(t, &chrAt, func(connID uint32, idx int32, out *chrRec) int32 {
			if idx == 2 {
				return 0 // break path
			}
			out.UUIDLen = 2
			out.UUID[0], out.UUID[1] = byte(0xf1+idx), 0xff
			out.Def, out.Value = uint16(11+idx*2), uint16(12+idx*2)
			out.Properties = PropRead
			return 1
		})
		chars, err := Characteristics(5, UUID16(0xfff0))
		if err != nil {
			t.Fatalf("Characteristics = %v", err)
		}
		if gotConn != 5 || gotStart != 10 || gotEnd != 20 {
			t.Fatalf("discChrs conn=%d range=%d..%d", gotConn, gotStart, gotEnd)
		}
		if len(chars) != 2 {
			t.Fatalf("Characteristics returned %d records, want 2", len(chars))
		}
		if chars[1].UUID != UUID16(0xfff2) || chars[1].DeclHandle != 13 || chars[1].ValueHandle != 14 || chars[1].Properties != PropRead {
			t.Fatalf("chars[1] = %+v", chars[1])
		}
	})
	t.Run("timeout", func(t *testing.T) {
		foundSvc(t)
		advanceClock(t)
		override(t, &discChrs, func(connID uint32, startHandle, endHandle uint16, opID uint32) int32 { return 0 })
		if _, err := Characteristics(1, UUID16(0xfff0)); err != ErrTimeout {
			t.Fatalf("Characteristics = %v, want ErrTimeout", err)
		}
	})
}

func TestRead(t *testing.T) {
	setReady(t, 1)
	chr := Characteristic{ValueHandle: 7}
	t.Run("submit error", func(t *testing.T) {
		override(t, &readAttr, func(connID uint32, handle uint16, opID uint32) int32 { return 0x03 })
		if _, err := Read(1, chr); Status(err) != 0x03 {
			t.Fatalf("Read = %v, want status 0x03", err)
		}
	})
	t.Run("status error", func(t *testing.T) {
		override(t, &readAttr, func(connID uint32, handle uint16, opID uint32) int32 {
			dispatch(Event{Kind: EvReadDone, OpID: OpID(opID), Status: 0x05})
			return 0
		})
		if _, err := Read(1, chr); Status(err) != 0x05 {
			t.Fatalf("Read = %v, want status 0x05", err)
		}
	})
	t.Run("success", func(t *testing.T) {
		var gotConn uint32
		var gotHandle uint16
		override(t, &readAttr, func(connID uint32, handle uint16, opID uint32) int32 {
			gotConn, gotHandle = connID, handle
			ev := Event{Kind: EvReadDone, OpID: OpID(opID), DataLen: 3}
			copy(ev.Data[:], "xyz")
			dispatch(ev)
			return 0
		})
		v, err := Read(2, chr)
		if err != nil || string(v) != "xyz" {
			t.Fatalf("Read = %q, %v", v, err)
		}
		if gotConn != 2 || gotHandle != 7 {
			t.Fatalf("readAttr conn=%d handle=%d", gotConn, gotHandle)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		advanceClock(t)
		override(t, &readAttr, func(connID uint32, handle uint16, opID uint32) int32 { return 0 })
		if _, err := Read(1, chr); err != ErrTimeout {
			t.Fatalf("Read = %v, want ErrTimeout", err)
		}
	})
}

func TestWritePaths(t *testing.T) {
	setReady(t, 1)
	override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
		return 0x03
	})
	if err := WriteWithResponse(1, Characteristic{ValueHandle: 7}, []byte("x")); Status(err) != 0x03 {
		t.Fatalf("WriteWithResponse = %v, want status 0x03", err)
	}
	if err := WriteWithoutResponse(1, Characteristic{ValueHandle: 7}, []byte("x")); Status(err) != 0x03 {
		t.Fatalf("WriteWithoutResponse = %v, want status 0x03", err)
	}

	var gotConn uint32
	var gotHandle uint16
	var gotData []byte
	var gotMode int32
	var gotNilData bool
	okWrite := func(t *testing.T) {
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			gotConn, gotHandle, gotMode = connID, handle, mode
			gotNilData = data == nil
			gotData = nil
			if data != nil {
				gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			}
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID)})
			return 0
		})
	}

	t.Run("Write picks with-response", func(t *testing.T) {
		okWrite(t)
		chr := Characteristic{ValueHandle: 7, Properties: PropWrite | PropWriteNoRsp}
		if err := Write(3, chr, []byte("hi")); err != nil {
			t.Fatalf("Write = %v", err)
		}
		if gotConn != 3 || gotHandle != 7 || gotMode != int32(writeWithResponse) || string(gotData) != "hi" {
			t.Fatalf("writeAttr conn=%d handle=%d mode=%d data=%q", gotConn, gotHandle, gotMode, gotData)
		}
	})
	t.Run("Write picks without-response", func(t *testing.T) {
		okWrite(t)
		chr := Characteristic{ValueHandle: 8, Properties: PropWriteNoRsp}
		if err := Write(3, chr, []byte("hi")); err != nil {
			t.Fatalf("Write = %v", err)
		}
		if gotMode != int32(writeWithoutResponse) || gotHandle != 8 {
			t.Fatalf("writeAttr handle=%d mode=%d", gotHandle, gotMode)
		}
	})
	t.Run("WriteWithResponse explicit", func(t *testing.T) {
		okWrite(t)
		if err := WriteWithResponse(3, Characteristic{ValueHandle: 8}, []byte("a")); err != nil {
			t.Fatalf("WriteWithResponse = %v", err)
		}
		if gotMode != int32(writeWithResponse) {
			t.Fatalf("mode = %d", gotMode)
		}
	})
	t.Run("WriteWithoutResponse explicit", func(t *testing.T) {
		okWrite(t)
		if err := WriteWithoutResponse(3, Characteristic{ValueHandle: 8}, []byte("a")); err != nil {
			t.Fatalf("WriteWithoutResponse = %v", err)
		}
		if gotMode != int32(writeWithoutResponse) {
			t.Fatalf("mode = %d", gotMode)
		}
	})
	t.Run("empty data sends nil pointer", func(t *testing.T) {
		okWrite(t)
		if err := WriteWithResponse(3, Characteristic{ValueHandle: 8}, nil); err != nil {
			t.Fatalf("WriteWithResponse(empty) = %v", err)
		}
		if !gotNilData {
			t.Fatal("empty write passed a non-nil data pointer")
		}
	})
	t.Run("completion status error", func(t *testing.T) {
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID), Status: 0x07})
			return 0
		})
		if err := WriteWithResponse(3, Characteristic{ValueHandle: 8}, []byte("a")); Status(err) != 0x07 {
			t.Fatalf("Write = %v, want status 0x07", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		advanceClock(t)
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			return 0
		})
		if err := WriteWithResponse(3, Characteristic{ValueHandle: 8}, []byte("a")); err != ErrTimeout {
			t.Fatalf("Write = %v, want ErrTimeout", err)
		}
	})
}

func TestSubscribeCharAndUnsubscribe(t *testing.T) {
	setReady(t, 1)
	t.Run("cccd notify", func(t *testing.T) {
		var gotHandle uint16
		var gotData []byte
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			gotHandle = handle
			gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID)})
			return 0
		})
		sub, err := SubscribeChar(5, Characteristic{ValueHandle: 10, Properties: PropNotify})
		if err != nil {
			t.Fatalf("SubscribeChar = %v", err)
		}
		defer Unsubscribe(sub)
		if gotHandle != 11 || gotData[0] != 1 || gotData[1] != 0 {
			t.Fatalf("CCCD write handle=%d data=%v, want 11 [1 0]", gotHandle, gotData)
		}
		if !sub.delivers(&Event{Kind: EvNotify, ConnID: 5, AttHandle: 10}) {
			t.Fatal("char subscription did not take its own notification")
		}
	})
	t.Run("cccd indicate", func(t *testing.T) {
		var gotData []byte
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID)})
			return 0
		})
		sub, err := SubscribeChar(5, Characteristic{ValueHandle: 10, Properties: PropIndicate})
		if err != nil {
			t.Fatalf("SubscribeChar = %v", err)
		}
		if gotData[0] != 2 || gotData[1] != 0 {
			t.Fatalf("CCCD write data=%v, want [2 0]", gotData)
		}
		sub.Close()
	})
	t.Run("write refused retires subscription", func(t *testing.T) {
		before := len(subscribers)
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			return 0x03
		})
		if _, err := SubscribeChar(5, Characteristic{ValueHandle: 10, Properties: PropNotify}); Status(err) != 0x03 {
			t.Fatalf("SubscribeChar = %v, want status 0x03", err)
		}
		if len(subscribers) != before {
			t.Fatalf("failed SubscribeChar leaked a subscription (%d -> %d)", before, len(subscribers))
		}
	})
	t.Run("unsubscribe plain", func(t *testing.T) {
		sub := Subscribe(EvAdv)
		before := len(subscribers)
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			t.Fatal("plain subscription wrote a CCCD")
			return 0
		})
		if err := Unsubscribe(sub); err != nil {
			t.Fatalf("Unsubscribe = %v", err)
		}
		if len(subscribers) != before-1 {
			t.Fatalf("Unsubscribe left the subscription in the fan-out")
		}
	})
	t.Run("unsubscribe char writes off", func(t *testing.T) {
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID)})
			return 0
		})
		sub, err := SubscribeChar(5, Characteristic{ValueHandle: 10, Properties: PropNotify})
		if err != nil {
			t.Fatalf("SubscribeChar = %v", err)
		}
		var gotHandle uint16
		var gotData []byte
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			gotHandle = handle
			gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			dispatch(Event{Kind: EvWriteDone, OpID: OpID(opID)})
			return 0
		})
		if err := Unsubscribe(sub); err != nil {
			t.Fatalf("Unsubscribe = %v", err)
		}
		if gotHandle != 11 || gotData[0] != 0 || gotData[1] != 0 {
			t.Fatalf("unsubscribe write handle=%d data=%v, want 11 [0 0]", gotHandle, gotData)
		}
		// Error from the CCCD write is reported but the subscription is gone.
		sub2, err := SubscribeChar(5, Characteristic{ValueHandle: 10, Properties: PropNotify})
		if err != nil {
			t.Fatalf("SubscribeChar = %v", err)
		}
		override(t, &writeAttr, func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
			return 0x07
		})
		before := len(subscribers)
		if err := Unsubscribe(sub2); Status(err) != 0x07 {
			t.Fatalf("Unsubscribe = %v, want status 0x07", err)
		}
		if len(subscribers) != before-1 {
			t.Fatal("failed Unsubscribe left the subscription in the fan-out")
		}
	})
}

func TestMTU(t *testing.T) {
	if _, err := MTU(1); err != ErrNotReady {
		t.Fatalf("MTU before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &mtuGet, func(connID uint32, out *int32) int32 { return 0x07 })
	if _, err := MTU(1); Status(err) != 0x07 {
		t.Fatalf("MTU = %v, want status 0x07", err)
	}
	override(t, &mtuGet, func(connID uint32, out *int32) int32 { *out = 247; return 0 })
	if mtu, err := MTU(1); err != nil || mtu != 247 {
		t.Fatalf("MTU = %d, %v", mtu, err)
	}
}
