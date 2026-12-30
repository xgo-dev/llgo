// Host-build tests for the peripheral half, the mailbox fan-out and the name
// tables of ble, driving the real paths against scripted binding fakes.
package ble

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestStartAdvertising(t *testing.T) {
	t.Run("bad payload before stack state", func(t *testing.T) {
		_, err := StartAdvertising(AdvParams{AdvData: make([]byte, MaxAdvData+1)})
		if !errors.Is(err, ErrTooMany) {
			t.Fatalf("StartAdvertising(oversize) = %v, want ErrTooMany", err)
		}
	})
	t.Run("not ready", func(t *testing.T) {
		setReady(t, 0)
		if _, err := StartAdvertising(AdvParams{}); err != ErrNotReady {
			t.Fatalf("StartAdvertising before ready = %v, want ErrNotReady", err)
		}
	})
	setReady(t, 1)
	t.Run("submit error", func(t *testing.T) {
		override(t, &advStart, func(adv *uint8, advLen int32, rsp *uint8, rspLen, itvlMs, connectable int32, opID uint32) int32 {
			return 0x03
		})
		if _, err := StartAdvertising(AdvParams{}); Status(err) != 0x03 {
			t.Fatalf("StartAdvertising = %v, want status 0x03", err)
		}
	})

	type captured struct {
		adv, rsp   []byte
		rspNil     bool
		itvl, conn int32
		op         uint32
	}
	capture := func(t *testing.T) *captured {
		c := &captured{}
		override(t, &advStart, func(adv *uint8, advLen int32, rsp *uint8, rspLen, itvlMs, connectable int32, opID uint32) int32 {
			if advLen > 0 {
				c.adv = append([]byte{}, unsafe.Slice(adv, int(advLen))...)
			}
			c.rspNil = rsp == nil
			if rspLen > 0 {
				c.rsp = append([]byte{}, unsafe.Slice(rsp, int(rspLen))...)
			}
			c.itvl, c.conn, c.op = itvlMs, connectable, opID
			return 0
		})
		return c
	}

	t.Run("defaults", func(t *testing.T) {
		c := capture(t)
		op, err := StartAdvertising(AdvParams{})
		if err != nil || op == 0 {
			t.Fatalf("StartAdvertising = %d, %v", op, err)
		}
		if c.itvl != DefaultAdvIntervalMs || c.conn != 1 || OpID(c.op) != op {
			t.Fatalf("advStart args itvl=%d conn=%d op=%d", c.itvl, c.conn, c.op)
		}
		if want := []byte{0x02, 0x01, advFlagsGeneral}; string(c.adv) != string(want) {
			t.Fatalf("adv = %v, want %v", c.adv, want)
		}
		if !c.rspNil {
			t.Fatal("empty scan response passed a non-nil pointer")
		}
	})
	t.Run("interval clamp low and non-connectable", func(t *testing.T) {
		c := capture(t)
		if _, err := StartAdvertising(AdvParams{IntervalMs: 5, NonConnectable: true}); err != nil {
			t.Fatalf("StartAdvertising = %v", err)
		}
		if c.itvl != 20 || c.conn != 0 {
			t.Fatalf("itvl=%d conn=%d, want 20/0", c.itvl, c.conn)
		}
	})
	t.Run("interval clamp high", func(t *testing.T) {
		c := capture(t)
		if _, err := StartAdvertising(AdvParams{IntervalMs: 20000}); err != nil {
			t.Fatalf("StartAdvertising = %v", err)
		}
		if c.itvl != 10240 {
			t.Fatalf("itvl=%d, want 10240", c.itvl)
		}
	})
	t.Run("name in adv", func(t *testing.T) {
		c := capture(t)
		if _, err := StartAdvertising(AdvParams{Name: "hi"}); err != nil {
			t.Fatalf("StartAdvertising = %v", err)
		}
		want := []byte{0x02, 0x01, advFlagsGeneral, 0x03, 0x09, 'h', 'i'}
		if string(c.adv) != string(want) || !c.rspNil {
			t.Fatalf("adv=%v rspNil=%v, want name appended", c.adv, c.rspNil)
		}
	})
	t.Run("name in scan response", func(t *testing.T) {
		c := capture(t)
		nearly := make([]byte, MaxAdvData-4)
		if _, err := StartAdvertising(AdvParams{Name: "012345678901234567890123456789", AdvData: nearly}); err != nil {
			t.Fatalf("StartAdvertising = %v", err)
		}
		if c.rspNil || len(c.rsp) == 0 {
			t.Fatal("overflowing name did not reach the scan response")
		}
	})
}

