package dac

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

type fakeDAC struct {
	initRet    int32
	enableRet  int32
	writeRet   int32
	disableRet int32
	readRet    int32
	readVal    uint8
	initCalls  int
	enCh       int32
	wrCh       int32
	wrVal      uint8
	disCh      int32
	rdCh       int32
}

func resetDAC() {
	s_inited = false
	s_enabled = [NumChannels]bool{}
	s_value = [NumChannels]uint8{}
}

func installDAC(t *testing.T, f *fakeDAC) {
	t.Helper()
	oldInit, oldEnable, oldWrite, oldDisable, oldRead := init_, enable_, write_, disable_, readback_
	t.Cleanup(func() {
		init_, enable_, write_, disable_, readback_ = oldInit, oldEnable, oldWrite, oldDisable, oldRead
		resetDAC()
	})
	init_ = func() int32 { f.initCalls++; return f.initRet }
	enable_ = func(ch int32) int32 { f.enCh = ch; return f.enableRet }
	write_ = func(ch int32, v uint8) int32 { f.wrCh, f.wrVal = ch, v; return f.writeRet }
	disable_ = func(ch int32) int32 { f.disCh = ch; return f.disableRet }
	readback_ = func(ch int32, out *uint8) int32 {
		f.rdCh = ch
		if f.readRet == 0 {
			*out = f.readVal
		}
		return f.readRet
	}
}

func TestDefaultStubBindings(t *testing.T) {
	var v uint8
	if init_() != errUnsupported || enable_(0) != errUnsupported ||
		write_(0, 1) != errUnsupported || disable_(0) != errUnsupported ||
		readback_(0, &v) != errUnsupported {
		t.Fatal("default stub bindings must report errUnsupported")
	}
}

func TestInitAndStateErrors(t *testing.T) {
	resetDAC()
	if err := Enable(Channel0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Enable before Init: %v", err)
	}
	if err := Write(Channel0, 1); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Write before Init: %v", err)
	}
	if err := Disable(Channel0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Disable before Init: %v", err)
	}
	if _, err := Readback(Channel0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Readback before Init: %v", err)
	}
	f := &fakeDAC{initRet: errUnsupported}
	installDAC(t, f)
	if err := Init(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Init unsupported: %v", err)
	}
	if s_inited {
		t.Fatal("failed Init must not set state")
	}
	f.initRet = 0
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	if f.initCalls != 2 { // one failed + one successful; second success is idempotent
		t.Fatalf("init calls = %d", f.initCalls)
	}
}

func TestEnableWriteDisableReadback(t *testing.T) {
	resetDAC()
	f := &fakeDAC{}
	installDAC(t, f)
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	if err := Enable(Channel(2)); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("bad channel enable: %v", err)
	}
	if err := Write(Channel0, 7); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("write before enable: %v", err)
	}
	f.enableRet = errBadChannel
	if err := Enable(Channel0); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("enable backend error: %v", err)
	}
	f.enableRet = 0
	if err := Enable(Channel0); err != nil || f.enCh != 0 {
		t.Fatalf("enable: %v ch=%d", err, f.enCh)
	}
	if err := Enable(Channel0); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := Write(Channel(2), 1); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("write bad channel: %v", err)
	}
	f.writeRet = errNotEnabled
	if err := Write(Channel0, 10); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("write backend error: %v", err)
	}
	f.writeRet = 0
	if err := Write(Channel0, 128); err != nil || f.wrCh != 0 || f.wrVal != 128 {
		t.Fatalf("write: %v ch=%d val=%d", err, f.wrCh, f.wrVal)
	}
	if s_value[0] != 128 {
		t.Fatalf("cached value = %d", s_value[0])
	}
	if _, err := Readback(Channel(2)); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("readback bad channel: %v", err)
	}
	f.readRet = errNotInit
	if _, err := Readback(Channel0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("readback backend error: %v", err)
	}
	f.readRet = 0
	f.readVal = 128
	if v, err := Readback(Channel0); err != nil || v != 128 || f.rdCh != 0 {
		t.Fatalf("readback: v=%d err=%v", v, err)
	}
	if err := Disable(Channel(2)); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("disable bad channel: %v", err)
	}
	f.disableRet = errBadChannel
	if err := Disable(Channel0); !errors.Is(err, ErrBadChannel) {
		t.Fatalf("disable backend error: %v", err)
	}
	f.disableRet = 0
	if err := Disable(Channel0); err != nil || f.disCh != 0 {
		t.Fatalf("disable: %v", err)
	}
	if err := Disable(Channel0); err != nil { // idempotent
		t.Fatal(err)
	}
}

func TestErrOf(t *testing.T) {
	initSentinels()
	for code, want := range map[int32]*esperr.Error{
		0: nil, errNotInit: ErrNotInit, errBadChannel: ErrBadChannel,
		errNotEnabled: ErrNotEnabled, errUnsupported: ErrUnsupported,
	} {
		got := errOf(code)
		if want == nil {
			if got != nil {
				t.Errorf("errOf(%d) = %v", code, got)
			}
			continue
		}
		if !errors.Is(got, want) {
			t.Errorf("errOf(%d) = %v, want %v", code, got, want)
		}
	}
	if got := errOf(0x102); got == nil || esperr.Code(got) != 0x102 {
		t.Errorf("unknown code: %v", got)
	}
}
