//go:build unix

package dag_test

import "syscall"

func makeTestFIFO(path string) error {
	return syscall.Mkfifo(path, 0o600)
}
