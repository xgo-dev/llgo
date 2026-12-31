//go:build esp32s3

package dac

import "testing"

type fakeReg map[uintptr]uint32

func (f fakeReg) read(a uintptr) uint32     { return f[a] }
func (f fakeReg) write(a uintptr, v uint32) { f[a] = v }
func (f fakeReg) set(a uintptr, m uint32)   { f[a] |= m }
func (f fakeReg) clear(a uintptr, m uint32) { f[a] &^= m }

func TestS3EnableWriteReadbackDisable(t *testing.T) {
	r := fakeReg{}
	if got := s3Enable(r, 0); got != 0 {
		t.Fatalf("enable ch0 = %d", got)
	}
	if r[dacS3GpioBase+dacS3GpioEnW1TC] != 1<<17 {
		t.Fatalf("gpio clear mask = %#x", r[dacS3GpioBase+dacS3GpioEnW1TC])
	}
	mux := r[dacS3IoMuxBase+dacS3IoMuxDac0]
	if mux&dacS3IoMuxFunIE != 0 || mux&dacS3IoMuxMcuSelMsk != dacS3IoMuxFuncGpio {
		t.Fatalf("mux = %#x", mux)
	}
	pad := r[dacS3PadDac0]
	if pad&dacS3XpdDac == 0 || pad&dacS3DacXpdForce == 0 ||
		pad&dacS3MuxSel != 0 || pad&dacS3PadIeBit != 0 ||
		pad&dacS3Rue != 0 || pad&dacS3Rde != 0 {
		t.Fatalf("pad cfg = %#x", pad)
	}
	if got := s3Write(r, 0, 0xA5); got != 0 {
		t.Fatalf("write = %d", got)
	}
	if got := s3Readback(r, 0); got != 0xA5 {
		t.Fatalf("readback = %#x", got)
	}
	// Channel 1 touches its own pad and GPIO18 bit.
	if got := s3Enable(r, 1); got != 0 {
		t.Fatalf("enable ch1 = %d", got)
	}
	if r[dacS3GpioBase+dacS3GpioEnW1TC] != 1<<18 {
		t.Fatalf("gpio clear mask ch1 = %#x", r[dacS3GpioBase+dacS3GpioEnW1TC])
	}
	if got := s3Write(r, 1, 0x3C); got != 0 || s3Readback(r, 1) != 0x3C {
		t.Fatalf("ch1 write/readback = %d/%#x", got, s3Readback(r, 1))
	}
	if r[dacS3PadDac0]&dacS3PadDacMask != 0xA5<<3 {
		t.Fatal("channel 1 write clobbered channel 0 data")
	}
	if got := s3Disable(r, 1); got != 0 {
		t.Fatalf("disable ch1 = %d", got)
	}
	if r[dacS3PadDac1]&(dacS3XpdDac|dacS3DacXpdForce) != 0 {
		t.Fatal("disable did not clear power bits")
	}
	if got := s3Enable(r, 2); got != errBadChannel {
		t.Fatalf("bad enable = %d", got)
	}
	if got := s3Write(r, -1, 0); got != errBadChannel {
		t.Fatalf("bad write = %d", got)
	}
	if got := s3Disable(r, 2); got != errBadChannel {
		t.Fatalf("bad disable = %d", got)
	}
}
