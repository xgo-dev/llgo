//go:build esp32c3 || esp32s3

package uart

// uartUpdate is a no-op on the chip: its UART registers have no synchronous
// shadow and no REG_UPDATE handshake.
func uartUpdate(reg uartReg, base uintptr) { _, _ = reg, base }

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

// uartSetRxTimeoutHw arms the RX idle timeout at 100 bit times (10 symbol
// times of an 8N1 frame): threshold in MEM_CONF.rx_tout_thrhd and enable in
// CONF1.rx_tout_en, the chip uart_ll_set_rx_tout shape.
func uartSetRxTimeoutHw(reg uartReg, base uintptr) {
	reg.clear(base+uartRegMemConf, uartMemConfRxToutMsk)
	reg.set(base+uartRegMemConf, 100<<uartMemConfRxToutShift)
	reg.set(base+uartRegConf1, uartConf1RxToutEn)
}
