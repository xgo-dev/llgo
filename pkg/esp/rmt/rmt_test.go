//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build tests for the RMT surface: symbol encoding, validation/state
// machine, error vocabulary and the honest-stub contract.
package rmt

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func resetState() {
	s_txConfigured = [4]bool{}
	s_rxConfigured = [4]bool{}
}

type fakeRMT struct {
	txCh, txPin int32
	sendCh      int32
	sendWords   []uint32
	rxCh, rxPin int32
	recvCh      int32
	recvTimeout int32
	recvWords   []uint32
	recvN       int32
	cfgRet      int32
	sendRet     int32
	recvRet     int32
	calls       int
}

func installFake(t *testing.T, f *fakeRMT) {
	t.Helper()
	oc, os, orc, or := configTX_, send_, configRX_, receive_
	t.Cleanup(func() {
		configTX_, send_, configRX_, receive_ = oc, os, orc, or
	})
	configTX_ = func(ch int32, pin int32) int32 {
		f.calls++
		f.txCh, f.txPin = ch, pin
		return f.cfgRet
	}
	send_ = func(ch int32, words []uint32) int32 {
		f.calls++
		f.sendCh = ch
		f.sendWords = append([]uint32(nil), words...)
		return f.sendRet
	}
	configRX_ = func(ch int32, pin int32) int32 {
		f.calls++
		f.rxCh, f.rxPin = ch, pin
		return f.cfgRet
	}
	receive_ = func(ch int32, out []uint32, timeoutMs int32, n *int32) int32 {
		f.calls++
		f.recvCh, f.recvTimeout = ch, timeoutMs
		if f.recvRet != 0 {
			*n = 0
			return f.recvRet
		}
		cnt := int(f.recvN)
		if cnt < 0 {
			cnt = 0
		}
		if cnt > len(out) {
			cnt = len(out)
		}
		if cnt > len(f.recvWords) {
			cnt = len(f.recvWords)
		}
		copy(out, f.recvWords[:cnt])
		*n = f.recvN
		return 0
	}
}

func TestDefaultStubBindings(t *testing.T) {
	var n int32
	if configTX_(0, 0) != errUnsupported {
		t.Error("configTX_ default body")
	}
	if send_(0, nil) != errUnsupported {
		t.Error("send_ default body")
	}
	if configRX_(4, 0) != errUnsupported {
		t.Error("configRX_ default body")
	}
	if receive_(4, nil, 0, &n) != errUnsupported {
		t.Error("receive_ default body")
	}
	if n != 0 {
		t.Error("receive_ default body wrote n")
	}
}

func TestSymbolEncoding(t *testing.T) {
	cases := []Symbol{
		{Dur0: 0, Level0: false, Dur1: 0, Level1: false},
		{Dur0: 10, Level0: true, Dur1: 20, Level1: false},
		{Dur0: MaxDuration, Level0: false, Dur1: MaxDuration, Level1: true},
		{Dur0: 1, Level0: true, Dur1: 2, Level1: true},
	}
	for _, s := range cases {
		w := symbolWord(s)
		if got := wordSymbol(w); got != s {
			t.Errorf("round trip %+v -> 0x%08X -> %+v", s, w, got)
		}
	}
	// Bit layout: dur0 [14:0], level0 bit15, dur1 [30:16], level1 bit31.
	s := Symbol{Dur0: 0x1234, Level0: true, Dur1: 0x5678, Level1: true}
	want := uint32(0x1234) | 1<<15 | uint32(0x5678)<<16 | 1<<31
	if got := symbolWord(s); got != want {
		t.Fatalf("symbolWord = 0x%08X, want 0x%08X", got, want)
	}
}

