//go:build esp32s3

// Host checks for the S3 RMT register table.
package rmt

import "testing"

func TestRegisters(t *testing.T) {
	if rmtBase != 0x60016000 || rmtMemBase != 0x60016800 {
		t.Fatal("RMT bases drifted")
	}
	if rmtRegTxConf0Base != 0x20 || rmtRegRxConf0Base != 0x30 || rmtRxConfStride != 0x08 ||
		rmtRegChStatus != 0x50 || rmtRegIntRaw != 0x70 || rmtRegIntClr != 0x7C ||
		rmtRegSysConf != 0xC0 || rmtRegRefCntRst != 0xC8 {
		t.Fatal("RMT register offsets drifted")
	}
	if rmtTxStart != 1<<0 || rmtTxConfUpdate != 1<<24 || rmtTxDivSh != 8 || rmtTxMemSizeSh != 16 {
		t.Fatal("TX CONF0 field positions drifted")
	}
	if rmtRxIdleSh != 8 || rmtRxMemSizeSh != 24 || rmtRxEn != 1<<0 || rmtRxMemOwnerHw != 1<<3 || rmtRxConfUpdate != 1<<15 {
		t.Fatal("RX CONF field positions drifted")
	}
	if rmtIntTxEndBase != 0 || rmtIntRxEndBase != 16 {
		t.Fatal("interrupt bit bases drifted")
	}
	if rmtSysApbFifoMask != 1<<0 || rmtSysSclkSelSh != 24 || rmtSysSclkSelXtal != 3 ||
		rmtSysSclkActive != 1<<26 || rmtSysClkEn != 1<<31 {
		t.Fatal("SYS_CONF facts drifted")
	}
	if sysPeripClkEn0 != 0x18 || sysPeripRstEn0 != 0x20 || sysRmtClkEn != 1<<9 || sysRmtRst != 1<<9 {
		t.Fatal("SYSTEM clock/reset bits drifted")
	}
	if gpioFuncOutSelOff != 0x554 || gpioFuncInSelOff != 0x154 || gpioFuncInSelMsk != 0x3F ||
		gpioFuncInInv != 1<<6 || gpioFuncInMatrixSel != 1<<7 ||
		gpioConstHigh != 0x38 || gpioConstLow != 0x3C {
		t.Fatal("GPIO matrix facts drifted")
	}
	if ioMuxFirstOffset != 0x04 || ioMuxStride != 4 {
		t.Fatal("IO_MUX addressing drifted")
	}
	if rmtSigIn0 != 81 || rmtSigOut0 != 81 {
		t.Fatal("RMT signal indices drifted")
	}
	if rmtPinCount != 49 || rmtPinGapMask != uint64(1)<<22|uint64(1)<<23|uint64(1)<<24|uint64(1)<<25 {
		t.Fatal("pin range drifted")
	}
	if rmtRxIdleThres != 1000 {
		t.Fatal("idle threshold drifted")
	}
}

func TestRXMemoryWindow(t *testing.T) {
	if got, want := bmRmtRxMemBase(int32(RX0)), rmtMemBase+4*MaxSymbols*4; got != want {
		t.Fatalf("RX0 memory base = %#x, want %#x (hardware channel 4)", got, want)
	}
	if got, want := bmRmtRxMemBase(int32(RX3)), rmtMemBase+7*MaxSymbols*4; got != want {
		t.Fatalf("RX3 memory base = %#x, want %#x (hardware channel 7)", got, want)
	}
}
