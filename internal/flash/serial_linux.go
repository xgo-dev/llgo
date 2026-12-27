//go:build linux

package flash

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	// Linux termios bitmasks consistent across x86, ARM, ARM64, and RISC-V.
	linuxCBAUD   uint32 = 0x100f
	linuxBOTHER  uint32 = 0x1000
	linuxCRTSCTS uint32 = 0x80000000

	// Linux TCGETS2 / TCSETS2 ioctls for arbitrary baud rates (struct termios2).
	linuxTCGETS2 uintptr = 0x802c542a
	linuxTCSETS2 uintptr = 0x402c542b
)

type linuxTermios2 struct {
	Iflag  uint32
	Oflag  uint32
	Cflag  uint32
	Lflag  uint32
	Line   uint8
	Cc     [19]uint8
	Ispeed uint32
	Ospeed uint32
}

type linuxSerialPort struct {
	mu     sync.Mutex
	fd     int
	closed atomic.Bool
}

var linuxBaudTable = map[int]uint32{
	50:      syscall.B50,
	75:      syscall.B75,
	110:     syscall.B110,
	134:     syscall.B134,
	150:     syscall.B150,
	200:     syscall.B200,
	300:     syscall.B300,
	600:     syscall.B600,
	1200:    syscall.B1200,
	1800:    syscall.B1800,
	2400:    syscall.B2400,
	4800:    syscall.B4800,
	9600:    syscall.B9600,
	19200:   syscall.B19200,
	38400:   syscall.B38400,
	57600:   syscall.B57600,
	115200:  syscall.B115200,
	230400:  syscall.B230400,
	460800:  syscall.B460800,
	500000:  syscall.B500000,
	576000:  syscall.B576000,
	921600:  syscall.B921600,
	1000000: syscall.B1000000,
	1152000: syscall.B1152000,
	1500000: syscall.B1500000,
	2000000: syscall.B2000000,
	2500000: syscall.B2500000,
	3000000: syscall.B3000000,
	3500000: syscall.B3500000,
	4000000: syscall.B4000000,
}

func openSerial(name string, mode SerialMode) (SerialPort, error) {
	mode = mode.withDefaults()
	fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, classifyLinuxPortError(err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = syscall.Close(fd)
		}
	}()

	if err := configureLinuxTermios(fd, mode); err != nil {
		return nil, err
	}

	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	if errno != 0 {
		return nil, errno
	}
	_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFL, flags&^uintptr(syscall.O_NONBLOCK))
	if errno != 0 {
		return nil, errno
	}

	cleanup = false
	return &linuxSerialPort{fd: fd}, nil
}

func applyLinuxFlags(iflag, oflag, cflag, lflag *uint32, mode SerialMode) error {
	*iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF | syscall.IXANY
	*oflag &^= syscall.OPOST
	*lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	*cflag &^= syscall.CSIZE | syscall.PARENB | syscall.PARODD | syscall.CSTOPB | linuxCRTSCTS
	*cflag |= syscall.CREAD | syscall.CLOCAL

	switch mode.DataBits {
	case 5:
		*cflag |= syscall.CS5
	case 6:
		*cflag |= syscall.CS6
	case 7:
		*cflag |= syscall.CS7
	case 8:
		*cflag |= syscall.CS8
	default:
		return fmt.Errorf("flash: unsupported data bits %d", mode.DataBits)
	}

	switch mode.Parity {
	case NoParity:
	case OddParity:
		*cflag |= syscall.PARENB | syscall.PARODD
	case EvenParity:
		*cflag |= syscall.PARENB
	default:
		return fmt.Errorf("flash: unsupported parity %d", mode.Parity)
	}

	switch mode.StopBits {
	case OneStopBit:
	case TwoStopBits:
		*cflag |= syscall.CSTOPB
	default:
		return fmt.Errorf("flash: unsupported stop bits %d", mode.StopBits)
	}
	return nil
}

func configureLinuxTermios(fd int, mode SerialMode) error {
	if baudConst, ok := linuxBaudTable[mode.BaudRate]; ok {
		var t syscall.Termios
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
			return fmt.Errorf("TCGETS: %w", errno)
		}
		if err := applyLinuxFlags(&t.Iflag, &t.Oflag, &t.Cflag, &t.Lflag, mode); err != nil {
			return err
		}
		t.Cflag &^= linuxCBAUD
		t.Cflag |= baudConst
		t.Ispeed = baudConst
		t.Ospeed = baudConst
		t.Cc[syscall.VMIN] = 0
		t.Cc[syscall.VTIME] = 1
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
			return fmt.Errorf("TCSETS: %w", errno)
		}
		return nil
	}

	// Custom baud rate (for example 74880 on ESP8266) via TCGETS2/TCSETS2.
	var t2 linuxTermios2
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), linuxTCGETS2, uintptr(unsafe.Pointer(&t2))); errno != 0 {
		return fmt.Errorf("TCGETS2: %w", errno)
	}
	if err := applyLinuxFlags(&t2.Iflag, &t2.Oflag, &t2.Cflag, &t2.Lflag, mode); err != nil {
		return err
	}
	t2.Cflag &^= linuxCBAUD
	t2.Cflag |= linuxBOTHER
	t2.Ispeed = uint32(mode.BaudRate)
	t2.Ospeed = uint32(mode.BaudRate)
	t2.Cc[syscall.VMIN] = 0
	t2.Cc[syscall.VTIME] = 1
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), linuxTCSETS2, uintptr(unsafe.Pointer(&t2))); errno != 0 {
		return fmt.Errorf("TCSETS2(%d): %w", mode.BaudRate, errno)
	}
	return nil
}

func (p *linuxSerialPort) Read(buf []byte) (int, error) {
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
	}
}

func (p *linuxSerialPort) Write(buf []byte) (int, error) {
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

func (p *linuxSerialPort) SetDTR(dtr bool) error {
	return p.setModemBit(syscall.TIOCM_DTR, dtr)
}

func (p *linuxSerialPort) SetRTS(rts bool) error {
	return p.setModemBit(syscall.TIOCM_RTS, rts)
}

func (p *linuxSerialPort) setModemBit(bit int32, assert bool) error {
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
		return classifyLinuxPortError(errno)
	}
	return nil
}

func (p *linuxSerialPort) Close() error {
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

func classifyLinuxPortError(err error) error {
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
	return discoverLinuxSysfsPorts("/sys/class/tty", "/dev")
}
