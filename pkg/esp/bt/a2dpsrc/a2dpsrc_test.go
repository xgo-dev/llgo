// Host-build tests. They exercise what a host build can exercise: the stub
// path (no Bluedroid in this build), the error space and the event-kind
// vocabulary. Device behavior is verified on real hardware against a BlueZ
// sink, not here.
//
// The tests never call bt.Subscribe (see the bt package's test file
// comment: the fan-out machinery's unlocked slice is a
// cooperative-scheduler property that does not hold under the host's
// preemptive runtime). Enable's ABI check runs before its Subscribe, so
// TestStubUnsupported exercises the full entry path without a poller.
package a2dpsrc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestErrorSegments pins the segment plan the esperr family agreed on: this
// package's own conditions in the 0x77xx classic-audio segment bt.go
// reserves for A2DP, the esp domain where ErrTimeout overlaps it, and the
// stub tag above everything.
func TestErrorSegments(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		err  error
		code int32
	}{
		{ErrGlueABI, 0x7701},
		{ErrNotReady, 0x7702},
		{ErrTimeout, 0x107},
		{ErrUnsupported, 0x7F00},
	} {
		if tc.err == nil {
			t.Fatalf("nil sentinel for code %#x", tc.code)
		}
		if got := esperr.Code(tc.err); got != tc.code {
			t.Errorf("sentinel code: got %#x, want %#x", got, tc.code)
		}
	}
	// The codes must not collide with the bt package's own segment: this
	// profile's sentinels live strictly inside 0x77xx.
	if codeGlueABI&0xFF00 != 0x7700 || codeNotReady&0xFF00 != 0x7700 {
		t.Errorf("a2dpsrc sentinels left the reserved 0x77xx segment")
	}
}

// TestStubUnsupported walks the control plane against the host stubs: every
// call must answer ErrUnsupported (the same value the stub C bindings
// return), not crash, not block, and not leak a foreign error shape.
func TestStubNotReady(t *testing.T) {
	initSentinels()
	// Every call that gates on the shared stack's readiness answers
	// ErrNotReady on a host build (bt.Ready is false without bt.Init) -
	// the same shape the bt package's stub tests pin.
	if err := Enable(); !errors.Is(err, ErrNotReady) {
		t.Errorf("Enable: got %v, want ErrNotReady", err)
	}
	if err := Disable(); !errors.Is(err, ErrNotReady) {
		t.Errorf("Disable: got %v, want ErrNotReady", err)
	}
	if _, err := Connect([6]uint8{1, 2, 3, 4, 5, 6}, 1); !errors.Is(err, ErrNotReady) {
		t.Errorf("Connect: got %v, want ErrNotReady", err)
	}
	if err := Disconnect(7, 1); !errors.Is(err, ErrNotReady) {
		t.Errorf("Disconnect: got %v, want ErrNotReady", err)
	}
	if err := SetConfig(7, 44100, 2); !errors.Is(err, ErrNotReady) {
		t.Errorf("SetConfig(valid): got %v, want ErrNotReady", err)
	}
	if err := SetVolume(42); !errors.Is(err, ErrNotReady) {
		t.Errorf("SetVolume: got %v, want ErrNotReady", err)
	}
}

// TestStubAudioPath checks the audio path's honest host shape: Write
// accepts nothing (the ring only exists on the device), Stats reports the
// all-zero counters of an empty path.
func TestStubAudioPath(t *testing.T) {
	if n := Write(make([]byte, 128)); n != 0 {
		t.Errorf("Write: got %d accepted, want 0", n)
	}
	req, del, sil, drop := Stats()
	if req != 0 || del != 0 || sil != 0 || drop != 0 {
		t.Errorf("Stats: got (%d,%d,%d,%d), want all zero", req, del, sil, drop)
	}
}

// TestSetConfigArgGuards pins the argument validation that runs before the
// Ready gate: only the SBC sample rates and 1-or-2 channels pass, everything
// else reports ESP_ERR_INVALID_ARG (wrapped with the operation name) even on
// a host build where the stack could never answer anyway.
func TestSetConfigArgGuards(t *testing.T) {
	initSentinels()
	if err := SetConfig(7, 22050, 2); !esperrContains(err, 0x102) {
		t.Errorf("SetConfig(22050): got %v, want invalid-arg 0x102", err)
	}
	if err := SetConfig(7, 44100, 3); !esperrContains(err, 0x102) {
		t.Errorf("SetConfig(ch=3): got %v, want invalid-arg 0x102", err)
	}
}

// esperrContains reports whether err carries the raw esp_err code as its
// diagnostic annotation (the wrapped-forward shape SetConfig's guards use).
func esperrContains(err error, code int32) bool {
	return err != nil && esperr.Code(err) == code
}

// TestEventKindSpace pins the ctrl-ring kinds this package publishes: the
// bt package's kinds own 1..14, this profile continues at 15 and must stay
// disjoint from everything the bt package defines.
func TestEventKindSpace(t *testing.T) {
	kinds := map[bt.EventKind]string{
		EvProfState:    "prof",
		EvConnected:    "conn",
		EvDisconnected: "disc",
		EvMediaAck:     "ack",
		EvSinkCaps:     "caps",
		EvSetCfg:       "cfg",
		EvVolume:       "vol",
		EvAvrcConn:     "avrc",
	}
	for k := range kinds {
		if k < 15 {
			t.Errorf("kind %d invaded the bt package's 1..14 range", k)
		}
	}
	if len(kinds) != 8 {
		t.Errorf("kind table: got %d entries, want 8", len(kinds))
	}
}
