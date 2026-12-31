//go:build esp32s3

// Register facts the baremetal UART backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:6,22,48     DR_REG_UART_BASE 0x60000000, UART1 0x60010000, UART2 0x6002E000
//	register/soc/uart_reg.h             the UARTn register block (offsets below)
//	register/soc/reg_base.h:59          DR_REG_SYSTEM_BASE = 0x600c0000
//	register/soc/system_reg.h:105,...   SYSTEM_PERIP_CLK_EN0 0x18, CLK_EN1 0x1C,
//	                                    RST_EN0 0x20, RST_EN1 0x24
//	include/soc/clk_tree_defs.h:271     UART_SCLK_DEFAULT = APB (80 MHz)
//	include/soc/gpio_sig_map.h:30-43    UART0 12, UART1 15, UART2 18
//	register/soc/gpio_reg.h:2669,7789   FUNC0_IN_SEL_CFG 0x154, FUNC0_OUT_SEL_CFG 0x554
//	register/soc/io_mux_reg.h:42-65     FUN_PD b7, FUN_PU b8, FUN_IE b9, MCU_SEL [14:12]
package uart

const (
	// Port bases (reg_base.h:6,22,48). UART0 stays the console; the
	// application ports are UART1 and UART2 (SOC_UART_NUM = 3, soc_caps.h:326).
	uartPortBase1 uintptr = 0x60010000
	uartPortBase2 uintptr = 0x6002E000

	// Register offsets within one UART block (uart_reg.h).
	uartRegFifo      uintptr = 0x00 // uart_reg.h:16   UART_FIFO_REG
	uartRegIntRaw    uintptr = 0x04 // uart_reg.h:28   UART_INT_RAW_REG
	uartRegIntClr    uintptr = 0x10 // uart_reg.h:488  UART_INT_CLR_REG
	uartRegClkdiv    uintptr = 0x14 // uart_reg.h:633  UART_CLKDIV_REG
	uartRegRxFilt    uintptr = 0x18 // uart_reg.h:652  UART_RX_FILT_REG
	uartRegStatus    uintptr = 0x1C // uart_reg.h:671  UART_STATUS_REG
	uartRegConf0     uintptr = 0x20 // uart_reg.h:732  UART_CONF0_REG
	uartRegConf1     uintptr = 0x24 // uart_reg.h:932  UART_CONF1_REG
	uartRegIdleConf  uintptr = 0x48 // uart_reg.h:1134 UART_IDLE_CONF_REG
	uartRegRs485     uintptr = 0x4C // uart_reg.h:1154 UART_RS485_CONF_REG
	uartRegMemConf   uintptr = 0x60 // uart_reg.h:1267 UART_MEM_CONF_REG
	uartRegFsmStatus uintptr = 0x6C // uart_reg.h:1361 UART_FSM_STATUS_REG
	uartRegClkConf   uintptr = 0x78 // uart_reg.h:1406 UART_CLK_CONF_REG

	// Flow control lives in CONF1 on this chip: UART_RX_FLOW_EN. The
	// shared backend clears uartRxFlowEnBit at uartRegFlow.
	uartRegFlow       = uartRegConf1
	uartRxFlowEnBit   = 1 << 22 // uart_reg.h:966 UART_RX_FLOW_EN
	uartConf1RxToutEn = 1 << 23 // uart_reg.h:973 UART_RX_TOUT_EN

	// CLKDIV_SYNC fields (uart_reg.h:633-648): clkdiv [11:0], clkdiv_frag
	// [23:20]. Written as one 32-bit image (clkdiv | frag<<20).
	uartClkdivFragShift = 20

	// STATUS fields (uart_reg.h:671-706): rxfifo_cnt [9:0],
	// txfifo_cnt [25:16]. The 128-byte FIFO fits the low 8 bits either way.
	uartStatusRxCntShift = 0
	uartStatusTxCntShift = 16

	// FSM_STATUS fields (uart_reg.h:1361-1377): st_utx_out [7:4].
	uartFsmUtxOutShift = 4

	// CONF0 fields (uart_reg.h:732-860): parity b0, parity_en b1,
	// bit_num [3:2], stop_bit_num [5:4], loopback b14, rxfifo_rst b17,
	// txfifo_rst b18.
	uartConf0Parity    uint32 = 1 << 0
	uartConf0ParityEn  uint32 = 1 << 1
	uartConf0BitNumMsk uint32 = 0x3 << 2 // bit_num: 0=5 .. 3=8 bits
	uartConf0StopMsk   uint32 = 0x3 << 4 // stop_bit_num: 1=1, 2=1.5, 3=2
	uartConf0Loopback  uint32 = 1 << 14
	uartConf0RxFifoRst uint32 = 1 << 17
	uartConf0TxFifoRst uint32 = 1 << 18

	// INT_RAW / INT_CLR bits (uart_reg.h:29-145) - same positions on both.
	uartIntRxFifoFull  uint32 = 1 << 0
	uartIntTxFifoEmpty uint32 = 1 << 1
	uartIntParityErr   uint32 = 1 << 2
	uartIntFrmErr      uint32 = 1 << 3
	uartIntRxFifoOvf   uint32 = 1 << 4
	uartIntBrkDet      uint32 = 1 << 7
	uartIntRxFifoTout  uint32 = 1 << 8
	uartIntTxDone      uint32 = 1 << 14

	// MEM_CONF fields (uart_reg.h:1267-1330): rx_tout_thrhd [26:17] bit
	// times, mem_force_pd b27, mem_force_pu b28.
	uartMemConfRxToutShift        = 17
	uartMemConfRxToutMsk          = 0x3FF << 17
	uartMemForcePD         uint32 = 1 << 27
	uartMemForcePU         uint32 = 1 << 28

	// CLK_CONF fields (uart_reg.h:1406-1470): sclk_div_num [19:12],
	// sclk_sel [21:20] (1 = APB), sclk_en b22, rst_core b23.
	uartClkConfSclkDivNumShift = 12
	uartClkConfSclkDivNumMsk   = 0xFF << 12
	uartClkConfSclkSelShift    = 20
	uartClkConfSclkSelMsk      = 0x3 << 20
	uartClkConfSclkSelAPB      = 1 << 20 // UART_SCLK_APB (uart_ll_set_sclk)
	uartClkConfRstCore         = 1 << 23 // UART_RST_CORE

	// SYSTEM block (reg_base.h:59; system_reg.h:105,299,367,561):
	// UART1 bus clock/reset are bit 5 of CLK_EN0/RST_EN0, UART2 are bit 9
	// of CLK_EN1/RST_EN1 (uart_ll_enable_bus_clock / reset_register).
	systemBaseU        uintptr = 0x600C0000
	systemPeripClkEn0U         = 0x18
	systemPeripClkEn1U         = 0x1C
	systemPeripRstEn0U         = 0x20
	systemPeripRstEn1U         = 0x24
	systemUart1Bit     uint32  = 1 << 5
	systemUart2Bit     uint32  = 1 << 9

	// GPIO block routing, shared constants with the gpio and i2c backends
	// (reg_base.h:9,18; gpio_reg.h:61,7789,2669; io_mux_reg.h:42-65).
	uartGpioBase      uintptr = 0x60004000
	uartIoMuxBase     uintptr = 0x60009000
	uartIoMuxFirstOff uintptr = 0x04
	uartGpioEnW1TS    uintptr = 0x24  // GPIO_ENABLE_W1TS_REG (gpio_reg.h:117)
	uartGpioEnW1TS1   uintptr = 0x30  // GPIO_ENABLE1_W1TS_REG (gpio_reg.h:141)
	uartGpioOutSel    uintptr = 0x554 // GPIO_FUNC0_OUT_SEL_CFG_REG (gpio_reg.h:7789)
	uartGpioInSel     uintptr = 0x154 // GPIO_FUNC0_IN_SEL_CFG_REG (gpio_reg.h:2669)
	uartOutSelMask    uint32  = 0x1FF // OUT_SEL [8:0]
	uartInSelMask     uint32  = 0x3F  // FUNC_IN_SEL [5:0]
	uartSigInSelB     uint32  = 1 << 7
	uartIoMuxFunPD    uint32  = 1 << 7
	uartIoMuxFunPU    uint32  = 1 << 8
	uartIoMuxFunIE    uint32  = 1 << 9
	uartIoMuxMcuSel   uint32  = 0x7 << 12
	uartIoMuxFuncGPIO uint32  = 1 // PIN_FUNC_GPIO (io_mux_reg.h:140)

	// UART source clock and divider limits: APB 80 MHz, clkdiv 12-bit.
	uartSourceHz    = 80_000_000
	uartClkdivMax   = 0xFFF
	uartFifoLen     = 128
	uartCyclesPerMs = 40_000 // CCOUNT ticks at the 40 MHz XTAL boot clock

)

