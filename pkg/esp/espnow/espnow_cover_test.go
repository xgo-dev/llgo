//go:build !llgo || !baremetal

// Host coverage tests that drive espnow.go through a scripted driver: the
// bindings in espnow_stub.go are package-level variables, so each test swaps
// in a fake driver and checks the state transitions that follow.
package espnow

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, target *T, fake T) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}

func TestDefaultStubBindings(t *testing.T) {
	if glueABI() != glueABIVersion {
		t.Error("glueABI default body")
	}
	var u uint32
	var mac [6]uint8
	var aux, length int32
	if initNow() != errUnsupported || deinitNow() != errUnsupported {
		t.Error("initNow/deinitNow default body")
	}
	if version(&u) != errUnsupported {
		t.Error("version default body")
	}
	if send(&mac[0], nil, 1) != errUnsupported {
		t.Error("send default body")
	}
	if addPeer(&mac[0], nil, 1, 0, 0) != errUnsupported || delPeer(&mac[0]) != errUnsupported {
		t.Error("addPeer/delPeer default body")
	}
	if peerExists(&mac[0]) != 0 {
		t.Error("peerExists default body")
	}
	if peerNum(&aux, &aux) != errUnsupported {
		t.Error("peerNum default body")
	}
	if setPMK(&mac[0]) != errUnsupported || setPeerKey(&mac[0], &mac[0]) != errUnsupported {
		t.Error("setPMK/setPeerKey default body")
	}
	if setChannel(1) != errUnsupported {
		t.Error("setChannel default body")
	}
	ownMAC(&mac[0], 0)
	if poll(&aux, &mac[0], &aux, &mac[0], &length) != 0 {
		t.Error("poll default body")
	}
	vTaskDelay(1)
	gosched()
}

func TestErrNameExtraCodes(t *testing.T) {
	if got := ErrName(0x3003); got != "ESP_ERR_WIFI_NOT_STOPPED" {
		t.Errorf("ErrName(0x3003) = %q", got)
	}
	if got := ErrName(0x3004); got != "ESP_ERR_WIFI_IF" {
		t.Errorf("ErrName(0x3004) = %q", got)
	}
}

func TestInitPaths(t *testing.T) {
	initSentinels()

	// Glue ABI mismatch.
	override(t, &glueABI, func() int32 { return glueABIVersion + 1 })
	if err := Init(); !errors.Is(err, ErrGlueABI) {
		t.Errorf("Init(ABI mismatch) = %v, want ErrGlueABI", err)
	}
	override(t, &glueABI, func() int32 { return glueABIVersion })

	// Driver failure: pump must not start.
	override(t, &initNow, func() int32 { return errUnsupported })
	pumpRunning = false
	t.Cleanup(func() { pumpRunning = false })
	if err := Init(); esperr.Code(err) != errUnsupported {
		t.Errorf("Init(driver error) = %v", err)
	}
	if pumpRunning {
		t.Error("pump started after failed Init")
	}

	// Success with pumpRunning already set: no goroutine is spawned.
	pumpRunning = true
	override(t, &initNow, func() int32 { return 0 })
	if err := Init(); err != nil {
		t.Errorf("Init = %v", err)
	}

	// Success with pumpRunning clear: the pump goroutine starts; vTaskDelay
	// parks it so the host test does not busy-spin.
	park := make(chan struct{})
	parked := make(chan struct{}, 1)
	override(t, &poll, func(kind *int32, mac *uint8, aux *int32, data *uint8, length *int32) int32 {
		return 0
	})
	override(t, &vTaskDelay, func(uint32) {
		select {
		case parked <- struct{}{}:
		default:
		}
		<-park
	})
	override(t, &gosched, func() {})
	pumpRunning = false
	if err := Init(); err != nil {
		t.Errorf("Init(start pump) = %v", err)
	}
	if !pumpRunning {
		t.Error("pumpRunning not set after Init")
	}
	// The pump goroutine outlives the test: wait until it is parked inside
	// the stubbed vTaskDelay before the cleanup restores the function value,
	// or the restored no-op vTaskDelay lets it spin forever and pick up the
	// next test's vTaskDelay override.
	<-parked
}

func TestWaitPollsUntilTimeout(t *testing.T) {
	schedCalls, delays := 0, 0
	override(t, &gosched, func() { schedCalls++ })
	override(t, &vTaskDelay, func(uint32) { delays++ })
	r := &SendResult{Peer: [6]uint8{1}, ch: make(chan SendStatus, 1)}
	if st, err := r.Wait(250); st != SendFail || !errors.Is(err, ErrTimeout) {
		t.Fatalf("Wait = %v, %v", st, err)
	}
	if schedCalls != 3 || delays != 3 {
		t.Errorf("Wait polled %d/%d times, want 3/3", schedCalls, delays)
	}
	// A confirmation that arrives between quanta resolves the wait.
	r.ch <- SendSuccess
	if st, err := r.Wait(250); st != SendSuccess || err != nil {
		t.Errorf("Wait(delivered) = %v, %v", st, err)
	}
}

