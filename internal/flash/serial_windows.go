//go:build windows

package flash

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	kernel32DLL        = syscall.NewLazyDLL("kernel32.dll")
	procCreateFileW    = kernel32DLL.NewProc("CreateFileW")
	procGetCommState   = kernel32DLL.NewProc("GetCommState")
	procSetCommState   = kernel32DLL.NewProc("SetCommState")
	procSetCommTimeout = kernel32DLL.NewProc("SetCommTimeouts")
	procEscapeCommFunc = kernel32DLL.NewProc("EscapeCommFunction")
	procPurgeComm      = kernel32DLL.NewProc("PurgeComm")
	procSetupComm      = kernel32DLL.NewProc("SetupComm")

	advapi32DLL          = syscall.NewLazyDLL("advapi32.dll")
	procRegEnumValueW    = advapi32DLL.NewProc("RegEnumValueW")
	procRegEnumKeyExW    = advapi32DLL.NewProc("RegEnumKeyExW")
	procRegQueryValueExW = advapi32DLL.NewProc("RegQueryValueExW")
)

const (
	winGenericRead         = 0x80000000
	winGenericWrite        = 0x40000000
	winOpenExisting        = 3
	winFileAttributeNormal = 0x80

	winSetRTS = 3
	winClrRTS = 4
	winSetDTR = 5
	winClrDTR = 6

	winPurgeTXAbort = 0x0001
	winPurgeRXAbort = 0x0002
	winPurgeTXClear = 0x0004
	winPurgeRXClear = 0x0008

	winNoParity    = 0
	winOddParity   = 1
	winEvenParity  = 2
	winOneStopBit  = 0
	winTwoStopBits = 2

	// DCB bitfield masks from Win32 <winbase.h>.
	winDCBFBinary       uint32 = 1 << 0
	winDCBFParity       uint32 = 1 << 1
	winDCBFOutxCtsFlow  uint32 = 1 << 2
	winDCBFOutxDsrFlow  uint32 = 1 << 3
	winDCBFDtrMask      uint32 = 3 << 4
	winDCBFDtrEnable    uint32 = 1 << 4
	winDCBFDsrSens      uint32 = 1 << 6
	winDCBFOutX         uint32 = 1 << 8
	winDCBFInX          uint32 = 1 << 9
	winDCBFRtsMask      uint32 = 3 << 12
	winDCBFRtsEnable    uint32 = 1 << 12
	winDCBFAbortOnError uint32 = 1 << 14

	winErrFileNotFound   syscall.Errno = 2
	winErrPathNotFound   syscall.Errno = 3
	winErrAccessDenied   syscall.Errno = 5
	winErrGenFailure     syscall.Errno = 31
	winErrSharingViol    syscall.Errno = 32
	winErrInvalidName    syscall.Errno = 123
	winErrNoMoreItems    uintptr       = 259
	winErrMoreData       uintptr       = 234
	winRegSZ             uint32        = 1
	winRegExpandSZ       uint32        = 2
	winKeyEnumerateSub   uint32        = 0x0008
	winKeyQueryValue     uint32        = 0x0001
	winKeyRead           uint32        = 0x20019
	winCommQueueBufBytes uintptr       = 4096
)

// winDCB matches the Win32 DCB structure (28 bytes).
type winDCB struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	WReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   byte
	Parity     byte
	StopBits   byte
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	WReserved1 uint16
}

// winCommTimeouts matches the Win32 COMMTIMEOUTS structure (20 bytes).
type winCommTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

type windowsSerialPort struct {
	mu     sync.Mutex
	handle syscall.Handle
	closed atomic.Bool
}

