//go:build esp32c3

// Host checks for the C3 UART register table and the baud-divider math
// (the file carries only the chip tag, so a hosted
// `go test -tags esp32c3` compiles it). Every expected value is
// cross-checked against the IDF headers cited in uart_regs_esp32c3.go.
package uart

import "testing"

// TestUARTRegisterBaseC3 pins the port window and the block offsets the
// driver touches (reg_base.h:20,29, uart_reg.h).
func TestUARTRegisterBaseC3(t *testing.T) {
	if uartPortBase1 != 0x60010000 {
		t.Fatalf("UART1 base = %#x, want 0x60010000", uartPortBase1)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"FIFO", uartRegFifo, 0x00},
		{"INT_RAW", uartRegIntRaw, 0x04},
		{"INT_CLR", uartRegIntClr, 0x10},
		{"CLKDIV", uartRegClkdiv, 0x14},
		{"STATUS", uartRegStatus, 0x1C},
		{"CONF0", uartRegConf0, 0x20},
		{"CONF1", uartRegConf1, 0x24},
		{"RS485", uartRegRs485, 0x4C},
		{"MEM_CONF", uartRegMemConf, 0x60},
		{"FSM_STATUS", uartRegFsmStatus, 0x6C},
		{"CLK_CONF", uartRegClkConf, 0x78},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if uartRegFlow != uartRegConf1 {
		t.Fatalf("uartRegFlow = %#x, want CONF1 %#x", uartRegFlow, uartRegConf1)
	}
}

// TestUARTFieldBitsC3 pins the field masks and shifts the driver writes.
func TestUARTFieldBitsC3(t *testing.T) {
	if uartConf0BitNumMsk != 0x3<<2 || uartConf0StopMsk != 0x3<<4 {
		t.Fatalf("conf0 frame masks drifted: %#x %#x", uartConf0BitNumMsk, uartConf0StopMsk)
	}
	if uartConf0RxFifoRst != 1<<17 || uartConf0TxFifoRst != 1<<18 {
		t.Fatalf("conf0 fifo reset bits drifted: %#x %#x", uartConf0RxFifoRst, uartConf0TxFifoRst)
	}
	if uartRxFlowEnBit != 1<<20 || uartConf1RxToutEn != 1<<21 {
		t.Fatalf("conf1 control bits drifted: %#x %#x", uartRxFlowEnBit, uartConf1RxToutEn)
	}
	if uartClkConfSclkDivNumShift != 12 || uartClkConfSclkDivNumMsk != 0xFF<<12 {
		t.Fatalf("sclk_div_num field drifted: shift %d mask %#x", uartClkConfSclkDivNumShift, uartClkConfSclkDivNumMsk)
	}
	if uartClkConfSclkSelAPB != 1<<20 || uartClkConfSclkSelMsk != 0x3<<20 {
		t.Fatalf("sclk_sel field drifted: APB %#x mask %#x", uartClkConfSclkSelAPB, uartClkConfSclkSelMsk)
	}
	if uartClkConfRstCore != 1<<23 {
		t.Fatalf("rst_core bit = %#x, want 1<<23", uartClkConfRstCore)
	}
	if uartMemConfRxToutShift != 16 || uartMemConfRxToutMsk != 0x3FF<<16 {
		t.Fatalf("rx_tout_thrhd field drifted: shift %d mask %#x", uartMemConfRxToutShift, uartMemConfRxToutMsk)
	}
	if uartMemForcePD != 1<<26 || uartMemForcePU != 1<<27 {
		t.Fatalf("mem force bits drifted: %#x %#x", uartMemForcePD, uartMemForcePU)
	}
	if uartFsmUtxOutShift != 4 || uartStatusRxCntShift != 0 || uartStatusTxCntShift != 16 {
		t.Fatalf("status/fsm shifts drifted: %d %d %d", uartStatusRxCntShift, uartStatusTxCntShift, uartFsmUtxOutShift)
	}
	if uartClkdivFragShift != 20 {
		t.Fatalf("clkdiv frag shift = %d, want 20", uartClkdivFragShift)
	}
}

