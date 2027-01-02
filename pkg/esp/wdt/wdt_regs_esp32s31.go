//go:build esp32s31

package wdt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	timg0Base       uintptr = 0x20580000
	wdtClockFlags   uint32  = 0
	wdtPrescaleChip uint32  = wdtPrescale40MHz

	// HP_SYS_CLKRST_TIMERGRP0_CTRL0_REG (DR_REG_HP_SYS_CLKRST_BASE + 0x114):
	//   [10:9] TIMERGRP0_WDT_SRC_SEL (0 = XTAL 40 MHz)
	//   [11]   TIMERGRP0_WDT_CLK_EN
	hpClkrstTimerGrp0Ctrl0 uintptr = 0x20587114
	wdtSrcSelMask          uint32  = 3 << 9
	wdtClkEnBit            uint32  = 1 << 11
)

// encodeTimerGrpCtrl applies the TIMERGRP0_CTRL0 WDT clock selection to a
// control word: clear the WDT source select (0 = 40 MHz XTAL) and set the WDT
// clock enable. It is the read-modify-write body, kept separate so the bit
// arithmetic can be pinned on a host build.
func encodeTimerGrpCtrl(v uint32) uint32 {
	v &^= wdtSrcSelMask
	v |= wdtClkEnBit
	return v
}

func hwInitClock() {
	mmio.Write32(hpClkrstTimerGrp0Ctrl0, encodeTimerGrpCtrl(mmio.Read32(hpClkrstTimerGrp0Ctrl0)))
}
