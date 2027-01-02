//go:build !(llgo && baremetal && (esp32c3 || esp32s3 || esp32s31))

package ml307

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Open reports ErrUnsupported on host builds.  Host tests construct Modem
// with New and a fake Link/Control.
func Open(cfg Config) (*Modem, error) {
	_ = cfg
	return nil, esperr.Wrap("ml307: open", ErrUnsupported)
}
