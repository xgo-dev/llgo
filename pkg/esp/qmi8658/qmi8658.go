// Package qmi8658 drives the QMI8658 6-axis accelerometer/gyroscope used on
// the xatom ESP32-S3 board.
//
// The IMU sits on the shared I2C bus at 7-bit address 0x6B (0x69 is not the
// board's address) and reports WHO_AM_I = 0x05.  The package is transport-
// only; callers bind an I2C device (pkg/esp/i2c) through Transport.
//
// Init follows the sequence verified on the xatom board: soft reset, CTRL1
// address auto-increment, CTRL2 accelerometer range/rate 0x26, CTRL3 gyro
// range/rate 0x66, CTRL5 low-pass 0x00, CTRL8 interrupt pin enable 0xC2,
// CTRL7 enable both sensors 0x03.  Read returns raw little-endian int16
// counts (the probe firmware treats the conversion/calibration as
// unverified), together with the status register.
package qmi8658

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

const (
	// Addr is the 7-bit I2C address of the QMI8658 on the xatom board.
	Addr uint8 = 0x6B
	// ChipID is the expected WHO_AM_I value.
	ChipID uint8 = 0x05
)

// Register addresses from the QMI8658 register map.
const (
	RegWhoAmI uint8 = 0x00
	RegRev    uint8 = 0x01
	RegCtrl1  uint8 = 0x02
	RegCtrl2  uint8 = 0x03
	RegCtrl3  uint8 = 0x04
	RegCtrl5  uint8 = 0x06
	RegCtrl7  uint8 = 0x08
	RegCtrl8  uint8 = 0x09
	RegStatus uint8 = 0x2D
	RegData   uint8 = 0x35 // 12 bytes: accel XYZ then gyro XYZ, LE int16
	RegReset  uint8 = 0x60
)

// Error sentinels.
var (
	ErrInvalidArg  = esperr.New("esp/qmi8658: invalid argument")
	ErrBadChip     = esperr.New("esp/qmi8658: unexpected chip id")
	ErrNotEnabled  = esperr.New("esp/qmi8658: sensors not enabled")
	ErrShortData   = esperr.New("esp/qmi8658: short sample")
	ErrUnsupported = esperr.New("esp/qmi8658: unsupported on this build")
)

// Transport is the register interface the IMU needs.  A *i2c.Device
// satisfies it directly.
type Transport interface {
	Write(data []byte) error
	WriteRead(write, read []byte) error
}

// Sample is one raw six-axis reading.
type Sample struct {
	Accel  [3]int16
	Gyro   [3]int16
	Status uint8
}

// Device is a QMI8658 client bound to an I2C transport.
type Device struct {
	dev   Transport
	delay func(time.Duration)
	close func() error
}

// New wraps dev in an IMU client.  The caller keeps ownership of the I2C
// device and bus.
func New(dev Transport) (*Device, error) {
	if dev == nil {
		return nil, esperr.Wrap("qmi8658: new", ErrInvalidArg)
	}
	return &Device{dev: dev, delay: time.Sleep}, nil
}

// Close releases the transport opened by Open. It is safe on nil, on a
// handle from New, and after an earlier Close.
func (d *Device) Close() error {
	if d == nil || d.close == nil {
		return nil
	}
	close := d.close
	d.close = nil
	return close()
}

func (d *Device) readReg(reg uint8) (uint8, error) {
	if d == nil || d.dev == nil {
		return 0, esperr.Wrap("qmi8658: read", ErrInvalidArg)
	}
	var b [1]byte
	if err := d.dev.WriteRead([]byte{reg}, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func (d *Device) readRegs(reg uint8, out []byte) error {
	if d == nil || d.dev == nil {
		return esperr.Wrap("qmi8658: read", ErrInvalidArg)
	}
	if len(out) == 0 {
		return nil
	}
	return d.dev.WriteRead([]byte{reg}, out)
}

func (d *Device) writeReg(reg, val uint8) error {
	if d == nil || d.dev == nil {
		return esperr.Wrap("qmi8658: write", ErrInvalidArg)
	}
	return d.dev.Write([]byte{reg, val})
}

// Probe reads WHO_AM_I and verifies it is a QMI8658.
func (d *Device) Probe() (uint8, error) {
	id, err := d.readReg(RegWhoAmI)
	if err != nil {
		return 0, err
	}
	if id != ChipID {
		return id, esperr.Wrap("qmi8658: probe", ErrBadChip)
	}
	return id, nil
}

// Revision reads the revision register (diagnostic only).
func (d *Device) Revision() (uint8, error) {
	return d.readReg(RegRev)
}

type regValue struct{ reg, val uint8 }

// initSeq is the sequence measured on the xatom board's QMI8658.
var initSeq = [...]regValue{
	{RegReset, 0xB0},
	{RegCtrl1, 0x78},
	{RegCtrl2, 0x26},
	{RegCtrl3, 0x66},
	{RegCtrl5, 0x00},
	{RegCtrl8, 0xC2},
	{RegCtrl7, 0x03},
}

// Init probes the chip, applies the board init sequence, waits for the
// sensor to settle and verifies that CTRL7 has both sensors enabled.
func (d *Device) Init() error {
	if d == nil || d.dev == nil {
		return esperr.Wrap("qmi8658: init", ErrInvalidArg)
	}
	if _, err := d.Probe(); err != nil {
		return err
	}
	for i, w := range initSeq {
		if err := d.writeReg(w.reg, w.val); err != nil {
			return err
		}
		if i == 0 && d.delay != nil {
			d.delay(30 * time.Millisecond)
		}
	}
	if d.delay != nil {
		d.delay(50 * time.Millisecond)
	}
	ctrl7, err := d.readReg(RegCtrl7)
	if err != nil {
		return err
	}
	if ctrl7&0x03 != 0x03 {
		return esperr.Wrap("qmi8658: init", ErrNotEnabled)
	}
	return nil
}

func le16(b []byte) int16 {
	return int16(uint16(b[0]) | uint16(b[1])<<8)
}

// ReadStatus reads the status register (also acknowledges a latched
// data-ready interrupt).
func (d *Device) ReadStatus() (uint8, error) {
	return d.readReg(RegStatus)
}

// Read reads the status register and the 12-byte accel+gyro sample.  The
// fixed-size read is filled or rejected by the I2C transport contract; use
// DecodeSample to decode a raw block supplied by another transport.
func (d *Device) Read() (Sample, error) {
	if d == nil || d.dev == nil {
		return Sample{}, esperr.Wrap("qmi8658: read", ErrInvalidArg)
	}
	st, err := d.readReg(RegStatus)
	if err != nil {
		return Sample{}, err
	}
	var raw [12]byte
	if err := d.readRegs(RegData, raw[:]); err != nil {
		return Sample{}, err
	}
	s, err := DecodeSample(raw[:])
	if err != nil {
		return Sample{}, err
	}
	s.Status = st
	return s, nil
}

// DecodeSample decodes a raw 12-byte accel+gyro block into a Sample with
// status zero.  It is exported so host tests and alternate transports can
// share the layout without going through I2C.
func DecodeSample(raw []byte) (Sample, error) {
	if len(raw) < 12 {
		return Sample{}, esperr.Wrap("qmi8658: decode", ErrShortData)
	}
	return Sample{
		Accel: [3]int16{le16(raw[0:2]), le16(raw[2:4]), le16(raw[4:6])},
		Gyro:  [3]int16{le16(raw[6:8]), le16(raw[8:10]), le16(raw[10:12])},
	}, nil
}