// TestUARTClockTreeC3 pins the SYSTEM block addresses and UART bus-clock bits.
func TestUARTClockTreeC3(t *testing.T) {
	if systemBaseU != 0x600c0000 {
		t.Fatalf("systemBaseU = %#x, want 0x600c0000", systemBaseU)
	}
	if systemPeripClkEn0U != 0x10 || systemPeripRstEn0U != 0x18 {
		t.Fatalf("SYSTEM reg offsets drifted: %#x %#x", systemPeripClkEn0U, systemPeripRstEn0U)
	}
	if systemUart1Bit != 1<<5 {
		t.Fatalf("UART1 clock bit = %#x, want 1<<5", systemUart1Bit)
	}
	if uartSourceHz != 80_000_000 || uartClkdivMax != 0xFFF || uartFifoLen != 128 || uartCyclesPerMs != 16_000 {
		t.Fatalf("UART clock/fifo constants drifted: %d %d %d %d", uartSourceHz, uartClkdivMax, uartFifoLen, uartCyclesPerMs)
	}
}

// TestUARTSclkDivC3 repeats the divider pins under the C3 chip tag.
func TestUARTSclkDivC3(t *testing.T) {
	if d, ok := uartSclkDiv(115200); !ok || d != 1 {
		t.Fatalf("uartSclkDiv(115200) = (%d, %v), want (1, true)", d, ok)
	}
	if d, ok := uartSclkDiv(300); !ok || d != 66 {
		t.Fatalf("uartSclkDiv(300) = (%d, %v), want (66, true)", d, ok)
	}
	if _, ok := uartSclkDiv(0); ok {
		t.Fatal("uartSclkDiv(0) reported achievable, want false")
	}
	if _, ok := uartSclkDiv(1); ok {
		t.Fatal("uartSclkDiv(1) reported achievable, want false")
	}
}

// TestUARTPortOKC3 pins the C3 port guards: UART0 console-reserved, UART2+
// invalid (SOC_UART_NUM = 2).
func TestUARTPortOKC3(t *testing.T) {
	if _, e := portOK(UART0); e != errConsoleReserved {
		t.Fatalf("portOK(UART0) = %#x, want the console-reserved segment", e)
	}
	if idx, e := portOK(UART1); e != 0 || idx != 0 {
		t.Fatalf("portOK(UART1) = (%d, %#x), want (0, ok)", idx, e)
	}
	for _, p := range []Port{UART2, UART3, UART4, Port(5)} {
		if _, e := portOK(p); e != espErrInvalidArgU {
			t.Fatalf("portOK(%d) = %#x, want ESP_ERR_INVALID_ARG", p, e)
		}
	}
	if portBase(0) != uartPortBase1 || portBase(1) != uartPortBase1 {
		t.Fatal("portBase does not map to the UART1 window")
	}
}

// TestUARTSignalsC3 pins the GPIO-matrix signal table (gpio_sig_map.h:19,24).
func TestUARTSignalsC3(t *testing.T) {
	for port, want := range map[int]uint32{0: 6, 1: 9} {
		if got := uartSigs[port]; got != want {
			t.Fatalf("uartSigs[UART%d] = %d, want %d", port, got, want)
		}
	}
}

// TestUARTPinOKC3 pins the usable pad set: 0..21 (SOC_GPIO_PIN_COUNT = 22).
func TestUARTPinOKC3(t *testing.T) {
	for pin := int32(-1); pin <= 23; pin++ {
		want := pin >= 0 && pin <= 21
		if got := uartPinOK(pin); got != want {
			t.Fatalf("uartPinOK(%d) = %v, want %v", pin, got, want)
		}
	}
}

// TestUARTRoutingC3 pins the GPIO matrix addressing on the C3.
func TestUARTRoutingC3(t *testing.T) {
	if uartGpioBase != 0x60004000 || uartIoMuxBase != 0x60009000 || uartIoMuxFirstOff != 0x04 {
		t.Fatalf("GPIO/IO_MUX bases drifted: %#x %#x %#x", uartGpioBase, uartIoMuxBase, uartIoMuxFirstOff)
	}
	if uartGpioEnW1TS != 0x24 || uartGpioEnW1TS1 != 0 {
		t.Fatalf("ENABLE W1TS offsets drifted: %#x %#x", uartGpioEnW1TS, uartGpioEnW1TS1)
	}
	if uartGpioOutSel != 0x554 || uartGpioInSel != 0x154 {
		t.Fatalf("selector bases drifted: %#x %#x", uartGpioOutSel, uartGpioInSel)
	}
	if uartOutSelMask != 0xFF || uartInSelMask != 0x1F || uartSigInSelB != 1<<6 {
		t.Fatalf("selector masks drifted: %#x %#x %#x", uartOutSelMask, uartInSelMask, uartSigInSelB)
	}
	if uartIoMuxFunPD != 1<<7 || uartIoMuxFunPU != 1<<8 || uartIoMuxFunIE != 1<<9 {
		t.Fatalf("IO_MUX function bits drifted: %#x %#x %#x", uartIoMuxFunPD, uartIoMuxFunPU, uartIoMuxFunIE)
	}
	if uartIoMuxMcuSel != 0x7<<12 || uartIoMuxFuncGPIO != 1 {
		t.Fatalf("IO_MUX MCU_SEL drifted: %#x %#x", uartIoMuxMcuSel, uartIoMuxFuncGPIO)
	}
}

