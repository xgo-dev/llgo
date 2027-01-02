// Package axp2101 drives the X-Powers AXP2101 power management IC used on
// the xatom ESP32-S3 board.
//
// The PMIC sits on the shared I2C bus at 7-bit address 0x35 (not the common
// 0x34 address).  This package is transport-only: callers bind an I2C device
// (pkg/esp/i2c) through Transport, which keeps the register decoding
// host-testable.  The driver only reads status, ADC and fuel-gauge registers;
// it never writes charger, rail or battery-model configuration.
//
// # Usage
//
//	bus, _ := i2c.NewBus(3, 2)
//	dev, _ := bus.Device(axp2101.Addr, 400000)
//	pmic, _ := axp2101.New(dev)
//	if err := pmic.Probe(); err != nil { ... }
//	batt, _ := pmic.Battery()
//	println(batt.Millivolts, batt.Percent, batt.Charging)
package axp2101

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	// Addr is the 7-bit I2C address of the AXP2101 on the xatom board.
	Addr uint8 = 0x35
	// ChipID is the value expected in RegChipID.
	ChipID uint8 = 0x4A
)

// Register addresses used by the read-only battery path.
const (
	RegStatus1    uint8 = 0x00 // battery present, VBUS good, charge flow/phase
	RegStatus2    uint8 = 0x01 // VBUS/charge state bits
	RegChipID     uint8 = 0x03 // 0x4A on AXP2101
	RegAdcEnable  uint8 = 0x30 // ADC channel enables
	RegBatteryADC uint8 = 0x34 // 0x34 high / 0x35 low (11-bit battery voltage)
	RegSOC        uint8 = 0xA4 // fuel-gauge state of charge, 0..100 %
)

// Error sentinels.  I2C transport failures are returned unchanged or wrapped
// so callers can still match the underlying pkg/esp/i2c sentinel.
var (
	ErrInvalidArg  = esperr.New("esp/axp2101: invalid argument")
	ErrBadChip     = esperr.New("esp/axp2101: unexpected chip id")
	ErrNotPresent  = esperr.New("esp/axp2101: battery not present")
	ErrInvalid     = esperr.New("esp/axp2101: invalid reading")
	ErrUnsupported = esperr.New("esp/axp2101: unsupported on this build")
)

// Transport is the register interface the PMIC needs.  A *i2c.Device
// satisfies it directly.
type Transport interface {
	Write(data []byte) error
	WriteRead(write, read []byte) error
}

// PMIC is a read-only AXP2101 client bound to an I2C transport.
type PMIC struct {
	dev   Transport
	close func() error
}

// New wraps dev in a PMIC client.  The caller keeps ownership of the I2C
// device and bus.
func New(dev Transport) (*PMIC, error) {
	if dev == nil {
		return nil, esperr.Wrap("axp2101: new", ErrInvalidArg)
	}
	return &PMIC{dev: dev}, nil
}

// Close releases the transport opened by Open. It is safe on nil, on a
// handle from New, and after an earlier Close.
func (p *PMIC) Close() error {
	if p == nil || p.close == nil {
		return nil
	}
	close := p.close
	p.close = nil
	return close()
}