func TestStateMachine(t *testing.T) {
	resetState()
	f := &fakeRMT{}
	installFake(t, f)

	// ConfigureTX validation.
	if err := ConfigureTX(Channel(4), 5); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("RX channel as TX = %v", err)
	}
	if err := ConfigureTX(TX0, -1); !errors.Is(err, ErrBadPin) {
		t.Fatalf("bad pin = %v", err)
	}
	if err := ConfigureTX(TX0, 64); !errors.Is(err, ErrBadPin) {
		t.Fatalf("high pin = %v", err)
	}
	if err := Send(TX0, []Symbol{{Dur0: 1}}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("send before config = %v", err)
	}
	if err := ConfigureTX(TX2, 5); err != nil {
		t.Fatalf("ConfigureTX = %v", err)
	}
	if f.txCh != 2 || f.txPin != 5 || !s_txConfigured[TX2] {
		t.Fatalf("tx config state: ch=%d pin=%d set=%v", f.txCh, f.txPin, s_txConfigured[TX2])
	}

	// Send validation.
	if err := Send(Channel(4), []Symbol{{}}); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("send RX = %v", err)
	}
	if err := Send(TX1, []Symbol{{}}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("send unconfigured = %v", err)
	}
	if err := Send(TX2, nil); !errors.Is(err, ErrBadSymbol) {
		t.Fatalf("send empty = %v", err)
	}
	tooMany := make([]Symbol, MaxSendSymbols+1)
	if err := Send(TX2, tooMany); !errors.Is(err, ErrTooManySymbols) {
		t.Fatalf("send too many = %v", err)
	}
	if err := Send(TX2, []Symbol{{Dur0: MaxDuration + 1}}); !errors.Is(err, ErrBadSymbol) {
		t.Fatalf("dur0 too long = %v", err)
	}
	if err := Send(TX2, []Symbol{{Dur1: MaxDuration + 1}}); !errors.Is(err, ErrBadSymbol) {
		t.Fatalf("dur1 too long = %v", err)
	}
	syms := []Symbol{{Dur0: 10, Level0: true, Dur1: 20, Level1: false}}
	if err := Send(TX2, syms); err != nil {
		t.Fatalf("Send = %v", err)
	}
	if f.sendCh != 2 || len(f.sendWords) != 1 || f.sendWords[0] != symbolWord(syms[0]) {
		t.Fatalf("send args ch=%d words=%v", f.sendCh, f.sendWords)
	}

	// ConfigureRX validation.
	if err := ConfigureRX(Channel(3), 5); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("TX channel as RX = %v", err)
	}
	if err := ConfigureRX(RX0, 64); !errors.Is(err, ErrBadPin) {
		t.Fatalf("bad rx pin = %v", err)
	}
	if _, err := Receive(RX0, []Symbol{{}}, 10); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("receive before config = %v", err)
	}
	if err := ConfigureRX(RX1, 6); err != nil {
		t.Fatalf("ConfigureRX = %v", err)
	}
	if f.rxCh != 5 || f.rxPin != 6 || !s_rxConfigured[RX1-RX0] {
		t.Fatalf("rx config state: ch=%d pin=%d", f.rxCh, f.rxPin)
	}

	// Receive validation.
	buf := make([]Symbol, 4)
	if _, err := Receive(Channel(0), buf, 10); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("receive TX = %v", err)
	}
	if _, err := Receive(RX2, buf, 10); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("receive unconfigured = %v", err)
	}
	if _, err := Receive(RX1, buf, -1); !errors.Is(err, ErrBadTimeout) {
		t.Fatalf("negative timeout = %v", err)
	}
	if _, err := Receive(RX1, nil, 0); err == nil {
		t.Fatal("empty buffer accepted")
	} else if !errors.Is(err, ErrBufferTooSmall) {
		t.Fatalf("empty buffer = %v", err)
	}

	// Successful receive + word decoding.
	s0 := Symbol{Dur0: 7, Level0: true, Dur1: 8, Level1: false}
	s1 := Symbol{Dur0: 9, Level0: false, Dur1: 10, Level1: true}
	f.recvWords = []uint32{symbolWord(s0), symbolWord(s1)}
	f.recvN = 2
	n, err := Receive(RX1, buf, 25)
	if err != nil || n != 2 || buf[0] != s0 || buf[1] != s1 {
		t.Fatalf("Receive = n=%d err=%v buf=%+v", n, err, buf[:2])
	}
	if f.recvCh != 5 || f.recvTimeout != 25 {
		t.Fatalf("receive args ch=%d timeout=%d", f.recvCh, f.recvTimeout)
	}

	// Backend reports more symbols than the buffer holds.
	f.recvN = 6
	if _, err := Receive(RX1, buf, 25); !errors.Is(err, ErrBufferTooSmall) {
		t.Fatalf("overflow = %v", err)
	}
	f.recvN = -1
	if _, err := Receive(RX1, buf, 25); !errors.Is(err, ErrBufferTooSmall) {
		t.Fatalf("negative count = %v", err)
	}
}

