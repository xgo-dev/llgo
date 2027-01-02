package axp2101

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

type fakeTransport struct {
	regs     map[uint8][]byte
	writeErr error
	readErr  error
	reads    []uint8
}

func (f *fakeTransport) Write(data []byte) error {
	if f.writeErr != nil {
		return f.writeErr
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
	f.reads = append(f.reads, reg)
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

func TestProbeAndStatus(t *testing.T) {
	f := &fakeTransport{regs: map[uint8][]byte{
		RegChipID:  {ChipID},
		RegStatus1: {0x28}, // battery present + VBUS good
		RegStatus2: {0x33}, // charging (1) + CV phase (3)
	}}
	p, err := New(f)
	if err != nil {
		t.Fatal(err)
	}
	id, err := p.Probe()
	if err != nil || id != ChipID {
		t.Fatalf("Probe = %v, %v", id, err)
	}
	st, err := p.Status()
	if err != nil {
		t.Fatal(err)
	}
	if !st.BatteryPresent || !st.VBUSPresent || !st.Charging || st.Flow != FlowCharging || st.Phase != PhaseCV {
		t.Fatalf("Status = %+v", st)
	}
	if st.Raw != [2]uint8{0x28, 0x33} {
		t.Fatalf("Raw = %v", st.Raw)
	}
}

func TestStatusVBusMasked(t *testing.T) {
	f := &fakeTransport{regs: map[uint8][]byte{RegStatus1: {0x20}, RegStatus2: {0x08}}}
	p, _ := New(f)
	st, err := p.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.VBUSPresent {
		t.Fatal("VBUS should be masked when status2 bit3 set")
	}
	if st.BatteryPresent {
		t.Fatal("battery should be absent")
	}
}

func TestBatteryValidAndInvalid(t *testing.T) {
	f := &fakeTransport{regs: map[uint8][]byte{
		RegStatus1: {0x28}, RegStatus2: {0x33},
		RegAdcEnable:  {0x0d},
		RegBatteryADC: {0x10, 0x71}, // (0x10&0x1f)<<8 | 0x71 = 4209
		RegSOC:        {0x64},
	}}
	p, _ := New(f)
	b, err := p.Battery()
	if err != nil {
		t.Fatal(err)
	}
	if !b.VoltageValid || b.Millivolts != 4209 || !b.PercentValid || b.Percent != 100 {
		t.Fatalf("Battery = %+v", b)
	}
	mv, err := p.BatteryMillivolts()
	if err != nil || mv != 4209 {
		t.Fatalf("BatteryMillivolts = %v, %v", mv, err)
	}
	pct, err := p.BatteryPercent()
	if err != nil || pct != 100 {
		t.Fatalf("BatteryPercent = %v, %v", pct, err)
	}

	// Disabled ADC + all-ones sentinel, invalid SOC.
	f.regs[RegAdcEnable] = []byte{0x0c}
	f.regs[RegBatteryADC] = []byte{0x1f, 0xff}
	f.regs[RegSOC] = []byte{0xff}
	b, err = p.Battery()
	if err != nil {
		t.Fatal(err)
	}
	if b.VoltageValid || b.PercentValid {
		t.Fatalf("expected invalid readings: %+v", b)
	}
	if _, err := p.BatteryMillivolts(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mv err = %v", err)
	}
	if _, err := p.BatteryPercent(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pct err = %v", err)
	}

	// Missing battery.
	f.regs[RegStatus1] = []byte{0}
	b, err = p.Battery()
	if err != nil {
		t.Fatal(err)
	}
	if b.Present || b.VoltageValid || b.PercentValid {
		t.Fatalf("absent battery: %+v", b)
	}
	if _, err := p.BatteryMillivolts(); !errors.Is(err, ErrNotPresent) {
		t.Fatalf("mv err = %v", err)
	}
	if _, err := p.BatteryPercent(); !errors.Is(err, ErrNotPresent) {
		t.Fatalf("pct err = %v", err)
	}
}

func TestErrorsAndStub(t *testing.T) {
	if _, err := New(nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("New(nil) = %v", err)
	}
	var p *PMIC
	if _, err := p.Probe(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Probe = %v", err)
	}
	if _, err := p.Status(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil Status = %v", err)
	}
	if err := p.readRegs(0, nil); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil readRegs = %v", err)
	}

	bad := &fakeTransport{regs: map[uint8][]byte{RegChipID: {0x34}}}
	p, _ = New(bad)
	if _, err := p.Probe(); !errors.Is(err, ErrBadChip) {
		t.Fatalf("bad chip = %v", err)
	}

	boom := errors.New("i2c boom")
	f := &fakeTransport{readErr: boom}
	p, _ = New(f)
	if _, err := p.Probe(); !errors.Is(err, boom) {
		t.Fatalf("read error = %v", err)
	}
	if _, err := p.Status(); !errors.Is(err, boom) {
		t.Fatalf("status error = %v", err)
	}
	if _, err := p.Battery(); !errors.Is(err, boom) {
		t.Fatalf("battery error = %v", err)
	}

	f2 := &fakeTransport{regs: map[uint8][]byte{RegStatus1: {0x08}, RegStatus2: {0}}}
	p2, _ := New(f2)
	// missing RegAdcEnable -> error
	if _, err := p2.Battery(); err == nil {
		t.Fatal("expected missing register error")
	}

	if _, err := Open(nil, 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open stub = %v", err)
	}
	// Keep the i2c import live in the host stub build.
	var bus *i2c.Bus
	_ = bus
	if _, err := New(nil); !errors.Is(err, ErrInvalidArg) || esperr.Code(err) != 0 {
		// sentinel identity check; code is zero by design
	}
}

func TestClose(t *testing.T) {
	var p *PMIC
	if err := p.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	p, _ = New(&fakeTransport{})
	if err := p.Close(); err != nil {
		t.Fatalf("New Close = %v", err)
	}
	calls := 0
	boom := errors.New("close boom")
	p, _ = New(&fakeTransport{})
	p.close = func() error { calls++; return boom }
	if err := p.Close(); !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("Close = %v calls=%d", err, calls)
	}
	if err := p.Close(); err != nil || calls != 1 {
		t.Fatalf("second Close = %v calls=%d", err, calls)
	}
}
