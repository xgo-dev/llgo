//go:build esp32s31

// Register facts the baremetal UART backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:31-34        DR_REG_UART0_BASE 0x2038A000 .. UART3 0x2038D000
//	register/soc/uart_reg.h              the UARTn register block (offsets below)
//	register/soc/reg_base.h:79           DR_REG_HP_SYS_CLKRST_BASE = 0x20587000
//	register/soc/hp_sys_clkrst_reg.h:1372-1478  UART0_CTRL0 +0x88 .. UART3_CTRL0 +0x94
//	register/soc/reg_base.h:73,74        IO_MUX 0x20582000, GPIO 0x20583000
//	register/soc/gpio_reg.h:6326,15803   FUNC0_IN_SEL_CFG 0x2f4, FUNC0_OUT_SEL_CFG 0xaf4
//	include/soc/gpio_sig_map.h:35-36,41-42,283-284  UART1 13, UART2 16, UART3 137
package uart

const (
	// Port bases (reg_base.h:31-34), stride 0x1000 (soc.h:19
	// REG_UART_BASE(i) = DR_REG_UART_BASE + i*0x1000). The four HP ports;
	// the fifth SOC_UART_NUM port (soc_caps.h:508) is the LP-domain LP_UART,
	// a different controller this backend does not drive.
	uartPortBase0 uintptr = 0x2038A000
	uartPortBase1 uintptr = 0x2038B000
	uartPortBase2 uintptr = 0x2038C000
	uartPortBase3 uintptr = 0x2038D000

	// Register offsets within one UART block (uart_reg.h).
	uartRegFifo      uintptr = 0x00 // uart_reg.h:16   UART_FIFO_REG, RX/TX data
	uartRegIntRaw    uintptr = 0x04 // uart_reg.h:29   UART_INT_RAW_REG
	uartRegIntClr    uintptr = 0x10 // uart_reg.h:464  UART_INT_CLR_REG
	uartRegClkdiv    uintptr = 0x14 // uart_reg.h:609  UART_CLKDIV_SYNC_REG
	uartRegRxFilt    uintptr = 0x18 // uart_reg.h:628  UART_RX_FILT_REG
	uartRegStatus    uintptr = 0x1C // uart_reg.h:651  UART_STATUS_REG
	uartRegConf0     uintptr = 0x20 // uart_reg.h:712  UART_CONF0_SYNC_REG
	uartRegConf1     uintptr = 0x24 // uart_reg.h:919  UART_CONF1_REG
	uartRegHwfc      uintptr = 0x2C // uart_reg.h:994  UART_HWFC_CONF_SYNC_REG
	uartRegIdleConf  uintptr = 0x48 // uart_reg.h:1228 UART_IDLE_CONF_SYNC_REG
	uartRegRs485     uintptr = 0x4C // uart_reg.h:1250 UART_RS485_CONF_SYNC_REG
	uartRegToutConf  uintptr = 0x64 // uart_reg.h:1395 UART_TOUT_CONF_SYNC_REG
	uartRegClkConf   uintptr = 0x88 // uart_reg.h:1547 UART_CLK_CONF_REG
	uartRegRegUpdate uintptr = 0x98 // uart_reg.h:1637 UART_REG_UPDATE_REG

	// CLKDIV_SYNC fields (uart_struct.h): clkdiv [11:0], clkdiv_frag
	// [23:20]. Written as one 32-bit image ((clkdiv<<4|frag) in the
	// field layout = clkdiv | frag<<20).
	uartClkdivFragShift = 20

	// STATUS fields (uart_struct.h uart_status_reg_t): rxfifo_cnt [7:0],
	// txfifo_cnt [23:16]; FSM st_utx_out [7:4] (UART_FSM_STATUS_REG
	// uart_reg.h:1462 carries its own st_utx_out [7:4]).
	uartStatusRxCntShift = 0
	uartStatusTxCntShift = 16

	// FSM_STATUS fields (uart_struct.h uart_fsm_status_reg_t).
	uartFsmUtxOutShift = 4    // st_utx_out [7:4]; 0 = IDLE (uart_ll.h:49)
	uartRegFsmStatus   = 0x70 // UART_FSM_STATUS_REG

	// CONF0_SYNC fields (uart_struct.h uart_conf0_sync_reg_t).
	uartConf0Parity    uint32 = 1 << 0 // 0 even, 1 odd
	uartConf0ParityEn  uint32 = 1 << 1
	uartConf0BitNumMsk uint32 = 0x3 << 2 // bit_num [3:2]: 0=5 .. 3=8 bits
	uartConf0StopMsk   uint32 = 0x3 << 4 // stop_bit_num [5:4]: 1=1, 2=1.5, 3=2
	uartConf0Loopback  uint32 = 1 << 12
	uartConf0RxFifoRst uint32 = 1 << 22
	uartConf0TxFifoRst uint32 = 1 << 23

	// INT_RAW / INT_CLR bits (uart_struct.h; the same bit positions for
	// both registers).
	uartIntRxFifoFull  uint32 = 1 << 0
	uartIntTxFifoEmpty uint32 = 1 << 1
	uartIntParityErr   uint32 = 1 << 2
	uartIntFrmErr      uint32 = 1 << 3
	uartIntRxFifoOvf   uint32 = 1 << 4
	uartIntBrkDet      uint32 = 1 << 7
	uartIntRxFifoTout  uint32 = 1 << 8
	uartIntTxDone      uint32 = 1 << 14

	// HP_SYS_CLKRST (reg_base.h:79) UARTn_CTRL0 (hp_sys_clkrst_reg.h
	// 1372-1478; +0x88 + 4*port): sys_clk_en b0, apb_clk_en b1 (both
	// reset high), core_rst_en b2, apb_rst_en b3, clk_src_sel [6:5]
	// (2 = REF_F80M, uart_ll_set_sclk esp_hal_uart/esp32s31/include/hal/
	// uart_ll.h:432), clk_en b7 (functional sclk gate), sclk_div_num
	// [15:8] - the source pre-divider uart_ll_set_baudrate writes.
	hpClkrstBase        uintptr = 0x20587000
	hpClkrstUart0Ctrl0  uintptr = 0x88
	hpUartSysClkEn      uint32  = 1 << 0
	hpUartApbClkEn      uint32  = 1 << 1
	hpUartApbRstEn      uint32  = 1 << 3
	hpUartClkSrcREF80M  uint32  = 2 << 5
	hpUartClkEn         uint32  = 1 << 7
	hpUartSclkDivShift          = 8 // sclk_div_num [15:8]
	hpUartSclkDivMask   uint32  = 0xFF << 8
	hpUartClkSrcMsk     uint32  = 3 << 5
	hpUartSclkDivNumMax         = 255 // HP_SYS_CLKRST_REG_UART0_SCLK_DIV_NUM_V

	// Flow control: the shared backend clears uartRxFlowEnBit at uartRegFlow.
	uartRegFlow     = uartRegHwfc
	uartRxFlowEnBit = 1 << 8 // UART_RX_FLOW_EN in HWFC_CONF_SYNC

	// UART block CONF1.clk_en bit 21 (uart_struct.h uart_conf1_reg_t) -
	// the register-block clock gate the driver's uart_ll_update domain
	// runs on; reset value 0, uart_ll.h drives it via UART_LL_GET_HW
	// bring-up paths (uart_ll_set_baudrate's update needs it live).
	uartConf1ClkEn uint32 = 1 << 21

	// GPIO block routing, shared constants with the gpio and i2c backends
	// (reg_base.h:73,74; gpio_reg.h:15803, 6326; io_mux_reg.h:42-65).
	uartGpioBase      uintptr = 0x20583000
	uartIoMuxBase     uintptr = 0x20582000
	uartIoMuxFirstOff uintptr = 0x00
	uartGpioEnW1TS    uintptr = 0x38  // gpio_reg.h:201
	uartGpioEnW1TS1   uintptr = 0x44  // gpio_reg.h:250 GPIO_ENABLE1_W1TS_REG
	uartGpioEnW1TC    uintptr = 0x3C  // gpio_reg.h:218
	uartGpioOutSel    uintptr = 0xAF4 // gpio_reg.h:15803
	uartGpioInSel     uintptr = 0x2F4 // gpio_reg.h:6326
	uartOutSelMask    uint32  = 0x1FF
	uartInSelMask     uint32  = 0xFF
	uartSigInSelB     uint32  = 1 << 9
	uartIoMuxFunIE    uint32  = 1 << 9
	uartIoMuxFunPU    uint32  = 1 << 8
	uartIoMuxMcuSel   uint32  = 0x7 << 12
	uartIoMuxFuncGPIO uint32  = 1

	// UART GPIO-matrix signal indices (gpio_sig_map.h; RXD_PAD_IN and
	// TXD_PAD_OUT share one index per port). UART4 is LP-domain, unrouted
	// here (index 0 is the UART0 console signal, never used by the
	// application ports).
)

