//go:build esp32s3

// Register facts the baremetal ULP-RISC-V backend needs for the ESP32-S3.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers with the
// path and line it comes from.
//
//	soc/esp32s3/include/soc/soc.h:170-171        RTC slow memory 0x50000000..0x50002000 (8 KiB)
//	soc/esp32s3/register/soc/reg_base.h:14       DR_REG_RTCCNTL_BASE 0x60008000
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:963  RTC_CNTL_INT_CLR_REG +0x4C
//	    b5 ULP_CP_INT_CLR, b13 COCPU_INT_CLR, b17 COCPU_TRAP_INT_CLR
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:2675 RTC_CNTL_ULP_CP_TIMER_REG +0xFC
//	    b29 GPIO_WAKEUP_ENA, b31 SLP_TIMER_EN
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:2701 RTC_CNTL_ULP_CP_CTRL_REG +0x100
//	    b30 FORCE_START_TOP
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:2745 RTC_CNTL_COCPU_CTRL_REG +0x104
//	    b0 CLK_FO, b13 SHUT, b22 SHUT_RESET_EN, b23 SEL, b24 DONE_FORCE,
//	    b25 DONE, b27 CLKGATE_EN
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:3225 RTC_CNTL_ULP_CP_TIMER_1_REG +0x134
//	    SLP_CYCLE [31:8]
//	components/ulp/ulp_riscv/ulp_riscv.c        the S3 control sequence this backend follows
//	components/ulp/ulp_riscv/ulp_core/include/ulp_riscv_register_ops.h
//	    RISCV_REG_CONV: the ULP core sees RTC_CNTL at 0x8000 (its RAM at 0x0)
package lpcore

// Register block bases and the RTC slow memory window.
const (
	lpRamBase   uintptr = 0x50000000 // SOC_RTC_DATA_LOW
	rtcCntlBase uintptr = 0x60008000 // DR_REG_RTCCNTL_BASE

	lpRamSize uint32 = 0x2000 // SOC_RTC_DATA_HIGH - SOC_RTC_DATA_LOW
)

// RTC_CNTL register offsets.
const (
	rtcCntlIntClrOff      uintptr = 0x4C  // RTC_CNTL_INT_CLR_REG
	rtcCntlUlpCpTimerOff  uintptr = 0xFC  // RTC_CNTL_ULP_CP_TIMER_REG
	rtcCntlUlpCpCtrlOff   uintptr = 0x100 // RTC_CNTL_ULP_CP_CTRL_REG
	rtcCntlCoCpuCtrlOff   uintptr = 0x104 // RTC_CNTL_COCPU_CTRL_REG
	rtcCntlUlpCpTimer1Off uintptr = 0x134 // RTC_CNTL_ULP_CP_TIMER_1_REG
)

// RTC_CNTL_COCPU_CTRL_REG fields.
const (
	rtcCoCpuClkFO       uint32 = 1 << 0  // COCPU_CLK_FO
	rtcCoCpuShut        uint32 = 1 << 13 // COCPU_SHUT
	rtcCoCpuShutResetEn uint32 = 1 << 22 // COCPU_SHUT_RESET_EN
	rtcCoCpuSel         uint32 = 1 << 23 // COCPU_SEL (1 = FSM, 0 = RISC-V)
	rtcCoCpuDoneForce   uint32 = 1 << 24 // COCPU_DONE_FORCE
	rtcCoCpuDone        uint32 = 1 << 25 // COCPU_DONE
	rtcCoCpuClkgateEn   uint32 = 1 << 27 // COCPU_CLKGATE_EN
)

// RTC_CNTL_ULP_CP_TIMER_REG and RTC_CNTL_ULP_CP_CTRL_REG fields.
const (
	rtcUlpCpGpioWakeupEna uint32 = 1 << 29 // ULP_CP_GPIO_WAKEUP_ENA
	rtcUlpCpSlpTimerEn    uint32 = 1 << 31 // ULP_CP_SLP_TIMER_EN
	rtcUlpCpForceStartTop uint32 = 1 << 30 // ULP_CP_FORCE_START_TOP
)

// RTC_CNTL_INT_CLR_REG bits.
const (
	rtcUlpCpIntClr     uint32 = 1 << 5  // ULP_CP_INT_CLR
	rtcCoCpuIntClr     uint32 = 1 << 13 // COCPU_INT_CLR
	rtcCoCpuTrapIntClr uint32 = 1 << 17 // COCPU_TRAP_INT_CLR
)

// RTC_CNTL_ULP_CP_TIMER_1_REG field: SLP_CYCLE [31:8].
const (
	rtcUlpCpSlpCycleSh  uint32 = 8
	rtcUlpCpSlpCycleMsk uint32 = 0xFFFFFF << rtcUlpCpSlpCycleSh
)
