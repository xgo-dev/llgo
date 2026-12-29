//go:build llgo && baremetal && tinygo.riscv32 && esp32s31 && !nogc

package runtime

import _ "unsafe"

// llgo_early_usbserial switches the early panic writer (earlypanic_riscv32.c)
// from the UART0 TX-FIFO-count protocol to the USB-Serial/JTAG one: the
// esp32s31-flash targets point the TX/STATUS slots at EP1/EP1_CONF, where
// bit 1 is serial_in_ep_data_free and a packet holds 64 bytes. Waiting for
// room before every byte keeps the panic banner intact instead of dropping
// bytes once the packet is full.
//
//go:linkname earlyUsbSerial C.llgo_early_usbserial
var earlyUsbSerial int32

func init() { earlyUsbSerial = 1 }
