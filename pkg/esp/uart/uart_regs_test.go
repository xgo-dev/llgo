//go:build esp32s31

// Host checks for the S31 UART register table and the baud-divider math
// (the file carries only the chip tag, so a hosted
// `go test -tags esp32s31` compiles it). Every expected value is
// cross-checked against the IDF headers and the uart_ll functions cited in
// the source files.
package uart

import "testing"

// TestUARTRegisterBase pins the port windows and the block offsets the
// driver touches (reg_base.h:31-34, uart_reg.h).
func TestUARTRegisterBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"UART1", uartPortBase1, 0x2038B000},
		{"UART2", uartPortBase2, 0x2038C000},
		{"UART3", uartPortBase3, 0x2038D000},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s base = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"FIFO", uartRegFifo, 0x00},
		{"INT_RAW", uartRegIntRaw, 0x04},
		{"INT_CLR", uartRegIntClr, 0x10},
		{"CLKDIV_SYNC", uartRegClkdiv, 0x14},
		{"STATUS", uartRegStatus, 0x1C},
		{"CONF0_SYNC", uartRegConf0, 0x20},
		{"TOUT_CONF_SYNC", uartRegToutConf, 0x64},
		{"REG_UPDATE", uartRegRegUpdate, 0x98},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
}

// TestUARTFieldBits pins the field masks the driver writes.
func TestUARTFieldBits(t *testing.T) {
	if uartConf0BitNumMsk != 0x3<<2 || uartConf0StopMsk != 0x3<<4 {
		t.Fatalf("conf0 frame masks drifted: %#x %#x", uartConf0BitNumMsk, uartConf0StopMsk)
	}
	if uartConf0RxFifoRst != 1<<22 || uartConf0TxFifoRst != 1<<23 {
		t.Fatalf("conf0 fifo reset bits drifted: %#x %#x", uartConf0RxFifoRst, uartConf0TxFifoRst)
	}
	if hpUartSclkDivShift != 8 || hpUartSclkDivMask != 0xFF<<8 {
		t.Fatalf("sclk_div_num field drifted: shift %d", hpUartSclkDivShift)
	}
	if hpUartClkSrcREF80M != 2<<5 {
		t.Fatalf("clk_src REF_F80M encoding = %#x, want 2<<5 (uart_ll.h:432)", hpUartClkSrcREF80M)
	}
	// UART1's control word sits at +0x8c (hp_sys_clkrst_reg.h:1447):
	// UART0_CTRL0 +0x88 plus one 4-byte stride.
	if got := portClkCtrl(0); got != 0x2058708C {
		t.Fatalf("UART1 ctrl0 = %#x, want 0x2058708C", got)
	}
	if got := portClkCtrl(2); got != 0x20587094 {
		t.Fatalf("UART3 ctrl0 = %#x, want 0x20587094", got)
	}
}

// TestUARTSclkDiv pins uart_ll_set_baudrate's pre-divider choice: the
// smallest divisor keeping the 12-bit post-divider expressible
// (esp_hal_uart/esp32s31/include/hal/uart_ll.h:613). For 115200 baud at
// 80 MHz: ceil(80e6 / (4095*115200)) = 1; for 300 baud: 80e6/(4095*300) =
// 65.1 -> 66; beyond the 8-bit field reports unachievable.
func TestUARTSclkDiv(t *testing.T) {
	if d, ok := uartSclkDiv(115200); !ok || d != 1 {
		t.Fatalf("uartSclkDiv(115200) = (%d, %v), want (1, true)", d, ok)
	}
	if d, ok := uartSclkDiv(9600); !ok || d != 3 {
		t.Fatalf("uartSclkDiv(9600) = (%d, %v), want (3, true)", d, ok)
	}
	if d, ok := uartSclkDiv(300); !ok || d != 66 {
		t.Fatalf("uartSclkDiv(300) = (%d, %v), want (66, true)", d, ok)
	}
	if _, ok := uartSclkDiv(1); ok {
		t.Fatal("uartSclkDiv(1) reported achievable, want false")
	}
}

// TestUARTPortOK pins the port guards: UART0 console-reserved, UART4 the
// LP-domain port this backend does not drive, out-of-range invalid.
func TestUARTPortOK(t *testing.T) {
	if _, e := portOK(UART0); e != errConsoleReserved {
		t.Fatalf("portOK(UART0) = %#x, want the console-reserved segment", e)
	}
	if _, e := portOK(UART4); e != espErrInvalidArgU {
		t.Fatalf("portOK(UART4) = %#x, want ESP_ERR_INVALID_ARG", e)
	}
	if _, e := portOK(Port(5)); e != espErrInvalidArgU {
		t.Fatalf("portOK(5) = %#x, want ESP_ERR_INVALID_ARG", e)
	}
	for _, p := range []Port{UART1, UART2, UART3} {
		if _, e := portOK(p); e != 0 {
			t.Fatalf("portOK(%d) = %#x, want ok", p, e)
		}
	}
}

// TestUARTSignals pins the GPIO-matrix signal table (gpio_sig_map.h).
func TestUARTSignals(t *testing.T) {
	for _, tc := range []struct {
		port int
		sig  uint32
	}{
		{0, 13},  // UART1
		{1, 16},  // UART2
		{2, 137}, // UART3
	} {
		if got := uartSigs[tc.port+1]; got != tc.sig {
			t.Fatalf("uartSigs[UART%d] = %d, want %d", tc.port+1, got, tc.sig)
		}
	}
}
