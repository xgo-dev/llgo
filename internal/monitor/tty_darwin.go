//go:build darwin

package monitor

import (
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

type darwinTTY struct {
	mu      sync.Mutex
	fd      int
	ownsFD  bool
	isTTY   bool
	orig    syscall.Termios
	closed  atomic.Bool
	restore bool
}

func openInteractiveTTY() (io.ReadCloser, error) {
	fd, err := syscall.Open("/dev/tty", syscall.O_RDONLY, 0)
	ownsFD := true
	if err != nil {
		fd = int(os.Stdin.Fd())
		ownsFD = false
	}

	tty := &darwinTTY{
		fd:     fd,
		ownsFD: ownsFD,
	}

	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGETA, uintptr(unsafe.Pointer(&orig))); errno == 0 {
		tty.isTTY = true
		tty.orig = orig
		raw := orig
		// Disable canonical buffering and local echo while preserving ISIG
		// so Ctrl-C continues to deliver SIGINT cleanly.
		raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ECHOE | syscall.ECHONL
		raw.Cc[syscall.VMIN] = 0
		raw.Cc[syscall.VTIME] = 1
		if _, _, setErr := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSETA, uintptr(unsafe.Pointer(&raw))); setErr == 0 {
			tty.restore = true
		}
	}
	return tty, nil
}

func (t *darwinTTY) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	for {
		if t.closed.Load() {
			return 0, io.EOF
		}
		t.mu.Lock()
		fd := t.fd
		if fd < 0 {
			t.mu.Unlock()
			return 0, io.EOF
		}
		n, err := syscall.Read(fd, buf)
		t.mu.Unlock()
		if err != nil {
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				if t.closed.Load() {
					return 0, io.EOF
				}
				continue
			}
			if t.closed.Load() {
				return 0, io.EOF
			}
			return 0, err
		}
		if n > 0 {
			return n, nil
		}
		if !t.isTTY {
			return 0, io.EOF
		}
	}
}

func (t *darwinTTY) Close() error {
	if t.closed.Swap(true) {
		return nil
	}
	t.mu.Lock()
	fd := t.fd
	t.fd = -1
	restore := t.restore
	orig := t.orig
	owns := t.ownsFD
	t.mu.Unlock()

	if fd >= 0 && restore {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSETA, uintptr(unsafe.Pointer(&orig)))
	}
	if fd >= 0 && owns {
		return syscall.Close(fd)
	}
	return nil
}
