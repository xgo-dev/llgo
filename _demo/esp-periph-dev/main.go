// Baremetal peripheral smoke for the llgo dev tree: GPIO, I2C, SPI and UART
// through pkg/esp on the ESP32-C3/S3/S31 targets, plus the link probes for the
// register-level packages the llgo build matrix must keep compiling (wdt,
// twai, lpcore, core1), the storage stack (fs, nvs, internal/flash),
// sdcard, usbhost and the display/camera/low-power packages (lcd, camera,
// sleep, pm).
//
// It is the build-matrix companion to esp-hello-dev: one init / transfer /
// deinit walk per driver, with no ESP-IDF and no FreeRTOS in the link.
// Output is one line per driver so a serial capture on a board says which
// steps came up; the pins are the ESP-IDF example defaults (I2C 8/9,
// SPI 11/12/13/10, UART1 17/18) and a GPIO loopback pin any of the three
// chips has.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/camera"
	"github.com/xgo-dev/llgo/pkg/esp/core1"
	"github.com/xgo-dev/llgo/pkg/esp/fs"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/lcd"
	"github.com/xgo-dev/llgo/pkg/esp/lpcore"
	"github.com/xgo-dev/llgo/pkg/esp/nvs"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
	"github.com/xgo-dev/llgo/pkg/esp/sdcard"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
	"github.com/xgo-dev/llgo/pkg/esp/twai"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
	"github.com/xgo-dev/llgo/pkg/esp/usbhost"
	"github.com/xgo-dev/llgo/pkg/esp/wdt"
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
	checkWDT()
	checkTWAI()
	checkLPCore()
	checkCore1()
	checkStorage()
	checkSDCard()
	checkUSBHost()
	checkLCD()
	checkCamera()
	checkSleep()
	checkPM()
	println("esp-periph-dev: done")
}

// The next four probes keep the register-level packages in the llgo build
// matrix. They touch as little hardware as possible: the watchdog read and
// the core-1 slot query do not write anything, the TWAI controller comes up
// in listen-only with both pins mapped to constants, and the LP core is only
// configured (not started).

func checkWDT() {
	println("wdt enabled:", wdt.Enabled())
}

func checkTWAI() {
	b, err := twai.New(twai.Config{
		TXPin:   -1,
		RXPin:   -1,
		Mode:    twai.ModeListenOnly,
		Bitrate: 125000,
	})
	if err != nil {
		println("twai new: err")
		return
	}
	b.Close()
	println("twai ok")
}

func checkLPCore() {
	// The LP core only exists on the S31 and the S3; the C3 stub reports
	// ErrUnsupported, the expected answer there.
	if err := lpcore.Run(lpcore.WakeupGPIO); err != nil {
		println("lpcore run: err")
		return
	}
	lpcore.Stop()
	println("lpcore ok")
}

func checkCore1() {
	// Idle reads the work slot without booting core 1.
	println("core1 idle:", core1.Idle())
}

// checkStorage keeps fs, nvs and internal/flash in the link without touching
// the flash: a nil device and an empty namespace name both fail in Go-side
// validation before any flash transaction.
func checkStorage() {
	if err := fs.Format(nil, 0, 0); err == nil {
		println("fs format: unexpected nil err")
	}
	if _, err := nvs.Open(""); err == nil {
		println("nvs open: unexpected nil err")
	}
	println("storage probes ok")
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

// checkSDCard keeps sdcard in the link: an unsupported frequency fails in
// Go-side validation before the SPI bus is touched.
func checkSDCard() {
	if _, err := sdcard.Open(sdcard.Config{Freq: 1}); err == nil {
		println("sdcard open: unexpected nil err")
	}
	println("sdcard probe ok")
}

// checkUSBHost keeps usbhost in the link: an empty boot-keyboard report fails
// in the descriptor parser without touching the OTG controller (which shares
// the USB pins with the serial console on the S3/S31 boards).
func checkUSBHost() {
	if _, err := usbhost.ParseKeyboardReport(nil); err == nil {
		println("usbhost parse: unexpected nil err")
	}
	println("usbhost probe ok")
}

// checkLCD keeps lcd in the link: RGB565 packs a pixel in pure Go and never
// touches the SPI bus or a panel.
func checkLCD() {
	if lcd.RGB565(0, 0, 0) != 0 {
		println("lcd rgb565: unexpected value")
	}
	println("lcd probe ok")
}

// checkCamera keeps camera in the link: a zero config fails Go-side
// validation before the LCD_CAM/GDMA blocks are touched.
func checkCamera() {
	if err := camera.Init(camera.Config{}); err == nil {
		println("camera init: unexpected nil err")
	}
	println("camera probe ok")
}

// checkSleep keeps sleep in the link: a zero duration is rejected in the
// Go-side validation and no wakeup source is armed.
func checkSleep() {
	if err := sleep.EnableTimer(0); err == nil {
		println("sleep enable timer: unexpected nil err")
	}
	println("sleep probe ok")
}

// checkPM keeps pm in the link: 0 MHz is not in the chip's divider table, so
// SetCPUFreq refuses it before the hardware hook runs.
func checkPM() {
	if err := pm.SetCPUFreq(0); err == nil {
		println("pm set freq: unexpected nil err")
	}
	println("pm probe ok")
}
