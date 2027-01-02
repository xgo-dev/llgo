//go:build esp32c3

package main

// On the C3, GPIO17/18 are the flash/USB-Serial-JTAG pads; use free pads
// 5/6 for the UART1 smoke instead of the S3/S31 defaults.
const (
	uartTX = 5
	uartRX = 6
)