// uartSigs holds the per-port GPIO-matrix signal index (gpio_sig_map.h:30-43;
// RXD_PAD_IN and TXD_PAD_OUT share one index per port), indexed by raw port
// number: UART0 12, UART1 15, UART2 18.
var uartSigs = [5]uint32{12, 15, 18, 0, 0}

// esp_err codes the backend reports (the values the IDF glue reports for
// the same conditions).
const (
	espErrInvalidArgU  = 0x102 // ESP_ERR_INVALID_ARG
	espErrInvalidState = 0x103 // ESP_ERR_INVALID_STATE
	espErrFailU        = 0x5   // ESP_FAIL
	espErrTimeoutU     = 0x107 // ESP_ERR_TIMEOUT
)

// portBase returns the register window base of an application port (idx is
// 0 for UART1, 1 for UART2 after the caller's range checks).
func portBase(idx int32) uintptr {
	if idx == 1 {
		return uartPortBase2
	}
	return uartPortBase1
}

// portOK maps the public Port to this backend's table index; UART0 is the
// console and refused, UART3+ does not exist on the S3.
func portOK(p Port) (int32, int32) {
	switch {
	case p == UART0:
		return 0, errConsoleReserved
	case p != UART1 && p != UART2:
		return 0, espErrInvalidArgU
	}
	return int32(p) - 1, 0
}

