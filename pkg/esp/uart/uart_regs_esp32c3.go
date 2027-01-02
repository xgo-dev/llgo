//go:build esp32c3

// Register facts the baremetal UART backend needs for the ESP32-C3. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/soc/esp32c3/), with the line it comes from.
//
//	register/soc/reg_base.h:20,29      DR_REG_UART_BASE 0x60000000, UART1 0x60010000
//	include/soc/soc_caps.h:348         SOC_UART_NUM = 2 (UART0 console, UART1 app)
//	register/soc/uart_reg.h            the UARTn register block (offsets below)
//	register/soc/reg_base.h:6          DR_REG_SYSTEM_BASE = 0x600c0000
//	register/soc/system_reg.h:76,320   SYSTEM_PERIP_CLK_EN0 0x10, RST_EN0 0x18
//	register/soc/system_reg.h:235,247  UART1 CLK_EN bit 5, UART0 CLK_EN bit 2
//	register/soc/system_reg.h:479,491  UART1 RST bit 5, UART0 RST bit 2
//	include/soc/gpio_sig_map.h:19,24   U0 6, U1 9 (RXD_IN / TXD_OUT share an index)
//	register/soc/gpio_reg.h:3882,1322  FUNC0_OUT_SEL_CFG 0x554, FUNC0_IN_SEL_CFG 0x154
//	register/soc/io_mux_reg.h:43-65    FUN_PD b7, FUN_PU b8, FUN_IE b9, MCU_SEL [14:12]
package uart

