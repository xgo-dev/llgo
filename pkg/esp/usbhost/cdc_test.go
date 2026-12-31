//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

package usbhost

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestCDCACM(t *testing.T) {
	f := newFakeDevice()
	f.devDesc = hidDeviceDescriptor()
	f.devDesc[4] = 2
	f.cfgDesc = cdcACMConfigBlob()
	f.lineCoding = []byte{0x00, 0xf4, 0x01, 0x00, 1, 2, 8} // 128000 2 stop even 8
	fc := newFakeController(f)
	dev := enumerateOK(t, fc)
	s, err := OpenSerial(dev)
	if err != nil {
		t.Fatalf("OpenSerial: %v", err)
	}
	if fc.dev.cdcLineState != 3 {
		t.Fatalf("DTR/RTS state = %d, want 3", fc.dev.cdcLineState)
	}
	if s.ctrlNum != 0 || s.epIn.Address != 0x82 || s.epOut.Address != 0x02 {
		t.Fatalf("serial binding: %+v", s)
	}
	lc, err := s.GetLineCoding()
	if err != nil || lc.Baud != 128000 || lc.StopBits != 1 || lc.Parity != 2 || lc.DataBits != 8 {
		t.Fatalf("GetLineCoding: %+v %v", lc, err)
	}
	want := LineCoding{Baud: 9600, StopBits: 0, Parity: 1, DataBits: 7}
	if err := s.SetLineCoding(want); err != nil {
		t.Fatalf("SetLineCoding: %v", err)
	}
	wb := want.bytes()
	if !bytes.Equal(fc.ctrl.outData, wb[:]) {
		t.Fatalf("line coding OUT = %v, want %v", fc.ctrl.outData, wb)
	}
	fc.dev.inData[2] = [][]byte{[]byte("hello")}
	buf := make([]byte, 16)
	n, err := s.Read(buf)
	if err != nil || n != 5 || string(buf[:n]) != "hello" {
		t.Fatalf("Read: n=%d buf=%q err=%v", n, buf[:n], err)
	}
	if n, err := s.Read(nil); err != nil || n != 0 {
		t.Fatalf("Read empty: %d %v", n, err)
	}
	if n, err := s.Write([]byte("world")); err != nil || n != 5 || string(fc.dev.outData[2]) != "world" {
		t.Fatalf("Write: n=%d out=%q err=%v", n, fc.dev.outData[2], err)
	}
	if n, err := s.Write(nil); err != nil || n != 0 {
		t.Fatalf("Write empty: %d %v", n, err)
	}
	big := bytes.Repeat([]byte{0x55}, 16385)
	if n, err := s.Write(big); err != nil || n != len(big) {
		t.Fatalf("Write big: n=%d err=%v", n, err)
	}
	if err := s.SetControlLineState(0); err != nil || fc.dev.cdcLineState != 0 {
		t.Fatalf("SetControlLineState: %v state=%d", err, fc.dev.cdcLineState)
	}
	s.SetTimeout(time.Millisecond)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := s.Read(buf); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read closed err = %v", err)
	}
	if _, err := s.Write([]byte{1}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write closed err = %v", err)
	}
	if err := s.SetLineCoding(want); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetLineCoding closed err = %v", err)
	}
	if _, err := s.GetLineCoding(); !errors.Is(err, ErrClosed) {
		t.Fatalf("GetLineCoding closed err = %v", err)
	}
	if err := s.SetControlLineState(1); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetControlLineState closed err = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// No control interface / no data interface / nil.
	nd := enumerateOK(t, newCDCFake())
	if _, err := OpenSerial(nd); !errors.Is(err, ErrNoSerial) {
		t.Fatalf("no control interface err = %v", err)
	}
	noData := newFakeDevice()
	noData.devDesc = hidDeviceDescriptor()
	noData.devDesc[4] = 2
	noData.cfgDesc = []byte{9, DescConfig, 18, 0, 1, 1, 0, 0x80, 50, 9, DescInterface, 0, 0, 0, 2, 2, 1, 0}
	nd2 := enumerateOK(t, newFakeController(noData))
	if _, err := OpenSerial(nd2); !errors.Is(err, ErrNoSerial) {
		t.Fatalf("no data interface err = %v", err)
	}
	if _, err := OpenSerial(nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil OpenSerial err = %v", err)
	}
	var nilS *Serial
	if _, err := nilS.Read(buf); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Read err = %v", err)
	}
	if _, err := nilS.Write(buf); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Write err = %v", err)
	}
	if err := nilS.Close(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Close err = %v", err)
	}
	if err := nilS.SetLineCoding(want); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil SetLineCoding err = %v", err)
	}
	if _, err := parseLineCoding([]byte{1, 2, 3}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("short line coding err = %v", err)
	}
	// Line coding parameters are validated before the control transfer.
	for _, bad := range []LineCoding{
		{Baud: 0, StopBits: 0, Parity: 0, DataBits: 8},
		{Baud: 9600, StopBits: 3, Parity: 0, DataBits: 8},
		{Baud: 9600, StopBits: 0, Parity: 5, DataBits: 8},
		{Baud: 9600, StopBits: 0, Parity: 0, DataBits: 9},
	} {
		if err := s.SetLineCoding(bad); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("SetLineCoding(%+v) = %v, want ErrInvalidArg", bad, err)
		}
	}
	// STALL propagated from line coding request.
	f3 := newFakeDevice()
	f3.devDesc = hidDeviceDescriptor()
	f3.devDesc[4] = 2
	f3.cfgDesc = cdcACMConfigBlob()
	f3.stallReq = cdcSetLine
	fc3 := newFakeController(f3)
	d3 := enumerateOK(t, fc3)
	if _, err := OpenSerial(d3); !errors.Is(err, ErrStall) {
		t.Fatalf("stalled SetLineCoding err = %v", err)
	}
}

