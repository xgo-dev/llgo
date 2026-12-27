//go:build darwin

package flash

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	// Darwin IOSSIOSPEED ioctl (_IOW('T', 2, speed_t)) for 64-bit Darwin.
	darwinIOSSIOSPEED uintptr = 0x80085402
	// Hardware flow control flags from macOS <sys/termios.h>.
	darwinCCTS_OFLOW uint64 = 0x00010000
	darwinCRTS_IFLOW uint64 = 0x00020000
)

type darwinSerialPort struct {
	mu     sync.Mutex
	fd     int
	closed atomic.Bool
}

func openSerial(name string, mode SerialMode) (SerialPort, error) {
	mode = mode.withDefaults()
	fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, classifyUnixPortError(err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = syscall.Close(fd)
		}
	}()

	if err := configureDarwinTermios(fd, mode); err != nil {
		return nil, err
	}

	// Clear O_NONBLOCK now that the TTY is opened with CLOCAL and VMIN=0, VTIME=1.
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	if errno != 0 {
		return nil, errno
	}
	_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFL, flags&^uintptr(syscall.O_NONBLOCK))
	if errno != 0 {
		return nil, errno
	}

	cleanup = false
	return &darwinSerialPort{fd: fd}, nil
}

func configureDarwinTermios(fd int, mode SerialMode) error {
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGETA, uintptr(unsafe.Pointer(&t))); errno != 0 {
		return fmt.Errorf("TIOCGETA: %w", errno)
	}

	// Raw 8N1-style baseline with no echo, canonical processing, or flow control.
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF | syscall.IXANY
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB | syscall.PARODD | syscall.CSTOPB | darwinCCTS_OFLOW | darwinCRTS_IFLOW
	t.Cflag |= syscall.CREAD | syscall.CLOCAL

	switch mode.DataBits {
	case 5:
		t.Cflag |= syscall.CS5
	case 6:
		t.Cflag |= syscall.CS6
	case 7:
		t.Cflag |= syscall.CS7
	case 8:
		t.Cflag |= syscall.CS8
	default:
		return fmt.Errorf("flash: unsupported data bits %d", mode.DataBits)
	}

	switch mode.Parity {
	case NoParity:
	case OddParity:
		t.Cflag |= syscall.PARENB | syscall.PARODD
	case EvenParity:
		t.Cflag |= syscall.PARENB
	default:
		return fmt.Errorf("flash: unsupported parity %d", mode.Parity)
	}

	switch mode.StopBits {
	case OneStopBit:
	case TwoStopBits:
		t.Cflag |= syscall.CSTOPB
	default:
		return fmt.Errorf("flash: unsupported stop bits %d", mode.StopBits)
	}

	// VMIN=0, VTIME=1 gives a 100ms read timeout so Close() unblocks readers
	// promptly without busy-spinning.
	t.Cc[syscall.VMIN] = 0
	t.Cc[syscall.VTIME] = 1

	useCustomSpeed := false
	if mode.BaudRate <= 230400 {
		t.Ispeed = uint64(mode.BaudRate)
		t.Ospeed = uint64(mode.BaudRate)
	} else {
		t.Ispeed = syscall.B9600
		t.Ospeed = syscall.B9600
		useCustomSpeed = true
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSETA, uintptr(unsafe.Pointer(&t))); errno != 0 {
		if !useCustomSpeed {
			// Fall back to B9600 + IOSSIOSPEED for non-standard rates <= 230400 (e.g. 74880).
			t.Ispeed = syscall.B9600
			t.Ospeed = syscall.B9600
			if _, _, e2 := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSETA, uintptr(unsafe.Pointer(&t))); e2 != 0 {
				return fmt.Errorf("TIOCSETA: %w", e2)
			}
			useCustomSpeed = true
		} else {
			return fmt.Errorf("TIOCSETA: %w", errno)
		}
	}

	if useCustomSpeed {
		speed := uint64(mode.BaudRate)
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), darwinIOSSIOSPEED, uintptr(unsafe.Pointer(&speed))); errno != 0 {
			return fmt.Errorf("IOSSIOSPEED(%d): %w", mode.BaudRate, errno)
		}
	}
	return nil
}