const (
	// Port bases (reg_base.h:20,29). UART0 stays the console; the only
	// application port is UART1 (SOC_UART_NUM = 2, soc_caps.h:348).
	uartPortBase1 uintptr = 0x60010000

	// Register offsets within one UART block (uart_reg.h).
	uartRegFifo      uintptr = 0x00 // uart_reg.h:14   UART_FIFO_REG
	uartRegIntRaw    uintptr = 0x04 // uart_reg.h:22   UART_INT_RAW_REG
	uartRegIntClr    uintptr = 0x10 // uart_reg.h:421  UART_INT_CLR_REG
	uartRegClkdiv    uintptr = 0x14 // uart_reg.h:543  UART_CLKDIV_REG
	uartRegRxFilt    uintptr = 0x18 // uart_reg.h:557  UART_RX_FILT_REG
	uartRegStatus    uintptr = 0x1C // uart_reg.h:571  UART_STATUS_REG
	uartRegConf0     uintptr = 0x20 // uart_reg.h:621  UART_CONF0_REG
	uartRegConf1     uintptr = 0x24 // uart_reg.h:791  UART_CONF1_REG
	uartRegIdleConf  uintptr = 0x48 // uart_reg.h:945  UART_IDLE_CONF_REG
	uartRegRs485     uintptr = 0x4C // uart_reg.h:960  UART_RS485_CONF_REG
	uartRegMemConf   uintptr = 0x60 // uart_reg.h:1046 UART_MEM_CONF_REG
	uartRegFsmStatus uintptr = 0x6C // uart_reg.h:1120 UART_FSM_STATUS_REG
	uartRegClkConf   uintptr = 0x78 // uart_reg.h:1152 UART_CLK_CONF_REG

	// Flow control lives in CONF1: RX_FLOW_EN is bit 20 and RX_TOUT_EN bit 21
	// on the C3 (uart_reg.h:792,798). The shared backend clears
	// uartRxFlowEnBit at uartRegFlow.
	uartRegFlow       = uartRegConf1
	uartRxFlowEnBit   = 1 << 20 // uart_reg.h:798 UART_RX_FLOW_EN
	uartConf1RxToutEn = 1 << 21 // uart_reg.h:792 UART_RX_TOUT_EN

	// CLKDIV_SYNC fields (uart_reg.h:543-555): clkdiv [11:0], clkdiv_frag
	// [23:20]. Written as one 32-bit image (clkdiv | frag<<20).
	uartClkdivFragShift = 20

	// STATUS fields (uart_reg.h:571-620): rxfifo_cnt [9:0], txfifo_cnt
	// [25:16]. The 128-byte FIFO fits the low 8 bits either way.
	uartStatusRxCntShift = 0
	uartStatusTxCntShift = 16

	// FSM_STATUS fields (uart_reg.h:1120): st_utx_out [7:4].
	uartFsmUtxOutShift = 4

	// CONF0 fields (uart_reg.h:621-790): parity b0, parity_en b1, bit_num
	// [3:2], stop_bit_num [5:4], loopback b14, rxfifo_rst b17, txfifo_rst b18.
	uartConf0Parity    uint32 = 1 << 0
	uartConf0ParityEn  uint32 = 1 << 1
	uartConf0BitNumMsk uint32 = 0x3 << 2 // bit_num: 0=5 .. 3=8 bits
	uartConf0StopMsk   uint32 = 0x3 << 4 // stop_bit_num: 1=1, 2=1.5, 3=2
	uartConf0Loopback  uint32 = 1 << 14
	uartConf0RxFifoRst uint32 = 1 << 17
	uartConf0TxFifoRst uint32 = 1 << 18

	// INT_RAW / INT_CLR bits (uart_reg.h:22-160).
	uartIntRxFifoFull  uint32 = 1 << 0
	uartIntTxFifoEmpty uint32 = 1 << 1
	uartIntParityErr   uint32 = 1 << 2
	uartIntFrmErr      uint32 = 1 << 3
	uartIntRxFifoOvf   uint32 = 1 << 4
	uartIntBrkDet      uint32 = 1 << 7
	uartIntRxFifoTout  uint32 = 1 << 8
	uartIntTxDone      uint32 = 1 << 14

	// MEM_CONF fields (uart_reg.h:1046-1070): rx_tout_thrhd [25:16] bit
	// times, mem_force_pd b26, mem_force_pu b27.
	uartMemConfRxToutShift        = 16
	uartMemConfRxToutMsk          = 0x3FF << 16
	uartMemForcePD         uint32 = 1 << 26
	uartMemForcePU         uint32 = 1 << 27

	// CLK_CONF fields (uart_reg.h:1152-1215): sclk_div_num [19:12],
	// sclk_sel [21:20] (1 = APB), sclk_en b22, rst_core b23.
	uartClkConfSclkDivNumShift = 12
	uartClkConfSclkDivNumMsk   = 0xFF << 12
	uartClkConfSclkSelShift    = 20
	uartClkConfSclkSelMsk      = 0x3 << 20
	uartClkConfSclkSelAPB      = 1 << 20 // UART_SCLK_APB (uart_ll_set_sclk)
	uartClkConfRstCore         = 1 << 23 // UART_RST_CORE

	// SYSTEM block (reg_base.h:6; system_reg.h:76,320,235,479): UART1 bus
	// clock/reset are bit 5 of CLK_EN0/RST_EN0 (uart_ll_enable_bus_clock /
	// uart_ll_reset_register). The C3 has a single UART clock/reset pair of
	// registers; there is no CLK_EN1.
	systemBaseU        uintptr = 0x600C0000
	systemPeripClkEn0U         = 0x10
	systemPeripRstEn0U         = 0x18
	systemUart1Bit     uint32  = 1 << 5

	// GPIO block routing, shared constants with the gpio and i2c backends
	// (reg_base.h:23,27; gpio_reg.h:90,3882,1322; io_mux_reg.h:43-66).
	uartGpioBase      uintptr = 0x60004000
	uartIoMuxBase     uintptr = 0x60009000
	uartIoMuxFirstOff uintptr = 0x04
	uartGpioEnW1TS    uintptr = 0x24   // GPIO_ENABLE_W1TS_REG (gpio_reg.h:90)
	uartGpioEnW1TS1   uintptr = 0      // no GPIO_ENABLE1 on the C3 (22 pins)
	uartGpioOutSel    uintptr = 0x554  // GPIO_FUNC0_OUT_SEL_CFG_REG (gpio_reg.h:3882)
	uartGpioInSel     uintptr = 0x154  // GPIO_FUNC0_IN_SEL_CFG_REG (gpio_reg.h:1322)
	uartOutSelMask    uint32  = 0xFF   // OUT_SEL [7:0] (gpio_reg.h:3901)
	uartInSelMask     uint32  = 0x1F   // FUNC_IN_SEL [4:0] (gpio_reg.h:1335)
	uartSigInSelB     uint32  = 1 << 6 // GPIO_SIGn_IN_SEL (gpio_reg.h:1323)
	uartIoMuxFunPD    uint32  = 1 << 7
	uartIoMuxFunPU    uint32  = 1 << 8
	uartIoMuxFunIE    uint32  = 1 << 9
	uartIoMuxMcuSel   uint32  = 0x7 << 12
	uartIoMuxFuncGPIO uint32  = 1 // PIN_FUNC_GPIO (io_mux_reg.h:120)

	// UART source clock and divider limits: APB 80 MHz, clkdiv 12-bit.
	// uartCyclesPerMs is the nominal C3 XIP tick rate: SYSTIMER runs at
	// 16 MHz (XTAL 40 MHz divided by 2.5). The backend reads
	// mmio.TicksPerUs() so the SRAM target's 160 MHz cycle CSR also uses
	// the right scale.
	uartSourceHz    = 80_000_000
	uartClkdivMax   = 0xFFF
	uartFifoLen     = 128
	uartCyclesPerMs = 16_000
)