func TestDeinitAndQueries(t *testing.T) {
	mac := [6]uint8{1, 2, 3, 4, 5, 6}
	pending[mac] = append(pending[mac], &SendResult{Peer: mac, ch: make(chan SendStatus, 1)})
	t.Cleanup(func() { clear(pending) })

	override(t, &deinitNow, func() int32 { return 0x3065 })
	if err := Deinit(); esperr.Code(err) != 0x3065 {
		t.Errorf("Deinit error = %v", err)
	}
	if len(pending[mac]) != 1 {
		t.Error("failed Deinit cleared pending results")
	}
	override(t, &deinitNow, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Errorf("Deinit = %v", err)
	}
	if len(pending) != 0 {
		t.Error("Deinit did not clear pending results")
	}

	// PeerCount success.
	override(t, &peerNum, func(total, enc *int32) int32 { *total, *enc = 3, 1; return 0 })
	if pn, err := PeerCount(); err != nil || pn.Total != 3 || pn.Encrypted != 1 {
		t.Errorf("PeerCount = %+v, %v", pn, err)
	}

	// Version success.
	override(t, &version, func(out *uint32) int32 { *out = 2; return 0 })
	if v, err := Version(); err != nil || v != 2 {
		t.Errorf("Version = %d, %v", v, err)
	}
}

func TestSendPaths(t *testing.T) {
	clear(pending)
	t.Cleanup(func() { clear(pending) })
	peer := [6]uint8{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	payload := []byte{1, 2, 3}

	var gotLen int32
	var gotData []byte
	override(t, &send, func(mac *uint8, data *uint8, length int32) int32 {
		gotLen = length
		gotData = append([]byte(nil), unsafe.Slice(data, int(length))...)
		return 0
	})
	res, err := Send(peer, payload)
	if err != nil || res == nil {
		t.Fatalf("Send = %v, %v", res, err)
	}
	if gotLen != 3 || string(gotData) != "\x01\x02\x03" {
		t.Errorf("Send args len=%d data=% x", gotLen, gotData)
	}
	if len(pending[peer]) != 1 {
		t.Errorf("pending queue length = %d", len(pending[peer]))
	}

	// Failed Send removes the result from the pending queue.
	override(t, &send, func(mac *uint8, data *uint8, length int32) int32 { return 0x3067 })
	if res, err := Send(peer, payload); res != nil || esperr.Code(err) != 0x3067 {
		t.Errorf("Send failure = %v, %v", res, err)
	}
	if len(pending[peer]) != 1 {
		t.Errorf("pending queue after failed send = %d", len(pending[peer]))
	}

	// popPending: remove the middle entry, then a missing one.
	extra := &SendResult{Peer: peer, ch: make(chan SendStatus, 1)}
	pending[peer] = append(pending[peer], extra)
	popPending(peer, extra)
	if len(pending[peer]) != 1 {
		t.Errorf("popPending middle = %d entries", len(pending[peer]))
	}
	popPending(peer, extra) // not in the queue: no-op
	if len(pending[peer]) != 1 {
		t.Errorf("popPending missing = %d entries", len(pending[peer]))
	}
	// popPending on an unknown MAC.
	other := [6]uint8{9}
	popPending(other, extra)
	if len(pending) != 1 {
		t.Errorf("popPending unknown MAC touched pending: %v", pending)
	}
}

type stopPump struct{}

func TestPumpEvents(t *testing.T) {
	clear(pending)
	t.Cleanup(func() { clear(pending) })

	peer := [6]uint8{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}
	res := &SendResult{Peer: peer, ch: make(chan SendStatus, 1)}
	pending[peer] = []*SendResult{res}

	var recvFrom [6]uint8
	var recvData []byte
	SetRecvHandler(func(from [6]uint8, data []byte) {
		recvFrom = from
		recvData = append([]byte(nil), data...)
	})
	t.Cleanup(func() { SetRecvHandler(nil) })

	// Scripted ring: recv, send-done, overflow, then empty.
	script := []event{
		{Kind: EvRecv, MAC: peer, Aux: -40, Len: 3},
		{Kind: EvSendDone, MAC: peer, Aux: int32(SendSuccess)},
		{Kind: EvOverflow},
	}
	idx := 0
	override(t, &poll, func(kind *int32, mac *uint8, aux *int32, data *uint8, length *int32) int32 {
		if idx >= len(script) {
			return 0
		}
		ev := script[idx]
		idx++
		*kind = ev.Kind
		copy(unsafe.Slice(mac, 6), ev.MAC[:])
		*aux = ev.Aux
		*length = ev.Len
		if ev.Kind == EvRecv {
			copy(unsafe.Slice(data, 3), []byte("abc"))
		}
		return 1
	})
	schedCalls := 0
	override(t, &gosched, func() { schedCalls++ })
	override(t, &vTaskDelay, func(uint32) { panic(stopPump{}) })

	dropped0 := Dropped()
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("pumpEvents did not reach vTaskDelay")
			}
		}()
		pumpEvents()
	}()
	if recvFrom != peer || string(recvData) != "abc" {
		t.Errorf("recv handler got %x %q", recvFrom, recvData)
	}
	select {
	case st := <-res.ch:
		if st != SendSuccess {
			t.Errorf("send confirmation = %v", st)
		}
	default:
		t.Error("send result was not resolved")
	}
	if Dropped() != dropped0+1 {
		t.Errorf("Dropped = %d, want %d", Dropped(), dropped0+1)
	}
	if schedCalls == 0 {
		t.Error("gosched not called between pump passes")
	}

	// Handler unset: recv frames are drained without a callback.
	SetRecvHandler(nil)
	script = []event{{Kind: EvRecv, MAC: peer, Len: 1}}
	idx = 0
	func() {
		defer func() { recover() }()
		pumpEvents()
	}()
}