func TestBackendErrors(t *testing.T) {
	resetState()
	f := &fakeRMT{cfgRet: 0x102}
	installFake(t, f)
	if err := ConfigureTX(TX0, 5); err == nil || err.Error() != "ESP_ERR_INVALID_ARG (258)" {
		t.Fatalf("forwarded = %v", err)
	}
	if s_txConfigured[TX0] {
		t.Fatal("failed ConfigureTX recorded state")
	}
	f.cfgRet = errBadPin
	if err := ConfigureTX(TX0, 5); !errors.Is(err, ErrBadPin) {
		t.Fatalf("sentinel = %v", err)
	}
	f.cfgRet = 0
	if err := ConfigureTX(TX0, 5); err != nil {
		t.Fatalf("ConfigureTX = %v", err)
	}
	f.sendRet = 0x107
	if err := Send(TX0, []Symbol{{Dur0: 1}}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("send timeout = %v", err)
	}
	var e *esperr.Error
	if !errors.As(errOf(0x107), &e) || e.Name != "ESP_ERR_TIMEOUT" {
		t.Fatal("ErrTimeout does not carry ESP_ERR_TIMEOUT name")
	}
	f.sendRet = 0x999
	if err := Send(TX0, []Symbol{{Dur0: 1}}); err == nil || err.Error() != "esp error 2457" {
		t.Fatalf("unknown code = %v", err)
	}
	f.sendRet = 0
	if err := ConfigureRX(RX0, 7); err != nil {
		t.Fatalf("ConfigureRX = %v", err)
	}
	f.recvRet = 0x107
	if _, err := Receive(RX0, make([]Symbol, 1), 10); !errors.Is(err, ErrTimeout) {
		t.Fatalf("receive timeout = %v", err)
	}
	f.recvRet = errBadPin
	if _, err := Receive(RX0, make([]Symbol, 1), 10); !errors.Is(err, ErrBadPin) {
		t.Fatalf("receive sentinel = %v", err)
	}
}

func TestErrors(t *testing.T) {
	initSentinels()
	for _, tc := range []struct {
		code int32
		want *esperr.Error
	}{
		{errNotConfigured, ErrNotConfigured},
		{errBadChannel, ErrBadChannel},
		{errBadPin, ErrBadPin},
		{errTooManySymbols, ErrTooManySymbols},
		{errBadSymbol, ErrBadSymbol},
		{errBufferTooSmall, ErrBufferTooSmall},
		{errBadTimeout, ErrBadTimeout},
		{0x107, ErrTimeout},
	} {
		if err := errOf(tc.code); !errors.Is(err, tc.want) || esperr.Code(err) != tc.code {
			t.Errorf("errOf(0x%X) = %v", tc.code, err)
		}
	}
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	if ErrTimeout.Error() != "esp/rmt: timeout (code 263)" {
		t.Errorf("ErrTimeout = %q", ErrTimeout.Error())
	}
	for code, name := range map[int32]string{
		0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x104: "ESP_ERR_INVALID_SIZE",
		0x105: "ESP_ERR_NOT_FOUND", 0x106: "ESP_ERR_NOT_SUPPORTED",
		0x107: "ESP_ERR_TIMEOUT",
	} {
		if espErrName(code) != name {
			t.Errorf("espErrName(0x%X) = %q", code, espErrName(code))
		}
	}
	if espErrName(0x222) != "" {
		t.Error("unknown code got a name")
	}
}

func TestStubReportsUnsupported(t *testing.T) {
	resetState()
	unsupported := &esperr.Error{Code: errUnsupported}
	if err := ConfigureTX(TX0, 5); !errors.Is(err, unsupported) {
		t.Fatalf("ConfigureTX = %v, want errUnsupported", err)
	}
	if err := ConfigureRX(RX0, 5); !errors.Is(err, unsupported) {
		t.Fatalf("ConfigureRX = %v, want errUnsupported", err)
	}
}

func TestConstants(t *testing.T) {
	if ResolutionHz != 10_000_000 || MaxSymbols != 48 || MaxSendSymbols != 47 || MaxDuration != 32767 {
		t.Fatal("constants drifted")
	}
	if TX0 != 0 || TX3 != 3 || RX0 != 4 || RX3 != 7 {
		t.Fatal("channel constants drifted")
	}
}
