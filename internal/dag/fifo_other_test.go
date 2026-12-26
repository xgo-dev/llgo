//go:build !unix

package dag_test

import "errors"

func makeTestFIFO(path string) error {
	_ = path
	return errors.New("fifo unsupported on non-unix")
}
