package hfpclient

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
		{ErrGlueABI, 0x7811},
		{ErrNotReady, 0x7812},
		{ErrInitFailed, 0x7813},
		{ErrDeinitFailed, 0x7814},
		{ErrTimeout, 0x107},
		{ErrInvalidArg, 0x102},
		{ErrUnsupported, 0x7F00},
	} {
		if tc.err == nil {
			t.Fatalf("nil sentinel for %#x", tc.code)
		}
		if got := esperr.Code(tc.err); got != tc.code {
			t.Errorf("sentinel code = %#x, want %#x", got, tc.code)
		}
	}
	if codeGlueABI&0xFF00 != 0x7800 || codeDeinitFailed&0xFF00 != 0x7800 {
		t.Error("sentinel left the 0x78xx segment")
	}
}

func TestHostBindingDefaults(t *testing.T) {
	if abi() != glueABIVersion {
		t.Error("abi default mismatch")
	}
	if enable() != codeUnsupport || disable() != codeUnsupport ||
		answer() != codeUnsupport || reject() != codeUnsupport ||
		startVR() != codeUnsupport || stopVR() != codeUnsupport ||
		queryCalls() != codeUnsupport || queryOperator() != codeUnsupport ||
		retrieveSubscriber() != codeUnsupport || sendNREC() != codeUnsupport ||
		requestLastVoiceTag() != codeUnsupport {
		t.Error("control defaults wrong")
	}
	if connected() != 0 {
		t.Error("connected default nonzero")
	}
	if connect(nil) != codeUnsupport || disconnect(nil) != codeUnsupport ||
		connectAudio(nil) != codeUnsupport || disconnectAudio(nil) != codeUnsupport ||
		dial(nil) != codeUnsupport || dialMemory(0) != codeUnsupport ||
		sendCHLD(0, 0) != codeUnsupport || sendBTRH(0) != codeUnsupport ||
		setVolume(0, 0) != codeUnsupport || sendDTMF('1') != codeUnsupport {
		t.Error("command defaults wrong")
	}
	var buf [8]byte
	if lastText(&buf[0], 8) != 0 {
		t.Error("lastText default nonzero")
	}
	if nowMs() == 0 {
		t.Error("nowMs default returned 0")
	}
	vTaskDelay(0)
	gosched()
}

func TestErrOf(t *testing.T) {
	initSentinels()
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	for code, want := range map[int32]error{
		codeTimeout:    ErrTimeout,
		codeInvalidArg: ErrInvalidArg,
		codeUnsupport:  ErrUnsupported,
	} {
		if got := errOf(code); !errors.Is(got, want) {
			t.Errorf("errOf(%#x) = %v, want %v", code, got, want)
		}
	}
	if got := errOf(0x103); esperr.Code(got) != 0x103 {
		t.Fatalf("errOf(0x103) = %v", got)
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
	if err := ConnectAudio(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Errorf("ConnectAudio = %v, want ErrNotReady", err)
	}
	if err := DisconnectAudio(addr, 10); !errors.Is(err, ErrNotReady) {
		t.Errorf("DisconnectAudio = %v, want ErrNotReady", err)
	}
	for _, fn := range []func() error{
		Answer, Reject, StartVoiceRecognition, StopVoiceRecognition,
		QueryCurrentCalls, QueryOperator, RetrieveSubscriberInfo,
		SendNREC, RequestLastVoiceTag,
	} {
		if err := fn(); !errors.Is(err, ErrNotReady) {
			t.Errorf("command = %v, want ErrNotReady", err)
		}
	}
	if err := Dial("123"); !errors.Is(err, ErrNotReady) {
		t.Errorf("Dial = %v, want ErrNotReady", err)
	}
	if err := DialMemory(1); !errors.Is(err, ErrNotReady) {
		t.Errorf("DialMemory = %v, want ErrNotReady", err)
	}
	if err := SendCHLD(0, 0); !errors.Is(err, ErrNotReady) {
		t.Errorf("SendCHLD = %v, want ErrNotReady", err)
	}
	if err := SendBTRH(0); !errors.Is(err, ErrNotReady) {
		t.Errorf("SendBTRH = %v, want ErrNotReady", err)
	}
	if err := SetVolume(0, 0); !errors.Is(err, ErrNotReady) {
		t.Errorf("SetVolume = %v, want ErrNotReady", err)
	}
	if err := SendDTMF('1'); !errors.Is(err, ErrNotReady) {
		t.Errorf("SendDTMF = %v, want ErrNotReady", err)
	}
	if IsConnected() {
		t.Error("IsConnected on host stub = true")
	}
	if got := LastText(); got != "" {
		t.Errorf("LastText = %q, want empty", got)
	}
}

func TestEventKindSpace(t *testing.T) {
	seen := map[bt.EventKind]bool{}
	for k := EvProfState; k <= EvCurrentCall; k++ {
		if seen[k] {
			t.Fatalf("duplicate kind %d", k)
		}
		seen[k] = true
		if k < 40 || k > 61 {
			t.Errorf("kind %d outside HFP range 40..61", k)
		}
	}
	if EvProfState != 40 || EvCurrentCall != 61 {
		t.Error("unexpected HFP kind range endpoints")
	}
}
