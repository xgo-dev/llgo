//go:build llgo && baremetal && (esp32c3 || esp32s3 || esp32s31)

package radar

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
)

// Open initializes the radar UART and returns a streaming reader.
func Open(cfg Config) (*Reader, error) {
	if cfg.Port < 0 || cfg.TX < 0 || cfg.RX < 0 || cfg.Baud <= 0 {
		return nil, esperr.Wrap("radar: open", ErrInvalidArg)
	}
	if err := uart.Init(uart.Port(cfg.Port), int32(cfg.TX), int32(cfg.RX), int32(cfg.Baud)); err != nil {
		return nil, err
	}
	return &Reader{cfg: cfg, open: true}, nil
}

// Read collects bytes until at least one target report arrives or the budget
// expires.  Frames that are not 0x8100 target reports are skipped.
func (r *Reader) Read(timeoutMs int) ([]Target, error) {
	if r == nil || !r.open {
		return nil, esperr.Wrap("radar: read", ErrInvalidArg)
	}
	if timeoutMs <= 0 {
		return nil, esperr.Wrap("radar: read", ErrInvalidArg)
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	buf := make([]byte, 128)
	for {
		remaining := int(time.Until(deadline).Milliseconds())
		if remaining <= 0 {
			return nil, esperr.Wrap("radar: read", ErrTimeout)
		}
		n, err := uart.Read(uart.Port(r.cfg.Port), buf, int32(remaining))
		if n > 0 {
			frames := r.parser.Feed(buf[:n])
			if ts := ParseTargets(frames); len(ts) > 0 {
				return ts, nil
			}
		}
		if err != nil {
			if err == uart.ErrTimeout {
				continue
			}
			return nil, err
		}
	}
}

// Close releases the UART driver.
func (r *Reader) Close() error {
	if r == nil || !r.open {
		return esperr.Wrap("radar: close", ErrInvalidArg)
	}
	r.open = false
	return uart.Deinit(uart.Port(r.cfg.Port))
}
