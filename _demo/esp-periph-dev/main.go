// Baremetal peripheral smoke for the llgo dev tree: GPIO, I2C, SPI and UART
// through pkg/esp on the ESP32-C3/S3/S31 targets.
//
// It is the build-matrix companion to esp-hello-dev: one init / transfer /
// deinit walk per driver, with no ESP-IDF and no FreeRTOS in the link.
// Output is one line per driver so a serial capture on a board says which
// steps came up; the pins are the ESP-IDF example defaults (I2C 8/9,
// SPI 11/12/13/10, UART1 17/18) and a GPIO loopback pin any of the three
// chips has.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
)

const (
	gpioLoopPin = 4

	i2cSDA = 8
	i2cSCL = 9

	spiMOSI = 11
	spiMISO = 12
	spiSCLK = 13
	spiCS   = 10

	uartTX = 17
	uartRX = 18
)

func main() {
	println("esp-periph-dev: gpio + i2c + spi + uart")
	checkGPIO()
	checkI2C()
	checkSPI()
	checkUART()
	println("esp-periph-dev: done")
}

func checkGPIO() {
	pin := gpio.Pin(gpioLoopPin)
	if err := pin.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		println("gpio set-direction: err")
		return
	}
	if err := pin.SetLevel(true); err != nil {
		println("gpio set-level: err")
		return
	}
	if !pin.GetLevel() {
		println("gpio read-back: low")
	} else {
		println("gpio read-back: high")
	}
	if err := pin.Toggle(); err != nil {
		println("gpio toggle: err")
		return
	}
	println("gpio ok")
}

func checkI2C() {
	bus, err := i2c.NewBus(i2cSDA, i2cSCL)
	if err != nil {
		println("i2c new-bus: err")
		return
	}
	defer bus.Close()
	dev, err := bus.Device(0x50, 400_000)
	if err != nil {
		println("i2c device: err")
		return
	}
	defer dev.Close()
	var buf [4]byte
	if err := dev.WriteRead([]byte{0x00}, buf[:]); err != nil {
		println("i2c write-read: err")
		return
	}
	println("i2c ok")
}

func checkSPI() {
	if err := spi.Init(spiMOSI, spiMISO, spiSCLK, spiCS, spi.Freq10MHz); err != nil {
		println("spi init: err")
		return
	}
	defer spi.Deinit()
	tx := []byte{0x9f, 0, 0, 0}
	rx := make([]byte, len(tx))
	if _, err := spi.Transfer(tx, rx); err != nil {
		println("spi transfer: err")
		return
	}
	println("spi ok")
}

func checkUART() {
	if err := uart.Init(uart.UART1, uartTX, uartRX, 115200); err != nil {
		println("uart init: err")
		return
	}
	defer uart.Deinit(uart.UART1)
	if _, err := uart.Write(uart.UART1, []byte("hello uart\n")); err != nil {
		println("uart write: err")
		return
	}
	println("uart ok")
}
