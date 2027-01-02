//go:build !(llgo && baremetal && (esp32c3 || esp32s3 || esp32s31))

package radar

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Open reports ErrUnsupported on host builds; Parser remains available for
// host tests and offline decoding.
func Open(cfg Config) (*Reader, error) {
	_ = cfg
	return nil, esperr.Wrap("radar: open", ErrUnsupported)
}

// Read reports ErrUnsupported on host builds.
func (r *Reader) Read(timeoutMs int) ([]Target, error) {
	_ = timeoutMs
	return nil, esperr.Wrap("radar: read", ErrUnsupported)
}

// Close reports ErrUnsupported on host builds.
func (r *Reader) Close() error { return esperr.Wrap("radar: close", ErrUnsupported) }
