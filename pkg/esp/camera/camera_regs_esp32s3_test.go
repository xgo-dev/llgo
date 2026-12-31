//go:build esp32s3

package camera

import "testing"

type fakeCamReg map[uintptr]uint32

func (f fakeCamReg) read(a uintptr) uint32     { return f[a] }
func (f fakeCamReg) write(a uintptr, v uint32) { f[a] = v }
func (f fakeCamReg) set(a uintptr, m uint32)   { f[a] |= m }
func (f fakeCamReg) clear(a uintptr, m uint32) { f[a] &^= m }

func TestCamS3ConfigureStartStop(t *testing.T) {
	r := fakeCamReg{}
	cfg := validCameraConfig()
	if got := camS3Configure(r, cfg); got != 0 {
		t.Fatalf("configure = %d", got)
	}
	if r[camS3SysBase+camS3PeripClkEn1]&camS3LcdCamClkEn == 0 {
		t.Fatal("LCD_CAM clock not enabled")
	}
	if r[camS3SysBase+camS3PeripRstEn1]&camS3SysBusInitBit != 0 {
		t.Fatal("LCD_CAM reset not released")
	}
	// Data0 pin 4, signal 133.
	inSel := r[camS3GpioBase+camS3InSel+uintptr(camS3SigData0*4)]
	if inSel != 4|camS3InSelB {
		t.Fatalf("data0 in sel = %#x", inSel)
	}
	// PCLK pin 1 signal 149, DE pin 2 signal 150, VSYNC pin 3 signal 152.
	if r[camS3GpioBase+camS3InSel+uintptr(camS3SigPclk*4)] != 1|camS3InSelB ||
		r[camS3GpioBase+camS3InSel+uintptr(camS3SigDE*4)] != 2|camS3InSelB ||
		r[camS3GpioBase+camS3InSel+uintptr(camS3SigVSync*4)] != 3|camS3InSelB {
		t.Fatal("control pin input routing")
	}
	// XCLK pin 0 output signal 149 and output enable.
	if r[camS3GpioBase+camS3OutSel] != camS3SigClk ||
		r[camS3GpioBase+camS3GpioEnW1TS]&1 == 0 {
		t.Fatalf("xclk routing out=%#x en=%#x", r[camS3GpioBase+camS3OutSel], r[camS3GpioBase+camS3GpioEnW1TS])
	}
	ctrl := r[camS3Base+camS3Ctrl]
	if ctrl&camS3CtrlVsEOF == 0 || ctrl&camS3CtrlClkSelMsk != camS3CtrlClkXtal ||
		(ctrl&camS3CtrlDivMsk)>>camS3CtrlDivSh != 2 || ctrl&camS3CtrlStopEn != 0 {
		t.Fatalf("cam ctrl = %#x", ctrl)
	}
	if r[camS3Base+camS3Ctrl1]&(camS3Ctrl1Start|camS3Ctrl1Reset|camS3Ctrl1FifoReset) != 0 {
		t.Fatalf("cam ctrl1 after config = %#x", r[camS3Base+camS3Ctrl1])
	}
	camS3Start(r, 320*240)
	if r[camS3Base+camS3Ctrl1]&camS3Ctrl1Start == 0 {
		t.Fatal("cam_start not set")
	}
	if r[camS3Base+camS3Ctrl]&camS3CtrlUpdate == 0 {
		t.Fatal("cam_update not set")
	}
	// Frame length > 16-bit leaves the byte-length field clear (VSYNC EOF).
	if r[camS3Base+camS3Ctrl1]&camS3Ctrl1ByteLenMsk != 0 {
		t.Fatalf("byte len = %#x", r[camS3Base+camS3Ctrl1]&camS3Ctrl1ByteLenMsk)
	}
	camS3Start(r, 1234)
	if r[camS3Base+camS3Ctrl1]&camS3Ctrl1ByteLenMsk != 1234 {
		t.Fatalf("byte len small = %d", r[camS3Base+camS3Ctrl1]&camS3Ctrl1ByteLenMsk)
	}
	camS3Stop(r)
	if r[camS3Base+camS3Ctrl1]&camS3Ctrl1Start != 0 {
		t.Fatal("cam_start not cleared")
	}
	if got := camS3Configure(r, Config{}); got != errBadConfig {
		t.Fatalf("bad configure = %d", got)
	}
	camS3DisableClock(r)
	if r[camS3SysBase+camS3PeripClkEn1]&camS3LcdCamClkEn != 0 {
		t.Fatal("LCD_CAM clock not disabled")
	}
}

func TestCamS3HighPinsAndClock(t *testing.T) {
	r := fakeCamReg{}
	cfg := validCameraConfig()
	cfg.Data = [8]int32{40, 41, 42, 43, 44, 45, 46, 47}
	cfg.VSYNC, cfg.DE, cfg.PCLK, cfg.XCLK = 48, 39, 38, 37
	cfg.XCLKFreq = 10_000_000
	if got := camS3Configure(r, cfg); got != 0 {
		t.Fatalf("configure = %d", got)
	}
	if r[camS3GpioBase+camS3GpioEnW1TC1]&(1<<(48-32)) == 0 {
		t.Fatalf("high pin clear mask = %#x", r[camS3GpioBase+camS3GpioEnW1TC1])
	}
	if r[camS3GpioBase+camS3GpioEnW1TS1]&(1<<(37-32)) == 0 {
		t.Fatalf("high pin out enable = %#x", r[camS3GpioBase+camS3GpioEnW1TS1])
	}
	ctrl := r[camS3Base+camS3Ctrl]
	if (ctrl&camS3CtrlDivMsk)>>camS3CtrlDivSh != 4 {
		t.Fatalf("div for 10MHz = %d", (ctrl&camS3CtrlDivMsk)>>camS3CtrlDivSh)
	}
}
