//go:build esp32s31

// Host checks for the S31 RMT register table.
package rmt

import "testing"

func TestRegisters(t *testing.T) {
	if rmtBase != 0x20355000 || rmtMemBase != 0x20355800 {
		t.Fatal("RMT bases drifted")
	}
	if rmtRegTxConf0Base != 0x20 || rmtRegRxConf0Base != 0x30 ||
		rmtRxConfStride != 8 || rmtRegChStatus != 0x50 ||
		rmtRegIntRaw != 0x70 || rmtRegIntClr != 0x7C ||
		rmtRegSysConf != 0xC0 || rmtRegRefCntRst != 0xC8 {
		t.Fatal("RMT register offsets drifted")
	}
	if hpClkrstRmtCtrl != 0xBC || hpRmtMemLpCtrl != 0x204 {
		t.Fatal("RMT clock/memory offsets drifted")
	}
	if rmtSigOut0 != 246 || rmtSigIn0 != 246 || gpioFuncOutSelOff != 0xAF4 || gpioFuncInSelOff != 0x2F4 {
		t.Fatal("RMT signal/GPIO matrix facts drifted")
	}
	if rmtIntTxEndBase != 0 || rmtIntRxEndBase != 16 {
		t.Fatal("RMT interrupt bit bases drifted")
	}
	if rmtTxDivSh != 8 || rmtTxMemSizeSh != 16 || rmtTxConfUpdate != 1<<24 {
		t.Fatal("RMT TX field positions drifted")
	}
}
