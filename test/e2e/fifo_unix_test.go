//go:build unix

package e2e

import "syscall"

func makeTestFIFO(path string) error {
	return syscall.Mkfifo(path, 0o600)
}