func TestStopAdvertising(t *testing.T) {
	setReady(t, 0)
	if err := StopAdvertising(); err != ErrNotReady {
		t.Fatalf("StopAdvertising before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &advStop, func(opID uint32) int32 { return 0x02 })
	if err := StopAdvertising(); Status(err) != 0x02 {
		t.Fatalf("StopAdvertising = %v, want status 0x02", err)
	}
	var gotOp uint32
	override(t, &advStop, func(opID uint32) int32 { gotOp = opID; return 0 })
	if err := StopAdvertising(); err != nil || gotOp == 0 {
		t.Fatalf("StopAdvertising = %v, op=%d", err, gotOp)
	}
}

func TestCommitServices(t *testing.T) {
	svc := UUID16(0xfff0)
	chr := UUID16(0xfff1)
	setup := func(t *testing.T) {
		t.Helper()
		resetRegistry()
		t.Cleanup(resetRegistry)
		if err := AddService(svc, 8); err != nil {
			t.Fatalf("AddService = %v", err)
		}
		if err := AddCharacteristic(svc, chr, PropNotify); err != nil {
			t.Fatalf("AddCharacteristic = %v", err)
		}
		setReady(t, 1)
	}

	t.Run("submit error", func(t *testing.T) {
		setup(t)
		override(t, &gattsDeclare, func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchr int32, opID uint32) int32 {
			return 0x03
		})
		if err := CommitServices(); Status(err) != 0x03 {
			t.Fatalf("CommitServices = %v, want status 0x03", err)
		}
		if committed {
			t.Fatal("failed commit set committed")
		}
	})
	t.Run("event status error", func(t *testing.T) {
		setup(t)
		override(t, &gattsDeclare, func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchr int32, opID uint32) int32 {
			dispatch(Event{Kind: EvServicesDone, OpID: OpID(opID), Status: 0x04})
			return 0
		})
		if err := CommitServices(); Status(err) != 0x04 {
			t.Fatalf("CommitServices = %v, want status 0x04", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		setup(t)
		advanceClock(t)
		override(t, &gattsDeclare, func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchr int32, opID uint32) int32 {
			return 0
		})
		if err := CommitServices(); err != ErrTimeout {
			t.Fatalf("CommitServices = %v, want ErrTimeout", err)
		}
	})
	t.Run("success assigns handles", func(t *testing.T) {
		setup(t)
		var gotNSvc, gotNChr int32
		var svcWire gsvcWire
		var chrWire gchrWire
		override(t, &gattsDeclare, func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchr int32, opID uint32) int32 {
			gotNSvc, gotNChr = nsvc, nchr
			svcWire = *svcs
			chrWire = *chrs
			dispatch(Event{Kind: EvServicesDone, OpID: OpID(opID)})
			return 0
		})
		override(t, &gattsAttr, func(idx int32, out *uint16) int32 {
			if idx == 0 {
				*out = 16
				return 1
			}
			return 0
		})
		if err := CommitServices(); err != nil {
			t.Fatalf("CommitServices = %v", err)
		}
		if !committed {
			t.Fatal("CommitServices did not freeze the registry")
		}
		if gotNSvc != 1 || gotNChr != 1 {
			t.Fatalf("gattsDeclare nsvc=%d nchr=%d, want 1/1", gotNSvc, gotNChr)
		}
		if svcWire.Len != 2 || svcWire.NChars != 1 || svcWire.UUID[0] != 0xf0 || svcWire.UUID[1] != 0xff {
			t.Fatalf("svcWire = %+v", svcWire)
		}
		if chrWire.Len != 2 || chrWire.Props != PropNotify || chrWire.UUID[0] != 0xf1 || chrWire.UUID[1] != 0xff {
			t.Fatalf("chrWire = %+v", chrWire)
		}
		if h, err := LocalHandle(chr); err != nil || h != 16 {
			t.Fatalf("LocalHandle = %d, %v; want 16", h, err)
		}
		// A second commit is refused: the table is already live.
		if err := CommitServices(); !errors.Is(err, ErrBadValue) {
			t.Fatalf("second CommitServices = %v, want ErrBadValue", err)
		}
	})
	t.Run("service without characteristics", func(t *testing.T) {
		resetRegistry()
		t.Cleanup(resetRegistry)
		if err := AddService(svc, 4); err != nil {
			t.Fatalf("AddService = %v", err)
		}
		setReady(t, 1)
		var chrPtrNil bool
		var nchr int32 = -1
		override(t, &gattsDeclare, func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchrIn int32, opID uint32) int32 {
			chrPtrNil = chrs == nil
			nchr = nchrIn
			dispatch(Event{Kind: EvServicesDone, OpID: OpID(opID)})
			return 0
		})
		if err := CommitServices(); err != nil {
			t.Fatalf("CommitServices = %v", err)
		}
		if !chrPtrNil || nchr != 0 {
			t.Fatalf("gattsDeclare chrs nil=%v nchr=%d, want nil/0", chrPtrNil, nchr)
		}
	})
}