// uartPinOK reports whether pin can carry a UART signal on this chip: pads
// 0..48 minus the four holes at 22..25 (soc_caps.h:186,193).
func uartPinOK(pin int32) bool {
	if pin < 0 || pin >= 49 {
		return false
	}
	switch pin {
	case 22, 23, 24, 25:
		return false
	}
	return true
}

// uartReg is the register window the UART clock helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type uartReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// uartUpdate is a no-op on the S3: its UART registers have no synchronous
// shadow and no REG_UPDATE handshake.
func uartUpdate(reg uartReg, base uintptr) { _, _ = reg, base }

// uartPortClockInit enables the port's APB bus clock, pulses its reset with
// the S3 rst_core workaround (uart_ll_reset_register), forces the UART
// memory on and programs APB as the source clock with the baud pre-divider.
func uartPortClockInit(reg uartReg, idx int32, base uintptr, baud uint32) (uint32, bool) {
	sclkDiv, ok := uartSclkDiv(baud)
	if !ok {
		return 0, false
	}
	clkReg, rstReg, bit := uintptr(systemBaseU+systemPeripClkEn0U), uintptr(systemBaseU+systemPeripRstEn0U), systemUart1Bit
	if idx == 1 {
		clkReg, rstReg, bit = systemBaseU+systemPeripClkEn1U, systemBaseU+systemPeripRstEn1U, systemUart2Bit
	}
	reg.set(clkReg, bit)
	reg.clear(rstReg, bit)
	reg.set(base+uartRegClkConf, uartClkConfRstCore)
	reg.set(rstReg, bit)
	reg.clear(rstReg, bit)
	reg.clear(base+uartRegClkConf, uartClkConfRstCore)

	// uart_ll_mem_force_power_on: the UART memory is PMU-controlled by
	// default and has to be forced on in a baremetal build with no PMU init.
	reg.clear(base+uartRegMemConf, uartMemForcePD)
	reg.set(base+uartRegMemConf, uartMemForcePU)

	// Source clock APB (80 MHz) and the SCLK pre-divider.
	v := reg.read(base + uartRegClkConf)
	v &^= uartClkConfSclkSelMsk | uartClkConfSclkDivNumMsk
	v |= uartClkConfSclkSelAPB | ((sclkDiv - 1) << uartClkConfSclkDivNumShift)
	reg.write(base+uartRegClkConf, v)
	return sclkDiv, true
}

// uartPortClockSetBaud updates the SCLK pre-divider for a new baud.
func uartPortClockSetBaud(reg uartReg, idx int32, base uintptr, baud uint32) (uint32, bool) {
	_ = idx
	sclkDiv, ok := uartSclkDiv(baud)
	if !ok {
		return 0, false
	}
	v := reg.read(base + uartRegClkConf)
	v &^= uartClkConfSclkDivNumMsk
	v |= (sclkDiv - 1) << uartClkConfSclkDivNumShift
	reg.write(base+uartRegClkConf, v)
	return sclkDiv, true
}

// uartPortClockDeinit resets the port's registers with the same rst_core
// sequence the init uses.
func uartPortClockDeinit(reg uartReg, idx int32, base uintptr) {
	rstReg, bit := uintptr(systemBaseU+systemPeripRstEn0U), systemUart1Bit
	if idx == 1 {
		rstReg, bit = systemBaseU+systemPeripRstEn1U, systemUart2Bit
	}
	reg.clear(rstReg, bit)
	reg.set(base+uartRegClkConf, uartClkConfRstCore)
	reg.set(rstReg, bit)
	reg.clear(rstReg, bit)
	reg.clear(base+uartRegClkConf, uartClkConfRstCore)
}

// uartSetRxTimeoutHw arms the RX idle timeout at 100 bit times (10 symbol
// times of an 8N1 frame): threshold in MEM_CONF.rx_tout_thrhd and enable in
// CONF1.rx_tout_en, the S3 uart_ll_set_rx_tout shape.
func uartSetRxTimeoutHw(reg uartReg, base uintptr) {
	reg.clear(base+uartRegMemConf, uartMemConfRxToutMsk)
	reg.set(base+uartRegMemConf, 100<<uartMemConfRxToutShift)
	reg.set(base+uartRegConf1, uartConf1RxToutEn)
}
