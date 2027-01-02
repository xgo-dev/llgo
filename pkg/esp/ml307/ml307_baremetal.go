//go:build llgo && baremetal && (esp32c3 || esp32s3 || esp32s31)

package ml307

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
)

type uartLink struct{ port uart.Port }

func (l uartLink) Write(p []byte) (int, error) { return uart.Write(l.port, p) }
func (l uartLink) Read(p []byte, timeoutMs int) (int, error) {
	n, err := uart.Read(l.port, p, int32(timeoutMs))
	if err == uart.ErrTimeout {
		return n, nil
	}
	return n, err
}
func (l uartLink) FlushInput() error { return uart.FlushInput(l.port) }

type gpioControl struct{ dtr, power gpio.Pin }

func (c gpioControl) SetDTR(high bool) error { return c.dtr.SetLevel(high) }
func (c gpioControl) SetPower(on bool) error { return c.power.SetLevel(on) }

// Open initializes the ML307Y UART and DTR/power pins.  Call Init to power
// the module and verify AT.
func Open(cfg Config) (*Modem, error) {
	if cfg.Port < 0 || cfg.TX < 0 || cfg.RX < 0 || cfg.Baud <= 0 {
		return nil, esperr.Wrap("ml307: open", ErrInvalidArg)
	}
	if err := uart.Init(uart.Port(cfg.Port), int32(cfg.TX), int32(cfg.RX), int32(cfg.Baud)); err != nil {
		return nil, err
	}
	dtr := gpio.Pin(cfg.DTR)
	power := gpio.Pin(cfg.Power)
	if err := dtr.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		_ = uart.Deinit(uart.Port(cfg.Port))
		return nil, err
	}
	if err := dtr.SetLevel(false); err != nil {
		_ = uart.Deinit(uart.Port(cfg.Port))
		return nil, err
	}
	if err := power.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		_ = uart.Deinit(uart.Port(cfg.Port))
		return nil, err
	}
	m, err := New(uartLink{port: uart.Port(cfg.Port)}, gpioControl{dtr: dtr, power: power})
	if err != nil {
		_ = uart.Deinit(uart.Port(cfg.Port))
		return nil, err
	}
	m.close = func() error { return uart.Deinit(uart.Port(cfg.Port)) }
	return m, nil
}