func openSerial(name string, mode SerialMode) (SerialPort, error) {
	mode = mode.withDefaults()
	devPath := normalizeWindowsPortPath(name)
	pathPtr, err := syscall.UTF16PtrFromString(devPath)
	if err != nil {
		return nil, &PortError{Code: PortErrorInvalidSerialPort, Err: err}
	}

	r1, _, callErr := procCreateFileW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		winGenericRead|winGenericWrite,
		0,
		0,
		winOpenExisting,
		winFileAttributeNormal,
		0,
	)
	h := syscall.Handle(r1)
	if h == syscall.InvalidHandle {
		return nil, classifyWindowsPortError(callErr)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = syscall.CloseHandle(h)
		}
	}()

	_, _, _ = procSetupComm.Call(uintptr(h), winCommQueueBufBytes, winCommQueueBufBytes)

	var dcb winDCB
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	if r, _, e := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb))); r == 0 {
		return nil, fmt.Errorf("GetCommState: %w", classifyWindowsPortError(e))
	}

	dcb.BaudRate = uint32(mode.BaudRate)
	dcb.ByteSize = byte(mode.DataBits)
	dcb.Flags &^= winDCBFParity | winDCBFOutxCtsFlow | winDCBFOutxDsrFlow |
		winDCBFDtrMask | winDCBFDsrSens | winDCBFOutX | winDCBFInX |
		winDCBFRtsMask | winDCBFAbortOnError
	dcb.Flags |= winDCBFBinary | winDCBFDtrEnable | winDCBFRtsEnable

	switch mode.Parity {
	case NoParity:
		dcb.Parity = winNoParity
	case OddParity:
		dcb.Parity = winOddParity
		dcb.Flags |= winDCBFParity
	case EvenParity:
		dcb.Parity = winEvenParity
		dcb.Flags |= winDCBFParity
	default:
		return nil, fmt.Errorf("flash: unsupported parity %d", mode.Parity)
	}

	switch mode.StopBits {
	case OneStopBit:
		dcb.StopBits = winOneStopBit
	case TwoStopBits:
		dcb.StopBits = winTwoStopBits
	default:
		return nil, fmt.Errorf("flash: unsupported stop bits %d", mode.StopBits)
	}

	if r, _, e := procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb))); r == 0 {
		return nil, fmt.Errorf("SetCommState: %w", classifyWindowsPortError(e))
	}

	timeouts := winCommTimeouts{
		ReadIntervalTimeout:         50,
		ReadTotalTimeoutMultiplier:  0,
		ReadTotalTimeoutConstant:    100,
		WriteTotalTimeoutMultiplier: 0,
		WriteTotalTimeoutConstant:   1000,
	}
	if r, _, e := procSetCommTimeout.Call(uintptr(h), uintptr(unsafe.Pointer(&timeouts))); r == 0 {
		return nil, fmt.Errorf("SetCommTimeouts: %w", classifyWindowsPortError(e))
	}

	_, _, _ = procPurgeComm.Call(uintptr(h), winPurgeRXClear|winPurgeTXClear)

	cleanup = false
	return &windowsSerialPort{handle: h}, nil
}

func (p *windowsSerialPort) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	for {
		if p.closed.Load() {
			return 0, io.EOF
		}
		p.mu.Lock()
		h := p.handle
		if h == syscall.InvalidHandle {
			p.mu.Unlock()
			return 0, io.EOF
		}
		var done uint32
		err := syscall.ReadFile(h, buf, &done, nil)
		p.mu.Unlock()
		if err != nil {
			if p.closed.Load() {
				return 0, io.EOF
			}
			return int(done), classifyWindowsPortError(err)
		}
		if done > 0 {
			return int(done), nil
		}
		// Read timeout expired with 0 bytes; loop until bytes arrive or closed.
	}
}