// uartSigs holds the per-port GPIO-matrix signal index (gpio_sig_map.h;
// RXD_PAD_IN and TXD_PAD_OUT share one index per port): UART0 10, UART1
// 13, UART2 16, UART3 137; UART4 (LP_UART) stays 0, unrouted by this
// backend.
// The source clock and divider limits the baud math runs on:
// UART_SCLK_DEFAULT is REF_F80M (clk_tree_defs.h:312), the 80 MHz
// reference derived from BBPLL (divider 6, gate on at reset:
// HP_SYS_CLKRST_REF_80M_CTRL0 defaults, hp_sys_clkrst_reg.h:3839-3850).
const (
	uartSourceHz    = 80_000_000
	uartClkdivMax   = 0xFFF   // UART_CLKDIV_V, the 12-bit integer part
	uartFifoLen     = 128     // SOC_UART_FIFO_LEN (soc_caps.h:511)
	uartCyclesPerMs = 160_000 // cycle CSR ticks at the 160 MHz CPU clock
)

// esp_err codes the backend reports (the values the IDF glue reports for
// the same conditions).
const (
	espErrInvalidArgU  = 0x102 // ESP_ERR_INVALID_ARG
	espErrInvalidState = 0x103 // ESP_ERR_INVALID_STATE
	espErrFailU        = 0x5   // ESP_FAIL, uart_write_bytes' driver-level failure
	espErrTimeoutU     = 0x107 // ESP_ERR_TIMEOUT, an expired flush budget
)