func (p *darwinSerialPort) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	for {
		if p.closed.Load() {
			return 0, io.EOF
		}
		p.mu.Lock()
		fd := p.fd
		if fd < 0 {
			p.mu.Unlock()
			return 0, io.EOF
		}
		n, err := syscall.Read(fd, buf)
		p.mu.Unlock()
		if err != nil {
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				if p.closed.Load() {
					return 0, io.EOF
				}
				continue
			}
			if p.closed.Load() {
				return 0, io.EOF
			}
			return 0, err
		}
		if n > 0 {
			return n, nil
		}
		// n == 0 means the 100ms VTIME read timeout expired; loop unless closed.
	}
}

func (p *darwinSerialPort) Write(buf []byte) (int, error) {
	if p.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	total := 0
	for total < len(buf) {
		p.mu.Lock()
		fd := p.fd
		if fd < 0 {
			p.mu.Unlock()
			return total, io.ErrClosedPipe
		}
		n, err := syscall.Write(fd, buf[total:])
		p.mu.Unlock()
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (p *darwinSerialPort) SetDTR(dtr bool) error {
	return p.setModemBit(syscall.TIOCM_DTR, dtr)
}

func (p *darwinSerialPort) SetRTS(rts bool) error {
	return p.setModemBit(syscall.TIOCM_RTS, rts)
}

func (p *darwinSerialPort) setModemBit(bit int32, assert bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd < 0 {
		return io.ErrClosedPipe
	}
	req := uintptr(syscall.TIOCMBIC)
	if assert {
		req = uintptr(syscall.TIOCMBIS)
	}
	bits := bit
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(p.fd), req, uintptr(unsafe.Pointer(&bits))); errno != 0 {
		return classifyUnixPortError(errno)
	}
	return nil
}

func (p *darwinSerialPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.mu.Lock()
	fd := p.fd
	p.fd = -1
	p.mu.Unlock()
	if fd >= 0 {
		return syscall.Close(fd)
	}
	return nil
}

func classifyUnixPortError(err error) error {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENXIO), errors.Is(err, syscall.ENODEV):
		return &PortError{Code: PortErrorInvalidSerialPort, Err: err}
	case errors.Is(err, syscall.EBUSY):
		return &PortError{Code: PortErrorPortBusy, Err: err}
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return &PortError{Code: PortErrorPermissionDenied, Err: err}
	default:
		return err
	}
}

func listSerialPorts() ([]PortInfo, error) {
	byName := make(map[string]PortInfo)

	// Query IOKit USB tree in XML plist format for VID/PID metadata.
	ioregOK := false
	for _, cls := range []string{"IOUSBHostDevice", "IOUSBDevice"} {
		out, err := exec.Command("ioreg", "-a", "-r", "-c", cls).Output()
		if err != nil {
			continue
		}
		ioregOK = true
		usbPorts, perr := parseDarwinIORegPlist(out)
		if perr != nil {
			continue
		}
		for _, p := range usbPorts {
			byName[p.Name] = p
		}
		if len(byName) > 0 {
			break
		}
	}

	if matches, err := filepath.Glob("/dev/cu.*"); err == nil {
		for _, path := range matches {
			if _, exists := byName[path]; exists {
				continue
			}
			info := PortInfo{Name: path}
			if !ioregOK && isLikelyDarwinUSBSerialName(path) {
				info.IsUSB = true
			}
			byName[path] = info
		}
	}

	ports := make([]PortInfo, 0, len(byName))
	for _, p := range byName {
		ports = append(ports, p)
	}
	sortPorts(ports)
	return ports, nil
}