func TestWriteCharValueAndNotify(t *testing.T) {
	setup := func(t *testing.T) {
		t.Helper()
		resetRegistry()
		t.Cleanup(resetRegistry)
		gchrs = []gchrReg{
			{svc: 0, uuid: UUID16(0xfff1), props: PropRead | PropNotify, handle: 16},
			{svc: 0, uuid: UUID16(0xfff2), props: PropIndicate, handle: 20},
		}
		gsvcs = []gsvcReg{{uuid: UUID16(0xfff0), numHandles: 8, nchars: 2}}
		committed = true
		setReady(t, 1)
	}

	t.Run("write value unknown handle", func(t *testing.T) {
		setup(t)
		if err := WriteCharValue(99, []byte("x")); err != ErrNotFound {
			t.Fatalf("WriteCharValue = %v, want ErrNotFound", err)
		}
	})
	t.Run("write value error", func(t *testing.T) {
		setup(t)
		override(t, &gattsValue, func(handle uint16, data *uint8, n int32) int32 { return 0x07 })
		if err := WriteCharValue(16, []byte("x")); Status(err) != 0x07 {
			t.Fatalf("WriteCharValue = %v, want status 0x07", err)
		}
	})
	t.Run("write value success", func(t *testing.T) {
		setup(t)
		var gotHandle uint16
		var gotData []byte
		var gotNil bool
		override(t, &gattsValue, func(handle uint16, data *uint8, n int32) int32 {
			gotHandle = handle
			gotNil = data == nil
			if data != nil {
				gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			}
			return 0
		})
		if err := WriteCharValue(16, []byte("hi")); err != nil {
			t.Fatalf("WriteCharValue = %v", err)
		}
		if gotHandle != 16 || string(gotData) != "hi" || gotNil {
			t.Fatalf("gattsValue handle=%d data=%q nil=%v", gotHandle, gotData, gotNil)
		}
		if err := WriteCharValue(16, nil); err != nil {
			t.Fatalf("WriteCharValue(empty) = %v", err)
		}
		if !gotNil {
			t.Fatal("empty WriteCharValue passed a non-nil data pointer")
		}
	})

	t.Run("notify unknown handle", func(t *testing.T) {
		setup(t)
		if err := Notify(1, 99, []byte("x")); err != ErrNotFound {
			t.Fatalf("Notify = %v, want ErrNotFound", err)
		}
	})
	t.Run("notify wrong property", func(t *testing.T) {
		setup(t)
		if err := Notify(1, 20, []byte("x")); !errors.Is(err, ErrBadProperty) {
			t.Fatalf("Notify(indicate-only) = %v, want ErrBadProperty", err)
		}
		if err := Indicate(1, 16, []byte("x")); !errors.Is(err, ErrBadProperty) {
			t.Fatalf("Indicate(notify-only) = %v, want ErrBadProperty", err)
		}
	})
	t.Run("notify and indicate submit", func(t *testing.T) {
		setup(t)
		var gotConn uint32
		var gotHandle uint16
		var gotData []byte
		var gotInd int32
		var gotNil bool
		override(t, &gattsNotify, func(connID uint32, handle uint16, data *uint8, n, indicate int32) int32 {
			gotConn, gotHandle, gotInd = connID, handle, indicate
			gotNil = data == nil
			if data != nil {
				gotData = append([]byte{}, unsafe.Slice(data, int(n))...)
			}
			return 0
		})
		if err := Notify(3, 16, []byte("ab")); err != nil {
			t.Fatalf("Notify = %v", err)
		}
		if gotConn != 3 || gotHandle != 16 || gotInd != 0 || string(gotData) != "ab" || gotNil {
			t.Fatalf("gattsNotify conn=%d handle=%d ind=%d data=%q nil=%v", gotConn, gotHandle, gotInd, gotData, gotNil)
		}
		if err := Indicate(3, 20, nil); err != nil {
			t.Fatalf("Indicate = %v", err)
		}
		if gotInd != 1 || !gotNil {
			t.Fatalf("gattsNotify ind=%d nil=%v, want 1/true", gotInd, gotNil)
		}
	})
	t.Run("notify submission error", func(t *testing.T) {
		setup(t)
		override(t, &gattsNotify, func(connID uint32, handle uint16, data *uint8, n, indicate int32) int32 {
			return 0x07
		})
		if err := Notify(1, 16, []byte("x")); Status(err) != 0x07 {
			t.Fatalf("Notify = %v, want status 0x07", err)
		}
	})
}