func (p *PMIC) readReg(reg uint8) (uint8, error) {
	if p == nil || p.dev == nil {
		return 0, esperr.Wrap("axp2101: read", ErrInvalidArg)
	}
	var b [1]byte
	if err := p.dev.WriteRead([]byte{reg}, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func (p *PMIC) readRegs(reg uint8, out []byte) error {
	if p == nil || p.dev == nil {
		return esperr.Wrap("axp2101: read", ErrInvalidArg)
	}
	if len(out) == 0 {
		return nil
	}
	return p.dev.WriteRead([]byte{reg}, out)
}

// Probe reads RegChipID and verifies it is an AXP2101.
func (p *PMIC) Probe() (uint8, error) {
	id, err := p.readReg(RegChipID)
	if err != nil {
		return 0, err
	}
	if id != ChipID {
		return id, esperr.Wrap("axp2101: probe", ErrBadChip)
	}
	return id, nil
}

// ChargeFlow describes the battery charge direction reported by RegStatus2.
type ChargeFlow uint8

const (
	FlowStandby     ChargeFlow = 0
	FlowCharging    ChargeFlow = 1
	FlowDischarging ChargeFlow = 2
)

// ChargePhase describes the charger phase reported by RegStatus2.
type ChargePhase uint8

const (
	PhaseTrickle   ChargePhase = 0
	PhasePrecharge ChargePhase = 1
	PhaseCC        ChargePhase = 2
	PhaseCV        ChargePhase = 3
	PhaseDone      ChargePhase = 4
	PhaseStop      ChargePhase = 5
)

// Status is the decoded charging state.
type Status struct {
	BatteryPresent bool
	VBUSPresent    bool
	Charging       bool
	Flow           ChargeFlow
	Phase          ChargePhase
	// Raw holds the two status bytes for diagnostics.
	Raw [2]uint8
}

// Status reads and decodes RegStatus1/RegStatus2.
func (p *PMIC) Status() (Status, error) {
	var raw [2]byte
	if err := p.readRegs(RegStatus1, raw[:]); err != nil {
		return Status{}, err
	}
	s := Status{
		BatteryPresent: raw[0]&0x08 != 0,
		VBUSPresent:    raw[0]&0x20 != 0 && raw[1]&0x08 == 0,
		Flow:           ChargeFlow((raw[1] >> 5) & 3),
		Phase:          ChargePhase(raw[1] & 7),
		Raw:            [2]uint8{raw[0], raw[1]},
	}
	s.Charging = s.Flow == FlowCharging
	return s, nil
}

// Battery is one decoded battery sample.
type Battery struct {
	Present    bool
	Charging   bool
	Flow       ChargeFlow
	Phase      ChargePhase
	Millivolts int
	Percent    int
	// Valid flags distinguish a missing/unenabled channel from a real zero.
	VoltageValid bool
	PercentValid bool
}

// Battery reads status, battery voltage and state of charge.  A channel
// that is disabled or reports its all-ones sentinel is marked invalid rather
// than returned as a bogus measurement.
func (p *PMIC) Battery() (Battery, error) {
	st, err := p.Status()
	if err != nil {
		return Battery{}, err
	}
	b := Battery{
		Present:  st.BatteryPresent,
		Charging: st.Charging,
		Flow:     st.Flow,
		Phase:    st.Phase,
	}
	adcEnable, err := p.readReg(RegAdcEnable)
	if err != nil {
		return Battery{}, err
	}
	var adc [2]byte
	if err := p.readRegs(RegBatteryADC, adc[:]); err != nil {
		return Battery{}, err
	}
	rawMV := (int(adc[0]&0x1F) << 8) | int(adc[1])
	if b.Present && adcEnable&0x01 != 0 && rawMV != 0x1FFF {
		b.Millivolts = rawMV
		b.VoltageValid = true
	}
	soc, err := p.readReg(RegSOC)
	if err != nil {
		return Battery{}, err
	}
	if b.Present && soc <= 100 {
		b.Percent = int(soc)
		b.PercentValid = true
	}
	return b, nil
}

// BatteryMillivolts is a convenience wrapper around Battery that returns
// ErrNotPresent or ErrInvalid when the voltage channel has no valid reading.
func (p *PMIC) BatteryMillivolts() (int, error) {
	b, err := p.Battery()
	if err != nil {
		return 0, err
	}
	if !b.Present {
		return 0, esperr.Wrap("axp2101: battery voltage", ErrNotPresent)
	}
	if !b.VoltageValid {
		return 0, esperr.Wrap("axp2101: battery voltage", ErrInvalid)
	}
	return b.Millivolts, nil
}

// BatteryPercent returns the fuel-gauge state of charge, or ErrNotPresent /
// ErrInvalid when no valid reading is available.
func (p *PMIC) BatteryPercent() (int, error) {
	b, err := p.Battery()
	if err != nil {
		return 0, err
	}
	if !b.Present {
		return 0, esperr.Wrap("axp2101: battery percent", ErrNotPresent)
	}
	if !b.PercentValid {
		return 0, esperr.Wrap("axp2101: battery percent", ErrInvalid)
	}
	return b.Percent, nil
}
