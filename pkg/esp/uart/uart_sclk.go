//go:build esp32c3 || esp32s31 || esp32s3

package uart

// uartSclkDiv is uart_ll_set_baudrate's source pre-divider: the smallest
// pre-divider that keeps the post-divisor integer (clkdiv <= 0xFFF), capped
// at the 8-bit sclk_div_num field. Both chips run UART from an 80 MHz source
// with the same 12-bit post-divider. Kept in its own chip-tagged file so the
// hosted register tests exercise the same math the baremetal backend uses.
func uartSclkDiv(baud uint32) (uint32, bool) {
	if baud == 0 {
		return 0, false
	}
	div := (uartSourceHz + uartClkdivMax*baud - 1) / (uartClkdivMax * baud)
	if div == 0 || div > 256 {
		return 0, false
	}
	return div, true
}
