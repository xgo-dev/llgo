//go:build esp32c3

// Host checks for the C3 RMT register table.
package rmt

import "testing"

func TestRegisters(t *testing.T) {
	if rmtBase != 0x60016000 || rmtMemBase != 0x60016400 {
		t.Fatal("RMT bases drifted")
	}
	if rmtRegTxConf0Base != 0x10 || rmtRegRxConf0Base != 0x18 || rmtRxConfStride != 0x08 ||
		rmtRegTxStatus != 0x28 || rmtRegRxStatus != 0x30 ||
		rmtRegIntRaw != 0x38 || rmtRegIntClr != 0x44 ||
		rmtRegSysConf != 0x68 || rmtRegRefCntRst != 0x70 {
		t.Fatal("RMT register offsets drifted")
	}
	if rmtTxStart != 1<<0 || rmtTxConfUpdate != 1<<24 || rmtTxDivSh != 8 || rmtTxMemSizeSh != 16 ||
		rmtTxMemSizeMsk != 0x7<<16 {
		t.Fatal("TX CONF0 field positions drifted")
	}
	if rmtRxIdleSh != 8 || rmtRxMemSizeSh != 23 || rmtRxMemSizeMsk != 0x7<<23 ||
		rmtRxEn != 1<<0 || rmtRxMemOwnerHw != 1<<3 || rmtRxConfUpdate != 1<<15 {
		t.Fatal("RX CONF field positions drifted")
	}
	// The RX CONF0 word configRX_ builds allocates one memory block. Start from
	// the register reset value (rmt_reg.h:206-236: carrier bits set, mem_size 1)
	// and decode the write result through the header layout (mem_size [25:23])
	// so a wrong shift/mask pair cannot hide behind the constants it is built
	// from.
	conf0 := uint32(1<<29 | 1<<28 | 1<<23 | 0x7fff<<8 | 2)
	conf0 &^= rmtRxDivMsk | rmtRxIdleMsk | rmtRxMemSizeMsk | rmtRxCarrierEn
	conf0 |= 1 | (rmtRxIdleThres << rmtRxIdleSh) | 1<<rmtRxMemSizeSh
	if got := (conf0 >> 23) & 0x7; got != 1 {
		t.Fatalf("RX CONF0 mem_size field = %d, want 1 block", got)
	}
	if conf0&(3<<26|rmtRxCarrierEn) != 0 {
		t.Fatalf("RX CONF0 write touched reserved/carrier bits: %#x", conf0)
	}
	if rmtIntTxEndBase != 0 || rmtIntRxEndBase != 2 {
		t.Fatal("interrupt bit bases drifted")
	}
	if rmtSysApbFifoMask != 1<<0 || rmtSysSclkSelSh != 24 || rmtSysSclkSelXtal != 3 ||
		rmtSysSclkActive != 1<<26 || rmtSysClkEn != 1<<31 {
		t.Fatal("SYS_CONF facts drifted")
	}
	if sysPeripClkEn0 != 0x10 || sysPeripRstEn0 != 0x18 || sysRmtClkEn != 1<<9 || sysRmtRst != 1<<9 {
		t.Fatal("SYSTEM clock/reset bits drifted")
	}
	if gpioFuncOutSelOff != 0x554 || gpioFuncInSelOff != 0x154 || gpioFuncInSelMsk != 0x1F ||
		gpioFuncInInv != 1<<5 || gpioFuncInMatrixSel != 1<<6 ||
		gpioConstHigh != 0x1E || gpioConstLow != 0x1F {
		t.Fatal("GPIO matrix facts drifted")
	}
	if ioMuxFirstOffset != 0x04 || ioMuxStride != 4 {
		t.Fatal("IO_MUX addressing drifted")
	}
	if rmtSigIn0 != 51 || rmtSigOut0 != 51 {
		t.Fatal("RMT signal indices drifted")
	}
	if rmtPinCount != 22 || rmtPinGapMask != 0 {
		t.Fatal("pin range drifted")
	}
	if rmtTxChannelCount != 2 || rmtRxChannelCount != 2 {
		t.Fatal("channel counts drifted")
	}
	if rmtRxIdleThres != 1000 {
		t.Fatal("idle threshold drifted")
	}
}

func TestRXMemoryWindow(t *testing.T) {
	if got, want := bmRmtRxMemBase(int32(RX0)), rmtMemBase+2*MaxSymbols*4; got != want {
		t.Fatalf("RX0 memory base = %#x, want %#x (hardware channel 2)", got, want)
	}
	if got, want := bmRmtRxMemBase(int32(RX1)), rmtMemBase+3*MaxSymbols*4; got != want {
		t.Fatalf("RX1 memory base = %#x, want %#x (hardware channel 3)", got, want)
	}
}
