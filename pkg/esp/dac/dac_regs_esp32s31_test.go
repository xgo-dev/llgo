//go:build esp32s31

package dac

import "testing"

type fakeReg map[uintptr]uint32

func (f fakeReg) read(a uintptr) uint32     { return f[a] }
func (f fakeReg) write(a uintptr, v uint32) { f[a] = v }
func (f fakeReg) set(a uintptr, m uint32)   { f[a] |= m }
func (f fakeReg) clear(a uintptr, m uint32) { f[a] &^= m }

func TestS31InitEnableWriteDisable(t *testing.T) {
	r := fakeReg{dacS31Clkrst: dacS31RstEn}
	if got := s31Init(r); got != 0 {
		t.Fatalf("init = %d", got)
	}
	if r[dacS31Clkrst]&dacS31ClkEn == 0 || r[dacS31Clkrst]&dacS31RstEn != 0 {
		t.Fatalf("clkrst = %#x", r[dacS31Clkrst])
	}
	if r[dacS31Base+dacS31Date]&dacS31DateClkEn == 0 {
		t.Fatal("date clk_en not set")
	}
	if got := s31Enable(r, 0); got != 0 {
		t.Fatalf("enable ch0 = %d", got)
	}
	if r[dacS31Base+dacS31PadCfg]&(dacS31XpdPad0|dacS31DbufPad0|dacS31DbufRange0) == 0 {
		t.Fatalf("pad cfg = %#x", r[dacS31Base+dacS31PadCfg])
	}
	if r[dacS31Base+dacS31SintxCfg]&dacS31SwTone == 0 {
		t.Fatal("sw_tone not set")
	}
	if got := s31Write(r, 0, 0xFF); got != 0 {
		t.Fatalf("write ch0 = %d", got)
	}
	if got := s31Readback(r, 0); got != 0xFF {
		t.Fatalf("readback ch0 = %#x", got)
	}
	if got := s31Write(r, 1, 0x80); got != 0 || s31Readback(r, 1) != 0x80 {
		t.Fatalf("ch1 write/readback = %d/%#x", got, s31Readback(r, 1))
	}
	if s31Readback(r, 0) != 0xFF {
		t.Fatal("ch1 write clobbered ch0")
	}
	if got := s31Enable(r, 1); got != 0 {
		t.Fatalf("enable ch1 = %d", got)
	}
	if r[dacS31Base+dacS31PadCfg]&(dacS31XpdPad1|dacS31DbufPad1|dacS31DbufRange1) == 0 {
		t.Fatalf("pad cfg ch1 = %#x", r[dacS31Base+dacS31PadCfg])
	}
	if got := s31Disable(r, 0); got != 0 {
		t.Fatalf("disable ch0 = %d", got)
	}
	if r[dacS31Base+dacS31PadCfg]&(dacS31XpdPad0|dacS31DbufPad0|dacS31DbufRange0) != 0 {
		t.Fatal("disable did not clear ch0 pad bits")
	}
	if r[dacS31Base+dacS31PadCfg]&dacS31XpdPad1 == 0 {
		t.Fatal("disable ch0 clobbered ch1")
	}
	if got := s31Enable(r, 2); got != errBadChannel {
		t.Fatalf("bad enable = %d", got)
	}
	if got := s31Write(r, -1, 0); got != errBadChannel {
		t.Fatalf("bad write = %d", got)
	}
	if got := s31Disable(r, 2); got != errBadChannel {
		t.Fatalf("bad disable = %d", got)
	}
}