func TestDisconnectPeer(t *testing.T) {
	setReady(t, 0)
	if err := DisconnectPeer(1); err != ErrNotReady {
		t.Fatalf("DisconnectPeer before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &gattsClose, func(connID uint32) int32 { return 0x07 })
	if err := DisconnectPeer(1); Status(err) != 0x07 {
		t.Fatalf("DisconnectPeer = %v, want status 0x07", err)
	}
	var gotConn uint32
	override(t, &gattsClose, func(connID uint32) int32 { gotConn = connID; return 0 })
	if err := DisconnectPeer(4); err != nil || gotConn != 4 {
		t.Fatalf("DisconnectPeer = %v, conn=%d", err, gotConn)
	}
}

func TestSetSecurityParams(t *testing.T) {
	setReady(t, 0)
	if err := SetSecurityParams(SecurityParams{}); err != ErrNotReady {
		t.Fatalf("SetSecurityParams before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &securityParams, func(ioCap, mitm, bond int32, passkey uint32, keySize int32) int32 {
		return 0x102
	})
	if err := SetSecurityParams(SecurityParams{}); errCodeOf(err) != 0x102 {
		t.Fatalf("SetSecurityParams = %v, want 0x102", err)
	}

	cases := []struct {
		name        string
		p           SecurityParams
		ioCap, mitm int32
		bond        int32
		passkey     uint32
		keySize     int32
	}{
		{"defaults", SecurityParams{}, 0, 0, 0, 0, 16},
		{"mitm bond", SecurityParams{IoCap: IoCapKeyboardDisplay, MITM: true, Bond: true, Passkey: 123456, KeySize: 12}, 4, 1, 1, 123456, 12},
		{"key too small clamps", SecurityParams{KeySize: 6}, 0, 0, 0, 0, 16},
		{"key too large clamps", SecurityParams{KeySize: 20}, 0, 0, 0, 0, 16},
		{"key min accepted", SecurityParams{KeySize: 7}, 0, 0, 0, 0, 7},
		{"passkey too large cleared", SecurityParams{Passkey: 1000000}, 0, 0, 0, 0, 16},
		{"passkey max accepted", SecurityParams{Passkey: 999999}, 0, 0, 0, 999999, 16},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotIoCap, gotMitm, gotBond int32
			var gotPasskey uint32
			var gotKeySize int32
			override(t, &securityParams, func(ioCap, mitm, bond int32, passkey uint32, keySize int32) int32 {
				gotIoCap, gotMitm, gotBond, gotPasskey, gotKeySize = ioCap, mitm, bond, passkey, keySize
				return 0
			})
			if err := SetSecurityParams(c.p); err != nil {
				t.Fatalf("SetSecurityParams = %v", err)
			}
			if gotIoCap != c.ioCap || gotMitm != c.mitm || gotBond != c.bond ||
				gotPasskey != c.passkey || gotKeySize != c.keySize {
				t.Fatalf("securityParams = %d/%d/%d/%d/%d, want %d/%d/%d/%d/%d",
					gotIoCap, gotMitm, gotBond, gotPasskey, gotKeySize,
					c.ioCap, c.mitm, c.bond, c.passkey, c.keySize)
			}
		})
	}
}

