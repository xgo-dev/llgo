package avrc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestErrorSegments(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		err  error
		code int32
	}{
		{ErrGlueABI, 0x7711},
		{ErrNotReady, 0x7712},
		{ErrInitFailed, 0x7713},
		{ErrTimeout, 0x107},
		{ErrUnsupported, 0x7F00},
	} {
		if tc.err == nil {
			t.Fatalf("nil sentinel for %#x", tc.code)
		}
		if got := esperr.Code(tc.err); got != tc.code {
			t.Errorf("sentinel code = %#x, want %#x", got, tc.code)
		}
	}
	if codeGlueABI&0xFF00 != 0x7700 || codeNotReady&0xFF00 != 0x7700 {
		t.Error("avrc sentinels left the 0x77xx segment")
	}
}

func TestStubNotReady(t *testing.T) {
	initSentinels()
	if err := Enable(); !errors.Is(err, ErrNotReady) {
		t.Errorf("Enable = %v, want ErrNotReady", err)
	}
	if err := Disable(); !errors.Is(err, ErrNotReady) {
		t.Errorf("Disable = %v, want ErrNotReady", err)
	}
	if err := Connect([6]uint8{1, 2, 3, 4, 5, 6}, 10); !errors.Is(err, ErrNotReady) {
		t.Errorf("Connect = %v, want ErrNotReady", err)
	}
	if err := SetVolume(42); !errors.Is(err, ErrNotReady) {
		t.Errorf("SetVolume = %v, want ErrNotReady", err)
	}
	for _, fn := range []func() error{Play, Pause, Next, Prev, Stop, GetPlayStatus} {
		if err := fn(); !errors.Is(err, ErrNotReady) {
			t.Errorf("transport = %v, want ErrNotReady", err)
		}
	}
	if IsConnected() {
		t.Error("IsConnected on host stub = true")
	}
}

func TestSetVolumeArgGuard(t *testing.T) {
	initSentinels()
	if err := SetVolume(128); err == nil || esperr.Code(err) != 0x102 {
		t.Errorf("SetVolume(128) = %v, want 0x102", err)
	}
}

func TestEventKindSpace(t *testing.T) {
	if EvVolume != 21 || EvAvrcConn != 22 {
		t.Error("volume/connection kinds must match a2dpsrc's 21/22")
	}
	for _, k := range []bt.EventKind{EvProfState, EvPlayStatus, EvPassThrough, EvRemoteFeatures} {
		if k < 23 || k == 30 || k == 31 {
			t.Errorf("avrc-only kind %d collides with another profile", k)
		}
	}
}
