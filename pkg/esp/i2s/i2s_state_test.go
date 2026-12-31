// Host-build tests for the i2s wrapper: the stub bindings are function
// values, so each test replaces the ones it needs and drives every channel
// method path.
package i2s

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestHostBindingDefaults(t *testing.T) {
	var h uintptr
	var b byte
	var n int32
	if newChannel(&h, 1, 0) != errUnsupported {
		t.Error("newChannel default wrong")
	}
	if initStd(1, -1, 1, 2, 3, -1, 16, 0, 44100) != errUnsupported {
		t.Error("initStd default wrong")
	}
	if enable(1) != errUnsupported || disable(1) != errUnsupported || del(1) != errUnsupported {
		t.Error("control defaults wrong")
	}
	if write(1, &b, 1, &n, 100) != errUnsupported || read(1, &b, 1, &n, 100) != errUnsupported {
		t.Error("transfer defaults wrong")
	}
}

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	if got := errOf(0x102); got == nil || got.(interface{ Error() string }).Error() == "" {
		t.Fatal("errOf(0x102) empty")
	}
}

func TestNewChannelRole(t *testing.T) {
	var gotHandle *uintptr
	var gotTx, gotRole int32
	override(t, &newChannel, func(handle *uintptr, tx int32, slave int32) int32 {
		gotHandle, gotTx, gotRole = handle, tx, slave
		*handle = 0x77
		return 0
	})
	c, err := NewChannelRole(true, RoleSlave)
	if err != nil || c == nil || c.handle != 0x77 || gotHandle != &c.handle || gotTx != 1 || gotRole != 1 {
		t.Fatalf("NewChannelRole = %+v, %v tx=%d role=%d", c, err, gotTx, gotRole)
	}
	c, err = NewChannelRole(false, RoleMaster)
	if err != nil || gotTx != 0 || gotRole != 0 {
		t.Fatalf("NewChannelRole(rx) = %v tx=%d role=%d", err, gotTx, gotRole)
	}
	override(t, &newChannel, func(handle *uintptr, tx int32, slave int32) int32 { return 0x105 })
	if c, err := NewChannelRole(true, RoleMaster); c != nil || errOfCode(err) != 0x105 {
		t.Fatalf("NewChannelRole error = %v, %v", c, err)
	}
}

func errOfCode(err error) int32 { return esperr.Code(err) }

func esperrClosed() error { return esperr.ErrClosed }

func TestConfigureStd(t *testing.T) {
	if err := (*Channel)(nil).ConfigureStd(StdConfig{}); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("nil ConfigureStd = %v", err)
	}
	if err := (&Channel{}).ConfigureStd(StdConfig{}); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("zero ConfigureStd = %v", err)
	}
	type args struct {
		ch, mclk, bclk, ws, dout, din, bits, slots, rate int32
	}
	var got args
	override(t, &initStd, func(chan_ uintptr, mclk int32, bclk int32, ws int32, dout int32,
		din int32, bits int32, slotMode int32, sampleRateHz int32) int32 {
		got = args{int32(chan_), mclk, bclk, ws, dout, din, bits, slotMode, sampleRateHz}
		return 0
	})
	c := &Channel{handle: 0x42}
	cfg := StdConfig{MCLK: -1, BCLK: 4, WS: 5, DOUT: 6, DIN: -1, Bits: Bits16, Stereo: true, SampleRate: 44100}
	if err := c.ConfigureStd(cfg); err != nil {
		t.Fatalf("ConfigureStd = %v", err)
	}
	want := args{0x42, -1, 4, 5, 6, -1, 16, 1, 44100}
	if got != want {
		t.Fatalf("initStd args = %+v, want %+v", got, want)
	}
	if err := c.InitStd(1, 2, 3, 4, -1, Bits32, false, 16000); err != nil {
		t.Fatalf("InitStd = %v", err)
	}
	want = args{0x42, 1, 2, 3, 4, -1, 32, 0, 16000}
	if got != want {
		t.Fatalf("InitStd args = %+v, want %+v", got, want)
	}
	override(t, &initStd, func(chan_ uintptr, mclk int32, bclk int32, ws int32, dout int32,
		din int32, bits int32, slotMode int32, sampleRateHz int32) int32 {
		return 0x102
	})
	if err := c.ConfigureStd(cfg); errOfCode(err) != 0x102 {
		t.Fatalf("ConfigureStd error = %v", err)
	}
}

