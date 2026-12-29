//go:build unix && !linux && !darwin

package sched_test

import (
	"os"
	"syscall"
	"time"
)

func gettid() int {
	return 0
}

func tidExists(tid int) (exists, supported bool, err error) {
	return false, false, nil
}

func getcwd() (string, error) {
	return "", nil
}

func unshareFs() error {
	return nil
}

func chdir(path string) error {
	return nil
}

func shortBlockingSyscall(d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		_ = syscall.Getpid()
	}
}

func zeroByteSyscallRead() {
	var buf [1]byte
	_, _ = syscall.Read(0, buf[0:0])
}

func blockingPipeRead(r *os.File, buf []byte) (int, error) {
	return syscall.Read(int(r.Fd()), buf)
}
