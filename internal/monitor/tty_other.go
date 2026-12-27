//go:build !darwin && !linux && !windows

package monitor

import (
	"io"
	"os"
)

func openInteractiveTTY() (io.ReadCloser, error) {
	return io.NopCloser(os.Stdin), nil
}