// TestCDCAlternateSetting covers a CDC data interface whose bulk endpoints
// live in alternate setting 1 (alt 0 has none): the driver must select that
// setting before using the endpoints.
func TestCDCAlternateSetting(t *testing.T) {
	cfg := []byte{9, DescConfig, 50, 0, 1, 1, 0, 0x80, 50}
	ctrl := []byte{9, DescInterface, 0, 0, 0, 2, 2, 1, 0}
	alt0 := []byte{9, DescInterface, 1, 0, 0, 10, 0, 0, 0}
	alt1 := []byte{9, DescInterface, 1, 1, 2, 10, 0, 0, 0}
	epIn := []byte{7, DescEndpoint, 0x82, 2, 64, 0, 0}
	epOut := []byte{7, DescEndpoint, 0x02, 2, 64, 0, 0}
	blob := append([]byte{}, cfg...)
	for _, part := range [][]byte{ctrl, alt0, alt1, epIn, epOut} {
		blob = append(blob, part...)
	}
	f := newFakeDevice()
	f.devDesc = hidDeviceDescriptor()
	f.devDesc[4] = 2
	f.cfgDesc = blob
	fc := newFakeController(f)
	dev := enumerateOK(t, fc)
	s, err := OpenSerial(dev)
	if err != nil {
		t.Fatalf("OpenSerial: %v", err)
	}
	if fc.dev.ifaceAlt != 1 || fc.dev.ifaceAltNum != 1 {
		t.Fatalf("SET_INTERFACE = (iface %d, alt %d), want (1, 1)", fc.dev.ifaceAltNum, fc.dev.ifaceAlt)
	}
	if s.epIn.Address != 0x82 || s.epOut.Address != 0x02 {
		t.Fatalf("endpoints: %+v %+v", s.epIn, s.epOut)
	}
	// A SET_INTERFACE STALL is propagated out of OpenSerial.
	f.stallReq = 11
	fc2 := newFakeController(f)
	dev2 := enumerateOK(t, fc2)
	if _, err := OpenSerial(dev2); !errors.Is(err, ErrStall) {
		t.Fatalf("stalled SET_INTERFACE err = %v", err)
	}
}

func cdcACMConfigBlob() []byte {
	cfg := []byte{9, DescConfig, 41, 0, 1, 1, 0, 0x80, 50}
	ctrl := []byte{9, DescInterface, 0, 0, 0, 2, 2, 1, 0}
	data := []byte{9, DescInterface, 1, 0, 2, 10, 0, 0, 0}
	epIn := []byte{7, DescEndpoint, 0x82, 2, 64, 0, 0}
	epOut := []byte{7, DescEndpoint, 0x02, 2, 64, 0, 0}
	out := append([]byte{}, cfg...)
	out = append(out, ctrl...)
	out = append(out, data...)
	out = append(out, epIn...)
	out = append(out, epOut...)
	return out
}