func (p *windowsSerialPort) Write(buf []byte) (int, error) {
	if p.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	total := 0
	for total < len(buf) {
		p.mu.Lock()
		h := p.handle
		if h == syscall.InvalidHandle {
			p.mu.Unlock()
			return total, io.ErrClosedPipe
		}
		var done uint32
		err := syscall.WriteFile(h, buf[total:], &done, nil)
		p.mu.Unlock()
		total += int(done)
		if err != nil {
			return total, classifyWindowsPortError(err)
		}
		if done == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (p *windowsSerialPort) SetDTR(dtr bool) error {
	fn := uintptr(winClrDTR)
	if dtr {
		fn = uintptr(winSetDTR)
	}
	return p.escapeComm(fn)
}

func (p *windowsSerialPort) SetRTS(rts bool) error {
	fn := uintptr(winClrRTS)
	if rts {
		fn = uintptr(winSetRTS)
	}
	return p.escapeComm(fn)
}

func (p *windowsSerialPort) escapeComm(fn uintptr) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handle == syscall.InvalidHandle {
		return io.ErrClosedPipe
	}
	if r, _, e := procEscapeCommFunc.Call(uintptr(p.handle), fn); r == 0 {
		return classifyWindowsPortError(e)
	}
	return nil
}

func (p *windowsSerialPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.mu.Lock()
	h := p.handle
	p.handle = syscall.InvalidHandle
	p.mu.Unlock()
	if h != syscall.InvalidHandle {
		_, _, _ = procPurgeComm.Call(uintptr(h), winPurgeRXAbort|winPurgeTXAbort)
		return syscall.CloseHandle(h)
	}
	return nil
}

func classifyWindowsPortError(err error) error {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err
	}
	switch errno {
	case winErrFileNotFound, winErrPathNotFound, winErrGenFailure, winErrInvalidName:
		return &PortError{Code: PortErrorInvalidSerialPort, Err: err}
	case winErrSharingViol:
		return &PortError{Code: PortErrorPortBusy, Err: err}
	case winErrAccessDenied:
		return &PortError{Code: PortErrorPermissionDenied, Err: err}
	default:
		return err
	}
}

func listSerialPorts() ([]PortInfo, error) {
	comPorts, err := enumWindowsSerialCommRegistry()
	if err != nil {
		return nil, err
	}
	if len(comPorts) == 0 {
		return nil, nil
	}
	usbMeta := enumWindowsUSBSerialRegistry()
	ports := make([]PortInfo, 0, len(comPorts))
	for _, com := range comPorts {
		key := strings.ToUpper(com)
		if info, ok := usbMeta[key]; ok {
			info.Name = com
			ports = append(ports, info)
			continue
		}
		ports = append(ports, PortInfo{Name: com})
	}
	sortPorts(ports)
	return ports, nil
}

func enumWindowsSerialCommRegistry() ([]string, error) {
	subkey, err := syscall.UTF16PtrFromString(`HARDWARE\DEVICEMAP\SERIALCOMM`)
	if err != nil {
		return nil, err
	}
	var hKey syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, subkey, 0, winKeyRead, &hKey); err != nil {
		// No active serial ports when SERIALCOMM does not exist.
		if errors.Is(err, winErrFileNotFound) {
			return nil, nil
		}
		return nil, err
	}
	defer syscall.RegCloseKey(hKey)

	var ports []string
	seen := make(map[string]bool)
	nameBuf := make([]uint16, 256)
	dataBuf := make([]uint16, 256)
	for idx := uint32(0); ; idx++ {
		nameLen := uint32(len(nameBuf))
		dataBytes := uint32(len(dataBuf) * 2)
		var valType uint32
		r1, _, _ := procRegEnumValueW.Call(
			uintptr(hKey),
			uintptr(idx),
			uintptr(unsafe.Pointer(&nameBuf[0])),
			uintptr(unsafe.Pointer(&nameLen)),
			0,
			uintptr(unsafe.Pointer(&valType)),
			uintptr(unsafe.Pointer(&dataBuf[0])),
			uintptr(unsafe.Pointer(&dataBytes)),
		)
		if r1 == winErrNoMoreItems {
			break
		}
		if r1 == winErrMoreData {
			continue
		}
		if r1 != 0 {
			break
		}
		if valType != winRegSZ && valType != winRegExpandSZ {
			continue
		}
		val := strings.TrimSpace(syscall.UTF16ToString(dataBuf[:dataBytes/2]))
		if val == "" {
			continue
		}
		upper := strings.ToUpper(val)
		if !seen[upper] {
			seen[upper] = true
			ports = append(ports, val)
		}
	}
	return ports, nil
}