// uartSigs holds the per-port GPIO-matrix signal index (gpio_sig_map.h:19,24;
// RXD_IN and TXD_OUT share one index per port), indexed by raw port number:
// UART0 6, UART1 9.
var uartSigs = [5]uint32{6, 9, 0, 0, 0}

// esp_err codes the backend reports (the values the IDF glue reports for the
// same conditions).
const (
	espErrInvalidArgU  = 0x102 // ESP_ERR_INVALID_ARG
	espErrInvalidState = 0x103 // ESP_ERR_INVALID_STATE
	espErrFailU        = 0x5   // ESP_FAIL
	espErrTimeoutU     = 0x107 // ESP_ERR_TIMEOUT
)

// portBase returns the register window base of an application port; the C3
// has only UART1, so every valid idx maps to the same window.
func portBase(idx int32) uintptr {
	_ = idx
	return uartPortBase1
}

// portOK maps the public Port to this backend's table index; UART0 is the
// console and refused, anything above UART1 does not exist on the C3
// (SOC_UART_NUM = 2).
func portOK(p Port) (int32, int32) {
	switch {
	case p == UART0:
		return 0, errConsoleReserved
	case p != UART1:
		return 0, espErrInvalidArgU
	}
	return 0, 0
}

// uartPinOK reports whether pin can carry a UART signal on this chip: pads
// 0..21 (SOC_GPIO_PIN_COUNT = 22, soc_caps.h:168; all 22 are usable GPIOs).
func uartPinOK(pin int32) bool {
	return pin >= 0 && pin < 22
}

// uartReg is the register window the UART clock helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type uartReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// uartUpdate is a no-op on the C3: its UART registers have no synchronous
// shadow and no REG_UPDATE handshake.
func uartUpdate(reg uartReg, base uintptr) { _, _ = reg, base }

// uartPortClockInit enables the port's APB bus clock, pulses its reset with
// the C3 rst_core workaround (uart_ll_reset_register: enable core reset
// before the module clock to keep the UART from emitting garbage), forces the
// UART memory on and programs APB as the source clock with the baud
// pre-divider.
func uartPortClockInit(reg uartReg, idx int32, base uintptr, baud uint32) (uint32, bool) {
	_ = idx
	sclkDiv, ok := uartSclkDiv(baud)
	if !ok {
		return 0, false
	}
	reg.set(systemBaseU+systemPeripClkEn0U, systemUart1Bit)
	reg.clear(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
	reg.set(base+uartRegClkConf, uartClkConfRstCore)
	reg.set(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
	reg.clear(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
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
	_ = idx
	reg.clear(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
	reg.set(base+uartRegClkConf, uartClkConfRstCore)
	reg.set(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
	reg.clear(systemBaseU+systemPeripRstEn0U, systemUart1Bit)
	reg.clear(base+uartRegClkConf, uartClkConfRstCore)
}

// uartSetRxTimeoutHw arms the RX idle timeout at 100 bit times (10 symbol
// times of an 8N1 frame): threshold in MEM_CONF.rx_tout_thrhd and enable in
// CONF1.rx_tout_en, the C3 uart_ll_set_rx_tout shape.
func uartSetRxTimeoutHw(reg uartReg, base uintptr) {
	reg.clear(base+uartRegMemConf, uartMemConfRxToutMsk)
	reg.set(base+uartRegMemConf, 100<<uartMemConfRxToutShift)
	reg.set(base+uartRegConf1, uartConf1RxToutEn)
}