func TestRequestSecurity(t *testing.T) {
	setReady(t, 0)
	if err := RequestSecurity(1); err != ErrNotReady {
		t.Fatalf("RequestSecurity before ready = %v", err)
	}
	setReady(t, 1)
	override(t, &securityRequest, func(connID uint32) int32 { return 0x07 })
	if err := RequestSecurity(1); Status(err) != 0x07 {
		t.Fatalf("RequestSecurity = %v, want status 0x07", err)
	}
	var gotConn uint32
	override(t, &securityRequest, func(connID uint32) int32 { gotConn = connID; return 0 })
	if err := RequestSecurity(0x10004); err != nil || gotConn != 0x10004 {
		t.Fatalf("RequestSecurity = %v, conn=%#x", err, gotConn)
	}
}

func TestEventAccessors(t *testing.T) {
	ev := Event{Kind: EvAdv, Addr: [6]uint8{1, 2, 3, 4, 5, 6}, AddrType: 1, AdvLen: 3}
	copy(ev.Adv[:], "abc")
	if got := string(ev.AdvData()); got != "abc" {
		t.Fatalf("AdvData = %q", got)
	}
	if p := ev.Peer(); p.Addr != ev.Addr || p.AddrType != 1 {
		t.Fatalf("Peer = %+v", p)
	}
	ev2 := Event{Kind: EvNotify, DataLen: 2}
	copy(ev2.Data[:], "hi")
	if got := string(ev2.DataBytes()); got != "hi" {
		t.Fatalf("DataBytes = %q", got)
	}
	if got := (&Event{Kind: EvMtu, Status: 247}).MTU(); got != 247 {
		t.Fatalf("MTU = %d", got)
	}
}

