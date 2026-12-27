//go:build windows

package monitor

import (
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	monKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode     = monKernel32.NewProc("GetConsoleMode")
	procSetConsoleMode     = monKernel32.NewProc("SetConsoleMode")
	procWaitForSingleObj   = monKernel32.NewProc("WaitForSingleObject")
	procGetNumberOfInputEv = monKernel32.NewProc("GetNumberOfConsoleInputEvents")
)

const (
	winEnableProcessedInput uint32 = 0x0001
	winEnableLineInput      uint32 = 0x0002
	winEnableEchoInput      uint32 = 0x0004
	winWaitObject0                 = 0x00000000
	winWaitTimeout                 = 0x00000102
)

type windowsTTY struct {
	mu      sync.Mutex
	handle  syscall.Handle
	isCon   bool
	orig    uint32
	restore bool
	closed  atomic.Bool
}

func openInteractiveTTY() (io.ReadCloser, error) {
	h := syscall.Handle(os.Stdin.Fd())
	tty := &windowsTTY{handle: h}
	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&mode))); r != 0 {
		tty.isCon = true
		tty.orig = mode
		raw := (mode &^ (winEnableLineInput | winEnableEchoInput)) | winEnableProcessedInput
		if r2, _, _ := procSetConsoleMode.Call(uintptr(h), uintptr(raw)); r2 != 0 {
			tty.restore = true
		}
	}
	return tty, nil
}

func (t *windowsTTY) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	for {
		if t.closed.Load() {
			return 0, io.EOF
		}
		if t.isCon {
			r, _, _ := procWaitForSingleObj.Call(uintptr(t.handle), 100)
			if r == winWaitTimeout {
				continue
			}
			if r != winWaitObject0 {
				if t.closed.Load() {
					return 0, io.EOF
				}
				return 0, io.EOF
			}
			var count uint32
			if ok, _, _ := procGetNumberOfInputEv.Call(uintptr(t.handle), uintptr(unsafe.Pointer(&count))); ok != 0 && count == 0 {
				continue
			}
		}
		t.mu.Lock()
		h := t.handle
		if t.closed.Load() || h == syscall.InvalidHandle {
			t.mu.Unlock()
			return 0, io.EOF
		}
		var done uint32
		err := syscall.ReadFile(h, buf, &done, nil)
		t.mu.Unlock()
		if err != nil {
			if t.closed.Load() {
				return 0, io.EOF
			}
			return int(done), err
		}
		if done > 0 {
			return int(done), nil
		}
		if !t.isCon {
			return 0, io.EOF
		}
	}
}

func (t *windowsTTY) Close() error {
	if t.closed.Swap(true) {
		return nil
	}
	t.mu.Lock()
	h := t.handle
	restore := t.restore
	orig := t.orig
	t.mu.Unlock()

	if restore && h != syscall.InvalidHandle {
		_, _, _ = procSetConsoleMode.Call(uintptr(h), uintptr(orig))
	}
	return nil
}
