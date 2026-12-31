package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
	"github.com/xgo-dev/llgo/pkg/esp/wdt"
)

func main() {
	println("m3 start")

	p := gpio.Pin(4)
	println("gpio dir ok:", p.SetDirection(gpio.Output, gpio.PullNone) == nil)
	println("gpio set hi ok:", p.SetLevel(true) == nil, "read:", p.GetLevel())
	println("gpio set lo ok:", p.SetLevel(false) == nil, "read:", p.GetLevel())
	println("gpio toggle ok:", p.Toggle() == nil, "read:", p.GetLevel())
	println("gpio gap rejected:", gpio.Pin(22).SetLevel(true) != nil)

	println("wdt enable ok:", wdt.Enable(1000) == nil, "enabled:", wdt.Enabled())
	wdt.Feed()
	wdt.Disable()
	println("wdt after disable:", wdt.Enabled())

	println("uart0 refused:", uart.Init(uart.UART0, -1, -1, 115200) != nil)
	println("uart1 init ok:", uart.Init(uart.UART1, 5, 5, 115200) == nil)
	n, werr := uart.Write(uart.UART1, []byte("loop"))
	println("uart write:", n, werr == nil)
	_ = uart.FlushOutput(uart.UART1, 50)
	buf := make([]byte, 8)
	got, rerr := uart.Read(uart.UART1, buf, 50)
	println("uart read:", got, rerr == nil)
	if got > 0 {
		println("uart data:", string(buf[:got]))
	}
	println("uart1 deinit ok:", uart.Deinit(uart.UART1) == nil)

	bus, berr := i2c.NewBus(6, 7)
	println("i2c bus ok:", berr == nil)
	if berr == nil {
		_, serr := bus.Scan(0x08, 0x0F)
		println("i2c scan ok:", serr == nil)
		println("i2c close ok:", bus.Close() == nil)
	}

	println("spi init ok:", spi.Init(8, 8, 9, spi.NoCS, spi.Freq10MHz) == nil)
	tx := []byte{0x55, 0xAA}
	rx := make([]byte, 2)
	_, xerr := spi.Transfer(tx, rx)
	println("spi xfer ok:", xerr == nil, "rx0:", rx[0], "rx1:", rx[1])
	k, kerr := spi.ActualFreqKHz()
	println("spi actual kHz:", k, kerr == nil)
	println("spi deinit ok:", spi.Deinit() == nil)

	println("m3 done")
}