// fakeUartRegs is a plain word map standing in for the register window: set
// and clear are the read-modify-write pairs the mmio accessors perform.
type fakeUartRegs struct{ words map[uintptr]uint32 }

func newFakeUartRegs() *fakeUartRegs { return &fakeUartRegs{words: map[uintptr]uint32{}} }

func (f *fakeUartRegs) read(addr uintptr) uint32        { return f.words[addr] }
func (f *fakeUartRegs) write(addr uintptr, v uint32)    { f.words[addr] = v }
func (f *fakeUartRegs) set(addr uintptr, mask uint32)   { f.words[addr] |= mask }
func (f *fakeUartRegs) clear(addr uintptr, mask uint32) { f.words[addr] &^= mask }

// TestUARTClockSeqC3 drives the C3 UART clock helpers through the register
// window: the SYSTEM bus clock and reset pulse, the memory force bits, the
// APB source clock with the SCLK pre-divider, and the RX timeout arm.
func TestUARTClockSeqC3(t *testing.T) {
	r := newFakeUartRegs()
	base := uartPortBase1

	div, ok := uartPortClockInit(r, 0, base, 115200)
	if !ok || div != 1 {
		t.Fatalf("uartPortClockInit = (%d, %v), want (1, true)", div, ok)
	}
	if r.words[systemBaseU+systemPeripClkEn0U]&systemUart1Bit == 0 {
		t.Fatal("init did not gate the UART1 bus clock")
	}
	if r.words[systemBaseU+systemPeripRstEn0U]&systemUart1Bit != 0 {
		t.Fatal("init left the UART1 reset asserted")
	}
	mc := r.words[base+uartRegMemConf]
	if mc&uartMemForcePD != 0 || mc&uartMemForcePU == 0 {
		t.Fatalf("MEM_CONF = %#x, want force_pd clear and force_pu set", mc)
	}
	cc := r.words[base+uartRegClkConf]
	if cc&uartClkConfSclkSelMsk != uartClkConfSclkSelAPB {
		t.Fatalf("CLK_CONF sclk_sel = %#x, want APB", cc&uartClkConfSclkSelMsk)
	}
	if cc&uartClkConfSclkDivNumMsk != 0 || cc&uartClkConfRstCore != 0 {
		t.Fatalf("CLK_CONF = %#x, want div_num 0 and rst_core clear", cc)
	}

	if div, ok := uartPortClockInit(r, 0, base, 0); ok || div != 0 {
		t.Fatalf("uartPortClockInit(0 baud) = (%d, %v), want (0, false)", div, ok)
	}

	div, ok = uartPortClockSetBaud(r, 0, base, 300)
	if !ok || div != 66 {
		t.Fatalf("uartPortClockSetBaud = (%d, %v), want (66, true)", div, ok)
	}
	cc = r.words[base+uartRegClkConf]
	if got := (cc & uartClkConfSclkDivNumMsk) >> uartClkConfSclkDivNumShift; got != 65 {
		t.Fatalf("sclk_div_num = %d, want 65 (sclkDiv-1)", got)
	}
	if _, ok := uartPortClockSetBaud(r, 0, base, 0); ok {
		t.Fatal("uartPortClockSetBaud(0) reported achievable")
	}

	uartPortClockDeinit(r, 0, base)
	if r.words[systemBaseU+systemPeripRstEn0U]&systemUart1Bit != 0 {
		t.Fatal("deinit left the UART1 reset asserted")
	}
	if r.words[base+uartRegClkConf]&uartClkConfRstCore != 0 {
		t.Fatal("deinit left rst_core set")
	}

	uartSetRxTimeoutHw(r, base)
	if got := (r.words[base+uartRegMemConf] & uartMemConfRxToutMsk) >> uartMemConfRxToutShift; got != 100 {
		t.Fatalf("rx_tout_thrhd = %d, want 100 bit times", got)
	}
	if r.words[base+uartRegConf1]&uartConf1RxToutEn == 0 {
		t.Fatal("uartSetRxTimeoutHw did not enable rx_tout_en")
	}

	uartUpdate(r, base) // no-op on the C3
}