func TestEnableDisable(t *testing.T) {
	if err := (*Channel)(nil).Enable(); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("nil Enable = %v", err)
	}
	if err := (&Channel{}).Enable(); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("zero Enable = %v", err)
	}
	if err := (*Channel)(nil).Disable(); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("nil Disable = %v", err)
	}
	if err := (&Channel{}).Disable(); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("zero Disable = %v", err)
	}
	var gotHandle uintptr
	override(t, &enable, func(h uintptr) int32 { gotHandle = h; return 0 })
	c := &Channel{handle: 9}
	if err := c.Enable(); err != nil || gotHandle != 9 {
		t.Fatalf("Enable = %v handle=%d", err, gotHandle)
	}
	override(t, &enable, func(h uintptr) int32 { return 0x103 })
	if err := c.Enable(); errOfCode(err) != 0x103 {
		t.Fatalf("Enable error = %v", err)
	}
	override(t, &disable, func(h uintptr) int32 { gotHandle = h; return 0 })
	if err := c.Disable(); err != nil || gotHandle != 9 {
		t.Fatalf("Disable = %v handle=%d", err, gotHandle)
	}
	override(t, &disable, func(h uintptr) int32 { return 0x103 })
	if err := c.Disable(); errOfCode(err) != 0x103 {
		t.Fatalf("Disable error = %v", err)
	}
}

func TestWriteRead(t *testing.T) {
	if _, err := (*Channel)(nil).Write([]byte{1}); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("nil Write = %v", err)
	}
	if _, err := (*Channel)(nil).Read([]byte{1}); errOfCode(err) != ErrInvalidArg {
		t.Fatalf("nil Read = %v", err)
	}
	c := &Channel{handle: 3}
	if n, err := c.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty Write = %d, %v", n, err)
	}
	if n, err := c.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty Read = %d, %v", n, err)
	}

	var gotHandle uintptr
	var gotLen, gotTimeout int32
	var gotFirst byte
	override(t, &write, func(h uintptr, data *uint8, length int32, written *int32, timeoutMs int32) int32 {
		gotHandle, gotLen, gotTimeout, gotFirst = h, length, timeoutMs, *data
		*written = length
		return 0
	})
	p := []byte{0xAA, 0xBB, 0xCC}
	n, err := c.Write(p)
	if err != nil || n != 3 || gotHandle != 3 || gotLen != 3 || gotTimeout != DefaultTimeoutMs || gotFirst != 0xAA {
		t.Fatalf("Write = %d, %v handle=%d len=%d timeout=%d first=%#x", n, err, gotHandle, gotLen, gotTimeout, gotFirst)
	}
	override(t, &write, func(h uintptr, data *uint8, length int32, written *int32, timeoutMs int32) int32 {
		*written = 1
		return 0x107
	})
	if n, err := c.Write(p); n != 1 || errOfCode(err) != 0x107 {
		t.Fatalf("Write partial error = %d, %v", n, err)
	}

	override(t, &read, func(h uintptr, data *uint8, length int32, filled *int32, timeoutMs int32) int32 {
		copy(unsafe.Slice(data, int(length)), []byte{1, 2})
		*filled = 2
		return 0
	})
	buf := make([]byte, 4)
	n, err = c.Read(buf)
	if err != nil || n != 2 || buf[0] != 1 || buf[1] != 2 {
		t.Fatalf("Read = %d, %v buf=%v", n, err, buf[:2])
	}
	override(t, &read, func(h uintptr, data *uint8, length int32, filled *int32, timeoutMs int32) int32 {
		return 0x107
	})
	if n, err := c.Read(buf); n != 0 || errOfCode(err) != 0x107 {
		t.Fatalf("Read error = %d, %v", n, err)
	}
}

func TestClose(t *testing.T) {
	if err := (*Channel)(nil).Close(); !errors.Is(err, esperrClosed()) {
		t.Fatalf("nil Close = %v", err)
	}
	if err := (&Channel{}).Close(); !errors.Is(err, esperrClosed()) {
		t.Fatalf("zero Close = %v", err)
	}
	c := &Channel{handle: 0x55}
	var gotHandle uintptr
	override(t, &del, func(h uintptr) int32 { gotHandle = h; return 0 })
	if err := c.Close(); err != nil || gotHandle != 0x55 || c.handle != 0 {
		t.Fatalf("Close = %v handle=%d c.handle=%d", err, gotHandle, c.handle)
	}
	if err := c.Close(); !errors.Is(err, esperrClosed()) {
		t.Fatalf("second Close = %v", err)
	}
	c2 := &Channel{handle: 0x66}
	override(t, &del, func(h uintptr) int32 { return 0x103 })
	if err := c2.Close(); errOfCode(err) != 0x103 || c2.handle != 0 {
		t.Fatalf("Close error = %v handle=%d", err, c2.handle)
	}
}

func TestRoleAndBits(t *testing.T) {
	if Bits16 != 16 || Bits32 != 32 {
		t.Fatal("Bits constants wrong")
	}
	if DefaultTimeoutMs != 1000 || ErrInvalidArg != 0x102 {
		t.Fatal("constants wrong")
	}
}
