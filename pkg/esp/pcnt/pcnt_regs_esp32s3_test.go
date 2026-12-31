//go:build esp32s3

// Host checks for the S3 PCNT register table.
package pcnt

import "testing"

func TestRegisters(t *testing.T) {
	if pcntBase0 != 0x60017000 {
		t.Fatalf("pcntBase0 = 0x%X", pcntBase0)
	}
	if pcntUnitStride != 0x0C || pcntRegConf0 != 0 || pcntRegConf1 != 4 || pcntRegConf2 != 8 ||
		pcntRegCntBase != 0x30 || pcntRegStatus != 0x50 || pcntRegIntRaw != 0x40 ||
		pcntRegIntClr != 0x4C || pcntRegCtrl != 0x60 {
		t.Fatal("PCNT register offsets drifted")
	}
	if pcntConf0FilterThresMsk != 0x3FF || pcntConf0FilterEn != 1<<10 || pcntConf0EventMsk != 0x1F<<11 {
		t.Fatal("CONF0 filter/event fields drifted")
	}
	if pcntConf0Ch0NegSh != 16 || pcntConf0Ch0PosSh != 18 || pcntConf0Ch0HCtrlSh != 20 ||
		pcntConf0Ch0LCtrlSh != 22 || pcntConf0Ch1NegSh != 24 || pcntConf0Ch1PosSh != 26 ||
		pcntConf0Ch1HCtrlSh != 28 || pcntConf0Ch1LCtrlSh != 30 {
		t.Fatal("CONF0 channel field positions drifted")
	}
	if pcntCtrlClkEn != 1<<16 {
		t.Fatal("CTRL clk_en drifted")
	}
	if sysPeripClkEn0 != 0x18 || sysPeripRstEn0 != 0x20 || sysPcntClkEn != 1<<10 || sysPcntRst != 1<<10 {
		t.Fatal("SYSTEM PCNT clock/reset bits drifted")
	}
	if gpioFuncInSelOff != 0x154 || gpioFuncInSelMsk != 0x3F || gpioFuncInInv != 1<<6 ||
		gpioFuncInMatrixSel != 1<<7 || gpioConstHigh != 0x38 || gpioConstLow != 0x3C {
		t.Fatal("GPIO matrix facts drifted")
	}
	if ioMuxFirstOffset != 0x04 || ioMuxStride != 4 {
		t.Fatal("IO_MUX addressing drifted")
	}
	if pcntSigPulseBase != 33 || pcntSigCtrlBase != 35 {
		t.Fatal("PCNT signal bases drifted")
	}
	if bmPulseSig(0, 0) != 33 || bmPulseSig(0, 1) != 34 || bmPulseSig(1, 0) != 37 || bmPulseSig(3, 1) != 46 {
		t.Fatal("pulse signal mapping drifted")
	}
	if bmCtrlSig(0, 0) != 35 || bmCtrlSig(0, 1) != 36 || bmCtrlSig(1, 0) != 39 || bmCtrlSig(3, 1) != 48 {
		t.Fatal("ctrl signal mapping drifted")
	}
	if pcntUnitCount != 4 || pcntPinCount != 49 {
		t.Fatal("unit/pin counts drifted")
	}
}
