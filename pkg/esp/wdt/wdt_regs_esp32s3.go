//go:build llgo && baremetal && esp32s3

package wdt

// S3 TIMG0 MWDT0 facts from the ESP-IDF SOC headers
// (components/soc/esp32s3/register/soc/):
//
//	reg_base.h:34                  DR_REG_TIMERGROUP0_BASE = 0x6001F000
//	timer_group_reg.h:318,...      TIMG_WDTCONFIG0/1/2 0x48/0x4c/0x50,
//	                               WDTFEED 0x60, WDTWPROTECT 0x64
//	clk_tree_defs.h:454            MWDT_CLK_SRC_DEFAULT = APB 80 MHz
//	esp_hal_wdt/esp32s3/include/hal/mwdt_ll.h:20
//	                               MWDT_LL_DEFAULT_CLK_PRESCALER = 40000
//
// The S3 TIMG WDT is clocked from APB (80 MHz), not a selectable XTAL
// source: config0 has no USE_XTAL/conf-update bits, and the timer group's
// APB clock gate is already on at reset (system_reg.h:214
// SYSTEM_TIMERGROUP_CLK_EN defaults to 1), so hwInitClock has nothing to
// switch. 80 MHz / 40000 = 2 kHz, the same 0.5 ms tick the other chips get
// from 40 MHz / 20000.
const (
	timg0Base       uintptr = 0x6001F000
	wdtClockFlags   uint32  = 0
	wdtPrescaleChip uint32  = 40_000
)

func hwInitClock() {}
