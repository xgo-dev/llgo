//go:build esp32s31

// Host checks for the S31 PCNT register table.
package pcnt

import "testing"

func TestRegisters(t *testing.T) {
	if pcntBase0 != 0x20389000 || pcntBase1 != 0x2039D000 {
		t.Fatal("PCNT bases drifted")
	}
	if pcntUnitStride != 0x10 || pcntRegCntBase != 0x40 ||
		pcntRegStatus != 0x60 || pcntRegCtrl != 0x70 {
		t.Fatal("PCNT block offsets drifted")
	}
	if hpClkrstPcntCtrl != 0x138 {
		t.Fatalf("PCNT_CTRL0 offset = 0x%X", hpClkrstPcntCtrl)
	}
	if gpioFuncInSelOff != 0x2F4 || gpioConstHigh != 0x80 || gpioConstLow != 0xC0 {
		t.Fatal("GPIO matrix input facts drifted")
	}
	if pcntSigPulseBase0 != 141 || pcntSigCtrlBase0 != 149 ||
		pcntSigPulseBase1 != 204 || pcntSigCtrlBase1 != 72 {
		t.Fatal("PCNT signal map drifted")
	}
	if pcntConf0Ch0PosSh != 18 || pcntConf0Ch1LCtrlSh != 30 || pcntCtrlClkEn != 1<<16 {
		t.Fatal("PCNT field positions drifted")
	}
}
