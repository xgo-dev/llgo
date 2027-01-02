//go:build esp32s31

package twai

import "testing"

func TestESP32S31TWAI33Constants(t *testing.T) {
	if twaiClockHz != 80_000_000 || twaiCyclesPerUS != 160 || twaiMaxControllers != 2 {
		t.Fatalf("clock/config constants: %d %d %d", twaiClockHz, twaiCyclesPerUS, twaiMaxControllers)
	}
	if twaiS31Base0 != 0x20394000 || twaiS31Base1 != 0x20395000 {
		t.Fatalf("TWAIFD bases: %#x %#x", twaiS31Base0, twaiS31Base1)
	}
	if twaiS31RegMode != 0x04 || twaiS31RegStatus != 0x08 || twaiS31RegCommand != 0x0c ||
		twaiS31RegBTR != 0x24 || twaiS31RegEwl != 0x2c || twaiS31RegRecTec != 0x30 ||
		twaiS31RegFiltMaskA != 0x3c || twaiS31RegFiltValA != 0x40 || twaiS31RegFiltCtrl != 0x5c ||
		twaiS31RegRxStatus != 0x68 || twaiS31RegRxData != 0x6c ||
		twaiS31RegTxStatus != 0x70 || twaiS31RegTxCmd != 0x74 || twaiS31RegTxBuf0 != 0x100 {
		t.Fatal("TWAIFD register offset mismatch")
	}
	if twaiS31ModeBMM != 1<<1 || twaiS31ModeSTM != 1<<2 || twaiS31ModeAFM != 1<<3 ||
		twaiS31ModeFDE != 1<<4 || twaiS31ModeROM != 1<<6 || twaiS31ModeRXBAM != 1<<9 ||
		twaiS31ModeILBP != 1<<21 || twaiS31ModeENA != 1<<22 || twaiS31ModeTBFBO != 1<<25 {
		t.Fatal("TWAIFD mode bit mismatch")
	}
	if twaiS31CmdRRB != 1<<2 || twaiS31CmdCDO != 1<<3 || twaiS31CmdERCRST != 1<<4 ||
		twaiS31TxCE != 1 || twaiS31TxCR != 2 || twaiS31TxCA != 4 || twaiS31TxB0 != 1<<8 {
		t.Fatal("TWAIFD command bit mismatch")
	}
	if twaiS31StatusRXNE != 1 || twaiS31StatusDOR != 2 || twaiS31StatusEWL != 1<<6 {
		t.Fatal("TWAIFD status bit mismatch")
	}
	if twaiS31ClkrstBase != 0x20587000 || twaiS31ClkrstOff0 != 0x10c || twaiS31ClkrstOff1 != 0x110 ||
		twaiS31HpSysBase != 0x20586000 || twaiS31MemLpOff0 != 0x228 || twaiS31MemLpOff1 != 0x2a4 {
		t.Fatal("clock/memory power register mismatch")
	}
	if twaiS31GpioBase != 0x20583000 || twaiS31GpioOutSel != 0xaf4 || twaiS31GpioInSel != 0x2f4 ||
		twaiS31OutMask != 0x1ff || twaiS31InMask != 0xff || twaiS31InMatrix != 1<<9 ||
		twaiS31ConstHigh != 0x80 || twaiS31PinCount != 62 || twaiS31PinGapMask != 1<<29|1<<41 {
		t.Fatal("S31 GPIO matrix mismatch")
	}
}
