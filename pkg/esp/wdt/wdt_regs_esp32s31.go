//go:build llgo && baremetal && esp32s31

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

func hwInitClock() {
	v := mmio.Read32(hpClkrstTimerGrp0Ctrl0)
	v &^= wdtSrcSelMask // select 40 MHz XTAL (src=0)
	v |= wdtClkEnBit
	mmio.Write32(hpClkrstTimerGrp0Ctrl0, v)
}