var uartSigs = [5]uint32{10, 13, 16, 137, 0}

// portBase returns the register window base of an application port
// (port is 0..2 for UART1..UART3 after the caller's range checks).
func portBase(port int32) uintptr {
	switch port {
	case 0:
		return uartPortBase1
	case 1:
		return uartPortBase2
	default:
		return uartPortBase3
	}
}

// portClkCtrl returns the HP_SYS_CLKRST UARTn_CTRL0 address.
func portClkCtrl(port int32) uintptr {
	return hpClkrstBase + hpClkrstUart0Ctrl0 + uintptr(port+1)*4
}

// portOK maps the public Port to this backend's table index; it reports
// the refusal codes for UART0 (console), UART4 (LP_UART) and out-of-range
// ports, or -1-free non-negative table index on success.
func portOK(p Port) (int32, int32) {
	switch {
	case p == UART0:
		return 0, errConsoleReserved
	case p < UART1 || p > UART4:
		return 0, espErrInvalidArgU
	case p == UART4:
		// The fifth port is the LP-domain LP_UART: its own register block
		// (lp_uart_struct.h) and its RC_FAST (±7%) source clock - not
		// driven by this backend.
		return 0, espErrInvalidArgU
	}
	return int32(p) - 1, 0
}

// uartReg is the register window the UART clock helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type uartReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// uartUpdate syncs the synchronous-register shadow into the core clock
// domain (uart_ll_update, uart_ll.h:94 - write the bit, wait for the
// hardware to clear it). The clear is bounded like every other wait here.
func uartUpdate(reg uartReg, base uintptr) {
	reg.set(base+uartRegRegUpdate, 1)
	for i := 0; i < 4096; i++ {
		if reg.read(base+uartRegRegUpdate)&1 == 0 {
			return
		}
	}
}

// uartPinOK reports whether pin can carry a UART signal on this chip: the
// S31's 62 pads minus the two holes (soc_caps.h:228,242).
func uartPinOK(pin int32) bool {
	return pin >= 0 && pin < 62 && pin != 29 && pin != 41
}

// uartPortClockInit configures the port's clock tree (HP_SYS_CLKRST source
// REF_F80M, pre-divider from the baud math, gates on) and pulses the module
// reset, as uart_module_enable's first enable does.
func uartPortClockInit(reg uartReg, idx int32, base uintptr, baud uint32) (uint32, bool) {
	_ = base
	sclkDiv, ok := uartSclkDiv(baud)
	if !ok {
		return 0, false
	}
	ctrl := portClkCtrl(idx)
	v := reg.read(ctrl)
	v &^= hpUartClkSrcMsk | hpUartSclkDivMask
	v |= hpUartSysClkEn | hpUartApbClkEn | hpUartClkSrcREF80M | hpUartClkEn |
		(sclkDiv-1)<<uint(hpUartSclkDivShift)
	reg.write(ctrl, v)
	reg.set(ctrl, hpUartApbRstEn)
	reg.clear(ctrl, hpUartApbRstEn)
	return sclkDiv, true
}

// uartPortClockSetBaud updates the HP_SYS_CLKRST pre-divider for a new baud.
func uartPortClockSetBaud(reg uartReg, idx int32, base uintptr, baud uint32) (uint32, bool) {
	_ = base
	sclkDiv, ok := uartSclkDiv(baud)
	if !ok {
		return 0, false
	}
	ctrl := portClkCtrl(idx)
	v := reg.read(ctrl)
	v &^= hpUartSclkDivMask
	v |= (sclkDiv - 1) << uint(hpUartSclkDivShift)
	reg.write(ctrl, v)
	return sclkDiv, true
}

// uartPortClockDeinit pulses the module reset via HP_SYS_CLKRST.
func uartPortClockDeinit(reg uartReg, idx int32, base uintptr) {
	_ = base
	ctrl := portClkCtrl(idx)
	reg.set(ctrl, hpUartApbRstEn)
	reg.clear(ctrl, hpUartApbRstEn)
}

// uartSetRxTimeoutHw arms the RX idle timeout at the driver's default
// threshold (100 bit times for 8N1) in the S31 TOUT_CONF register.
func uartSetRxTimeoutHw(reg uartReg, base uintptr) {
	reg.set(base+uartRegToutConf, 100<<2|1)
	uartUpdate(reg, base)
}
