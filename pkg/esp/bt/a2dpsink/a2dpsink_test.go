package a2dpsink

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
		t.Error("a2dpsink sentinels left the 0x77xx segment")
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
	addr := [6]uint8{1, 2, 3, 4, 5, 6}
	if err := Connect(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Errorf("Connect = %v, want ErrNotReady", err)
	}
	if err := Disconnect(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Errorf("Disconnect = %v, want ErrNotReady", err)
	}
}

func TestStubAudioPath(t *testing.T) {
	if n, err := Read(make([]byte, 8), 0); n != 0 || err != nil {
		t.Errorf("Read = %d, %v", n, err)
	}
	recv, deliv, drop := Stats()
	if recv != 0 || deliv != 0 || drop != 0 {
		t.Errorf("Stats = %d/%d/%d", recv, deliv, drop)
	}
}

func TestEventKindSpace(t *testing.T) {
	kinds := map[bt.EventKind]string{
		EvConnected:    "conn",
		EvDisconnected: "disc",
		EvAudioCfg:     "cfg",
		EvVolume:       "vol",
		EvProfState:    "prof",
		EvAudioState:   "state",
	}
	for k := range kinds {
		if k < 9 || k == 13 || k == 14 || k == 15 || k == 22 {
			t.Errorf("kind %d collides with another profile", k)
		}
	}
	if EvConnected != bt.EvA2DPConnected || EvDisconnected != bt.EvA2DPDisconnected ||
		EvAudioCfg != bt.EvA2DPAudioCfg || EvVolume != bt.EvA2DPVolume {
		t.Error("A2DP sink kinds must reuse the bt package's 9..12 kinds")
	}
}