func TestSubscriptions(t *testing.T) {
	t.Run("delivers filters", func(t *testing.T) {
		all := &Subscription{}
		if !all.delivers(&Event{Kind: EvAdv}) || !all.delivers(&Event{Kind: EvNotify}) {
			t.Fatal("empty kind list did not match everything")
		}
		filtered := &Subscription{kinds: []EventKind{EvAdv, EvConnect}}
		if !filtered.delivers(&Event{Kind: EvAdv}) || !filtered.delivers(&Event{Kind: EvConnect}) {
			t.Fatal("kind filter missed a listed kind")
		}
		if filtered.delivers(&Event{Kind: EvNotify}) {
			t.Fatal("kind filter took an unlisted kind")
		}
		if !filtered.delivers(&Event{Kind: EvOverflow}) {
			t.Fatal("overflow did not go to everyone")
		}
	})
	t.Run("dispatch and drop on full", func(t *testing.T) {
		sub := Subscribe(EvAdv)
		defer sub.Close()
		dispatch(Event{Kind: EvNotify})
		if _, ok := sub.pop(); ok {
			t.Fatal("dispatch delivered an unlisted kind")
		}
		dispatch(Event{Kind: EvAdv, OpID: 5})
		ev, ok := sub.pop()
		if !ok || ev.OpID != 5 {
			t.Fatalf("pop = %+v, %v", ev, ok)
		}
		for i := 0; i < SubQueueLen; i++ {
			dispatch(Event{Kind: EvAdv, OpID: OpID(i)})
		}
		dispatch(Event{Kind: EvAdv, OpID: 99}) // dropped, must not block
		if len(sub.ch) != SubQueueLen {
			t.Fatalf("queue length = %d, want %d", len(sub.ch), SubQueueLen)
		}
		ev, _ = sub.pop()
		if ev.OpID != 0 {
			t.Fatalf("first buffered event OpID = %d, want 0", ev.OpID)
		}
	})
	t.Run("close removes once and is idempotent", func(t *testing.T) {
		sub := Subscribe(EvAdv)
		sub.Close()
		before := len(subscribers)
		sub.Close() // already removed: harmless
		if len(subscribers) != before {
			t.Fatal("second Close changed the subscriber list")
		}
		for _, s := range subscribers {
			if s == sub {
				t.Fatal("Close left the subscription in the fan-out")
			}
		}
	})
	t.Run("next returns buffered event", func(t *testing.T) {
		sub := &Subscription{ch: make(chan Event, 1)}
		sub.ch <- Event{Kind: EvAdv, OpID: 3}
		ev, err := sub.Next(0)
		if err != nil || ev.OpID != 3 {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("next non-positive timeout on empty", func(t *testing.T) {
		sub := &Subscription{ch: make(chan Event, 1)}
		if _, err := sub.Next(0); err != ErrTimeout {
			t.Fatalf("Next(0) = %v, want ErrTimeout", err)
		}
	})
	t.Run("next waits and receives", func(t *testing.T) {
		sub := &Subscription{ch: make(chan Event, 1)}
		delivered := false
		override(t, &gosched, func() {
			if !delivered {
				delivered = true
				sub.ch <- Event{Kind: EvAdv, OpID: 8}
			}
		})
		ev, err := sub.Next(1000)
		if err != nil || ev.OpID != 8 {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("next times out", func(t *testing.T) {
		advanceClock(t)
		sub := &Subscription{ch: make(chan Event, 1)}
		if _, err := sub.Next(10); err != ErrTimeout {
			t.Fatalf("Next = %v, want ErrTimeout", err)
		}
	})
	t.Run("poller dispatches scripted events", func(t *testing.T) {
		events := make(chan Event, 4)
		override(t, &poll, func(out *Event) int32 {
			select {
			case ev := <-events:
				*out = ev
				return 1
			default:
				return 0
			}
		})
		override(t, &vTaskDelay, func(ticks uint32) {})
		sub := Subscribe(EvAdv)
		defer sub.Close()
		events <- Event{Kind: EvAdv, OpID: 42}
		ev, err := sub.Next(3000)
		if err != nil || ev.OpID != 42 {
			t.Fatalf("poller-delivered event = %+v, %v", ev, err)
		}
	})
}

func TestNextOpWrap(t *testing.T) {
	old := opSeq
	defer func() { opSeq = old }()
	opSeq = ^uint32(0)
	if op := nextOp(); op != 1 {
		t.Fatalf("nextOp after wrap = %d, want 1", op)
	}
	if op := nextOp(); op != 2 {
		t.Fatalf("nextOp = %d, want 2", op)
	}
}

func TestFindLocalChr(t *testing.T) {
	resetRegistry()
	t.Cleanup(resetRegistry)
	gchrs = []gchrReg{{uuid: UUID16(0xfff1), props: PropRead, handle: 16}}
	if reg, ok := findLocalChr(16); !ok || reg.uuid != UUID16(0xfff1) {
		t.Fatalf("findLocalChr(16) = %+v, %v", reg, ok)
	}
	if _, ok := findLocalChr(17); ok {
		t.Fatal("findLocalChr(17) found a record")
	}
}

func TestDisconnectReasonNameAll(t *testing.T) {
	cases := map[int32]string{
		0x00: "success", 0x01: "unknown HCI error", 0x02: "unknown connection identifier",
		0x03: "hardware failure", 0x04: "page timeout", 0x05: "authentication failure",
		0x06: "PIN or key missing", 0x07: "memory capacity exceeded",
		0x08: "connection timeout (supervision timeout)", 0x09: "connection limit exceeded",
		0x0a: "synchronous connection limit exceeded", 0x0b: "connection already exists",
		0x0c: "command disallowed", 0x0d: "connection rejected: limited resources",
		0x0e: "connection rejected: security reasons", 0x0f: "connection rejected: unacceptable BD_ADDR",
		0x10: "connection accept timeout", 0x11: "unsupported feature or parameter value",
		0x12: "invalid HCI command parameters", 0x13: "remote user terminated the connection",
		0x14: "remote device terminated: low resources", 0x15: "remote device terminated: power off",
		0x16: "local host terminated the connection", 0x17: "repeated attempts",
		0x18: "pairing not allowed", 0x19: "unknown LMP PDU", 0x1a: "unsupported remote feature",
		0x1b: "unsupported LMP parameter value", 0x1c: "role change not allowed",
		0x1d: "LMP response timeout", 0x1e: "LMP error transaction collision",
		0x1f: "LMP PDU not allowed", 0x20: "encryption mode not acceptable",
		0x21: "link key cannot be changed", 0x22: "requested QoS not supported",
		0x23: "instant passed", 0x24: "pairing with unit key not supported",
		0x25: "different transaction collision", 0x28: "connection parameters unacceptable",
		0x29: "peer rejected: QoS parameters", 0x2a: "peer rejected: insufficient security",
		0x3b: "unacceptable connection interval", 0x3d: "MIC failure (link not secure)",
		0x3e: "connection failed to be established", 0x100: "connection establish failed",
		0x101: "LMP response timeout", 0x102: "connection cancelled",
		0x103: "no connection to cancel", 0x7e: "reason 0x7e", 0x1234: "reason 0x1234",
	}
	for code, want := range cases {
		if got := DisconnectReasonName(code); got != want {
			t.Errorf("DisconnectReasonName(%#x) = %q, want %q", code, got, want)
		}
	}
}

func TestErrNameAll(t *testing.T) {
	cases := map[int32]string{
		0: "ESP_OK", -1: "ESP_FAIL", 0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x106: "ESP_ERR_NOT_SUPPORTED",
		0x107: "ESP_ERR_TIMEOUT", 0x110D: "ESP_ERR_NVS_NO_FREE_PAGES",
		0x1110: "ESP_ERR_NVS_NEW_VERSION_FOUND", codeTimeout: "BLE_ERR_TIMEOUT",
		codeNotReady: "BLE_ERR_NOT_READY", codeBadUUID: "BLE_ERR_BAD_UUID",
		codeBadValue: "BLE_ERR_BAD_VALUE", codeBusy: "BLE_ERR_BUSY",
		codeBadProperty: "BLE_ERR_BAD_PROPERTY", codeNotFound: "BLE_ERR_NOT_FOUND",
		codeTooLong: "BLE_ERR_TOO_LONG", codeTooMany: "BLE_ERR_TOO_MANY",
		codeUnsupported: "BLE_ERR_UNSUPPORTED", 0x200: "esp_err 0x000200",
	}
	for code, want := range cases {
		if got := ErrName(code); got != want {
			t.Errorf("ErrName(%#x) = %q, want %q", code, got, want)
		}
	}
}

func TestNimbleNameAll(t *testing.T) {
	cases := map[int32]string{
		0x01: "BLE_HS_EAGAIN", 0x02: "BLE_HS_EALREADY", 0x03: "BLE_HS_EINVAL",
		0x04: "BLE_HS_EMSGSIZE", 0x05: "BLE_HS_ENOENT", 0x06: "BLE_HS_ENOMEM",
		0x07: "BLE_HS_ENOTCONN", 0x08: "BLE_HS_ENOTSUP", 0x09: "BLE_HS_EAPP",
		0x0A: "BLE_HS_EBADDATA", 0x0B: "BLE_HS_EOS", 0x0C: "BLE_HS_ECONTROLLER",
		0x0D: "BLE_HS_ETIMEOUT", 0x0E: "BLE_HS_EDONE", 0x0F: "BLE_HS_EBUSY",
		0x201: "HCI_UNKNOWN_HCI_CMD", 0x202: "HCI_UNKNOWN_CONN_ID",
		0x203: "HCI_HARDWARE_FAILURE", 0x205: "HCI_AUTH_FAILURE",
		0x206: "HCI_PIN_OR_KEY_MISSING", 0x208: "HCI_CONN_TIMEOUT",
		0x20C: "HCI_CONN_REJECTED", 0x213: "HCI_REMOTE_USER_TERM_CONN",
		0x216: "HCI_LOCAL_HOST_TERM_CONN", 0x222: "HCI_LMP_RESPONSE_TIMEOUT",
		0x228: "HCI_INSTANT_PASSED", 0x23B: "HCI_UNACCEPTABLE_CONN_PARAMS",
		0x23E: "HCI_CONN_FAILED_TO_BE_ESTABLISHED",
		0x105: "ATT 0x05", 0x2FF: "ATT 0xFF", 0x20: "nimble 0x000020",
	}
	for status, want := range cases {
		if got := ErrName(NimbleBase + status); got != want {
			t.Errorf("ErrName(NimbleBase+%#x) = %q, want %q", status, got, want)
		}
		if got := nimbleName(status); got != want {
			t.Errorf("nimbleName(%#x) = %q, want %q", status, got, want)
		}
	}
	if ErrStatus(0) != nil {
		t.Fatal("ErrStatus(0) != nil")
	}
}

func TestUUIDEdgeCases(t *testing.T) {
	// A 32-bit alias form whose upper half is non-zero stays 128-bit.
	u, err := ParseUUID("0001180d-0000-1000-8000-00805f9b34fb")
	if err != nil || u.Len() != 16 {
		t.Fatalf("32-bit alias = %v (len %d), err %v; want 128-bit", u, u.Len(), err)
	}
	var b [16]uint8
	if got := uuidFromWire(&b, 0); !got.IsZero() {
		t.Fatalf("uuidFromWire(n=0) = %v, want zero", got)
	}
	if got := uuidFromWire(&b, 5); !got.IsZero() {
		t.Fatalf("uuidFromWire(n=5) = %v, want zero", got)
	}
	_ = esperr.Code(ErrBadUUID)
}
