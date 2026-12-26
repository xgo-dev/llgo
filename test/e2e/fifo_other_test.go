//go:build !unix

package e2e

import "errors"

func makeTestFIFO(path string) error {
	_ = path
	return errors.New("fifo unsupported on non-unix")
}
