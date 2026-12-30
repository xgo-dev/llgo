//go:build windows

package sched_test

import (
	"os"
	"syscall"
	"time"
)

var kernel32Sleep = syscall.NewLazyDLL("kernel32.dll").NewProc("Sleep")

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
	ms := uintptr(d / time.Millisecond)
	if ms == 0 {
		ms = 1
	}
	_, _, _ = kernel32Sleep.Call(ms)
}

func zeroByteSyscallRead() {
	_ = syscall.Getpid()
}

func blockingPipeRead(r *os.File, buf []byte) (int, error) {
	return r.Read(buf)
}
