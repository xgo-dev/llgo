package qmi8658

import (
	"errors"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

type fakeTransport struct {
	regs     map[uint8][]byte
	writes   [][2]byte
	readErr  error
	writeErr error
	raw      []byte
}

func (f *fakeTransport) Write(data []byte) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	if len(data) >= 2 {
		f.writes = append(f.writes, [2]byte{data[0], data[1]})
	}
	return nil
}
func (f *fakeTransport) WriteRead(write, read []byte) error {
	if f.readErr != nil {
		return f.readErr
	}
	if len(write) == 0 {
		return nil
	}
	reg := write[0]
	if reg == RegData && f.raw != nil {
		copy(read, f.raw)
		return nil
	}
	if v, ok := f.regs[reg]; ok && len(v) >= len(read) {
		copy(read, v[:len(read)])
		return nil
	}
	for i := range read {
		v, ok := f.regs[reg+uint8(i)]
		if !ok || len(v) == 0 {
			return errors.New("missing register")
		}
		read[i] = v[0]
	}
	return nil
}

func TestProbeInitAndRead(t *testing.T) {
	f := &fakeTransport{regs: map[uint8][]byte{
		RegWhoAmI: {ChipID},
		RegRev:    {0x7b},
		RegCtrl7:  {0x03},
		RegStatus: {0x01},
	}, raw: []byte{1, 0, 2, 0, 3, 0, 0xfb, 0xff, 5, 0, 6, 0}}
	d, err := New(f)
	if err != nil {
		t.Fatal(err)
	}
	var delays []time.Duration
	d.delay = func(v time.Duration) { delays = append(delays, v) }
	id, err := d.Probe()
	if err != nil || id != ChipID {
		t.Fatalf("Probe = %v, %v", id, err)
	}
	rev, err := d.Revision()
	if err != nil || rev != 0x7b {
		t.Fatalf("Revision = %v, %v", rev, err)
	}
	if err := d.Init(); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != len(initSeq) {
		t.Fatalf("writes = %v", f.writes)
	}
	for i, w := range initSeq {
		if f.writes[i] != [2]byte{w.reg, w.val} {
			t.Fatalf("write %d = %v, want %v", i, f.writes[i], w)
		}
	}
	if len(delays) != 2 || delays[0] != 30*time.Millisecond || delays[1] != 50*time.Millisecond {
		t.Fatalf("delays = %v", delays)
	}
	s, err := d.Read()
	if err != nil {
		t.Fatal(err)
	}
	if s.Status != 1 || s.Accel != [3]int16{1, 2, 3} || s.Gyro != [3]int16{-5, 5, 6} {
		t.Fatalf("Sample = %+v", s)
	}
	st, err := d.ReadStatus()
	if err != nil || st != 1 {
		t.Fatalf("ReadStatus = %v, %v", st, err)
	}
}

func TestErrorsAndDecode(t *testing.T) {
	if _, err := New(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("New(nil) = %v", err)
	}
	var d *Device
	if _, err := d.Probe(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Probe = %v", err)
	}
	if err := d.Init(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Init = %v", err)
	}
	if _, err := d.Read(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Read = %v", err)
	}
	if _, err := DecodeSample([]byte{1, 2}); !errors.Is(err, ErrShortData) {
		t.Fatalf("DecodeSample short = %v", err)
	}
	s, err := DecodeSample([]byte{1, 0, 2, 0, 3, 0, 4, 0, 5, 0, 6, 0})
	if err != nil || s.Accel != [3]int16{1, 2, 3} || s.Gyro != [3]int16{4, 5, 6} {
		t.Fatalf("DecodeSample = %+v, %v", s, err)
	}

	bad := &fakeTransport{regs: map[uint8][]byte{RegWhoAmI: {0x99}}}
	d, _ = New(bad)
	if _, err := d.Probe(); !errors.Is(err, ErrBadChip) {
		t.Fatalf("bad chip = %v", err)
	}

	f := &fakeTransport{regs: map[uint8][]byte{RegWhoAmI: {ChipID}, RegCtrl7: {0x00}}}
	d, _ = New(f)
	d.delay = func(time.Duration) {}
	if err := d.Init(); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("not enabled = %v", err)
	}

	boom := errors.New("i2c boom")
	f = &fakeTransport{readErr: boom}
	d, _ = New(f)
	if _, err := d.Probe(); !errors.Is(err, boom) {
		t.Fatalf("probe err = %v", err)
	}
	if _, err := d.Read(); !errors.Is(err, boom) {
		t.Fatalf("read err = %v", err)
	}
	if _, err := d.ReadStatus(); !errors.Is(err, boom) {
		t.Fatalf("status err = %v", err)
	}

	f = &fakeTransport{writeErr: boom, regs: map[uint8][]byte{RegWhoAmI: {ChipID}}}
	d, _ = New(f)
	d.delay = func(time.Duration) {}
	if err := d.Init(); !errors.Is(err, boom) {
		t.Fatalf("write err = %v", err)
	}

	f = &fakeTransport{regs: map[uint8][]byte{RegWhoAmI: {ChipID}}}
	d, _ = New(f)
	d.delay = func(time.Duration) {}
	if err := d.Init(); err == nil {
		t.Fatal("expected read CTRL7 missing error")
	}

	if err := (&Device{}).writeReg(0, 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil write = %v", err)
	}
	if err := (&Device{}).readRegs(0, []byte{1}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil readRegs = %v", err)
	}
	if err := (&Device{}).readRegs(0, nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil readRegs empty = %v", err)
	}
	if _, err := (&Device{}).readReg(0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil readReg = %v", err)
	}
	if _, err := (&Device{dev: &fakeTransport{regs: map[uint8][]byte{RegRev: {1}}}}).Revision(); err != nil {
		t.Fatal(err)
	}
	if err := (&Device{dev: &fakeTransport{}}).readRegs(0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(nil, 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open stub = %v", err)
	}
	var bus *i2c.Bus
	_ = bus
	_ = esperr.Code(errors.New("x"))
}

func TestClose(t *testing.T) {
	var d *Device
	if err := d.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	d, _ = New(&fakeTransport{})
	if err := d.Close(); err != nil {
		t.Fatalf("New Close = %v", err)
	}
	calls := 0
	boom := errors.New("close boom")
	d, _ = New(&fakeTransport{})
	d.close = func() error { calls++; return boom }
	if err := d.Close(); !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("Close = %v calls=%d", err, calls)
	}
	if err := d.Close(); err != nil || calls != 1 {
		t.Fatalf("second Close = %v calls=%d", err, calls)
	}
}