func enumWindowsUSBSerialRegistry() map[string]PortInfo {
	out := make(map[string]PortInfo)
	for _, enumRoot := range []string{
		`SYSTEM\CurrentControlSet\Enum\USB`,
		`SYSTEM\CurrentControlSet\Enum\FTDIBUS`,
	} {
		enumWindowsUSBRegistryTree(enumRoot, out)
	}
	return out
}

func enumWindowsUSBRegistryTree(enumRoot string, out map[string]PortInfo) {
	rootPath, err := syscall.UTF16PtrFromString(enumRoot)
	if err != nil {
		return
	}
	var usbKey syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, rootPath, 0, winKeyEnumerateSub|winKeyQueryValue, &usbKey); err != nil {
		return
	}
	defer syscall.RegCloseKey(usbKey)

	for _, devKeyName := range regEnumSubKeys(usbKey) {
		vid, pid, ok := parseWindowsUSBDeviceID(devKeyName)
		if !ok {
			continue
		}
		devPathPtr, err := syscall.UTF16PtrFromString(devKeyName)
		if err != nil {
			continue
		}
		var devKey syscall.Handle
		if err := syscall.RegOpenKeyEx(usbKey, devPathPtr, 0, winKeyEnumerateSub|winKeyQueryValue, &devKey); err != nil {
			continue
		}
		for _, instName := range regEnumSubKeys(devKey) {
			instPtr, err := syscall.UTF16PtrFromString(instName)
			if err != nil {
				continue
			}
			var instKey syscall.Handle
			if err := syscall.RegOpenKeyEx(devKey, instPtr, 0, winKeyRead, &instKey); err != nil {
				continue
			}
			portName := regReadChildString(instKey, "Device Parameters", "PortName")
			if portName != "" {
				product := regReadString(instKey, "FriendlyName")
				if product == "" {
					product = regReadString(instKey, "DeviceDesc")
				}
				out[strings.ToUpper(portName)] = PortInfo{
					Name:         portName,
					IsUSB:        true,
					VID:          vid,
					PID:          pid,
					SerialNumber: instName,
					Product:      product,
				}
			}
			_ = syscall.RegCloseKey(instKey)
		}
		_ = syscall.RegCloseKey(devKey)
	}
}

func regEnumSubKeys(hKey syscall.Handle) []string {
	var names []string
	buf := make([]uint16, 256)
	for idx := uint32(0); ; idx++ {
		n := uint32(len(buf))
		r1, _, _ := procRegEnumKeyExW.Call(
			uintptr(hKey),
			uintptr(idx),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&n)),
			0, 0, 0, 0,
		)
		if r1 == winErrNoMoreItems {
			break
		}
		if r1 != 0 {
			continue
		}
		names = append(names, syscall.UTF16ToString(buf[:n]))
	}
	return names
}

func regReadChildString(parent syscall.Handle, subkey, valueName string) string {
	subPtr, err := syscall.UTF16PtrFromString(subkey)
	if err != nil {
		return ""
	}
	var child syscall.Handle
	if err := syscall.RegOpenKeyEx(parent, subPtr, 0, winKeyQueryValue, &child); err != nil {
		return ""
	}
	defer syscall.RegCloseKey(child)
	return regReadString(child, valueName)
}

func regReadString(hKey syscall.Handle, valueName string) string {
	valPtr, err := syscall.UTF16PtrFromString(valueName)
	if err != nil {
		return ""
	}
	var valType uint32
	buf := make([]uint16, 256)
	nBytes := uint32(len(buf) * 2)
	r1, _, _ := procRegQueryValueExW.Call(
		uintptr(hKey),
		uintptr(unsafe.Pointer(valPtr)),
		0,
		uintptr(unsafe.Pointer(&valType)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&nBytes)),
	)
	if r1 != 0 || (valType != winRegSZ && valType != winRegExpandSZ) || nBytes < 2 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf[:nBytes/2]))
}
