//go:build !llgo || !baremetal

// Host coverage tests that drive i2c.go through a scripted backend: the
// bindings in i2c_stub.go are package-level variables, so each test swaps
// in a fake driver, checks the arguments that cross the boundary and the
// error mapping on the way back.
package i2c

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, target *T, fake T) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}

type fakeDriver struct {
	newBusRet int32
	newBusArg struct {
		sda, scl int32
		handle   uintptr
	}

	addRet int32
	addArg struct {
		bus    uintptr
		addr   uint32
		speed  uint32
		handle uintptr
	}

	txRet int32
	txArg struct {
		dev  uintptr
		data []byte
		to   int32
	}
	rxRet int32
	rxArg struct {
		dev  uintptr
		data []byte
		to   int32
	}
	txrxRet int32
	txrxArg struct {
		dev      uintptr
		write    []byte
		writeLen int32
		read     []byte
		readLen  int32
		to       int32
	}
	probeRet int32
	probeFn  func(addr uint32) int32
	probeArg struct {
		bus uintptr
		to  int32
	}
	rmRet  int32
	rmArg  uintptr
	delRet int32
	delArg uintptr
}

func install(t *testing.T, f *fakeDriver) {
	t.Helper()
	override(t, &newBus, func(handle *uintptr, sda int32, scl int32) int32 {
		f.newBusArg.sda, f.newBusArg.scl = sda, scl
		if f.newBusRet == 0 {
			*handle = 0x100
		}
		f.newBusArg.handle = *handle
		return f.newBusRet
	})
	override(t, &addDevice, func(bus uintptr, handle *uintptr, addr uint32, speedHz uint32) int32 {
		f.addArg.bus, f.addArg.addr, f.addArg.speed = bus, addr, speedHz
		if f.addRet == 0 {
			*handle = 0x200
		}
		f.addArg.handle = *handle
		return f.addRet
	})
	override(t, &transmit, func(dev uintptr, data *uint8, length int32, timeoutMs int32) int32 {
		f.txArg.dev = dev
		f.txArg.to = timeoutMs
		f.txArg.data = append([]byte(nil), unsafeSlice(data, int(length))...)
		return f.txRet
	})
	override(t, &receive, func(dev uintptr, data *uint8, length int32, timeoutMs int32) int32 {
		f.rxArg.dev = dev
		f.rxArg.to = timeoutMs
		f.rxArg.data = append([]byte(nil), unsafeSlice(data, int(length))...)
		if f.rxRet == 0 {
			for i, dst := range unsafe.Slice(data, int(length)) {
				dst = byte(0xA0 + i)
				unsafe.Slice(data, int(length))[i] = dst
			}
		}
		return f.rxRet
	})
	override(t, &transmitReceive, func(dev uintptr, write *uint8, writeLen int32,
		read *uint8, readLen int32, timeoutMs int32) int32 {
		f.txrxArg.dev = dev
		f.txrxArg.writeLen, f.txrxArg.readLen = writeLen, readLen
		f.txrxArg.to = timeoutMs
		f.txrxArg.write = append([]byte(nil), unsafeSlice(write, int(writeLen))...)
		f.txrxArg.read = append([]byte(nil), unsafeSlice(read, int(readLen))...)
		if f.txrxRet == 0 {
			out := unsafe.Slice(read, int(readLen))
			for i := range out {
				out[i] = byte(0xB0 + i)
			}
		}
		return f.txrxRet
	})
	override(t, &probe, func(bus uintptr, addr uint32, timeoutMs int32) int32 {
		f.probeArg.bus = bus
		f.probeArg.to = timeoutMs
		if f.probeFn != nil {
			return f.probeFn(addr)
		}
		return f.probeRet
	})
	override(t, &rmDevice, func(dev uintptr) int32 {
		f.rmArg = dev
		return f.rmRet
	})
	override(t, &delBus, func(bus uintptr) int32 {
		f.delArg = bus
		return f.delRet
	})
}

// unsafeSlice views n bytes starting at p as a slice (n <= 0 yields nil).
func unsafeSlice(p *uint8, n int) []byte {
	if p == nil || n <= 0 {
		return nil
	}
	return unsafe.Slice(p, n)
}

// TestDefaultStubBindings pins the default bodies of the injectable
// bindings: with no fake installed every one of them reports errUnsupported.
func TestDefaultStubBindings(t *testing.T) {
	var h uintptr
	if newBus(&h, 1, 2) != errUnsupported {
		t.Error("newBus default body did not return errUnsupported")
	}
	if addDevice(1, &h, 0x50, 100000) != errUnsupported {
		t.Error("addDevice default body did not return errUnsupported")
	}
	if transmit(1, nil, 0, 0) != errUnsupported {
		t.Error("transmit default body did not return errUnsupported")
	}
	if receive(1, nil, 0, 0) != errUnsupported {
		t.Error("receive default body did not return errUnsupported")
	}
	if transmitReceive(1, nil, 0, nil, 0, 0) != errUnsupported {
		t.Error("transmitReceive default body did not return errUnsupported")
	}
	if probe(1, 0x50, 0) != errUnsupported {
		t.Error("probe default body did not return errUnsupported")
	}
	if rmDevice(1) != errUnsupported {
		t.Error("rmDevice default body did not return errUnsupported")
	}
	if delBus(1) != errUnsupported {
		t.Error("delBus default body did not return errUnsupported")
	}
}

func TestSentinelsAndErrOf(t *testing.T) {
	initSentinels()
	if ErrInvalidArg == nil || ErrTimeout == nil || ErrNotFound == nil || errBusy == nil {
		t.Fatal("initSentinels left a nil sentinel")
	}
	if errOf(0) != nil {
		t.Errorf("errOf(0) = %v", errOf(0))
	}
	if !errors.Is(errOf(errTimeout), ErrTimeout) {
		t.Errorf("errOf(errTimeout) = %v", errOf(errTimeout))
	}
	if !errors.Is(errOf(errNotFound), ErrNotFound) {
		t.Errorf("errOf(errNotFound) = %v", errOf(errNotFound))
	}
	if !errors.Is(errOf(errInvalidState), errBusy) {
		t.Errorf("errOf(errInvalidState) = %v", errOf(errInvalidState))
	}
	err := errOf(0x77)
	if err == nil || esperr.Code(err) != 0x77 {
		t.Errorf("errOf(0x77) = %v", err)
	}
}

func TestNewBusAndDevice(t *testing.T) {
	f := &fakeDriver{}
	install(t, f)

	bus, err := NewBus(8, 9)
	if err != nil || bus == nil || bus.handle != 0x100 {
		t.Fatalf("NewBus = %v, %v", bus, err)
	}
	if f.newBusArg.sda != 8 || f.newBusArg.scl != 9 {
		t.Errorf("NewBus pins = %d,%d", f.newBusArg.sda, f.newBusArg.scl)
	}

	dev, err := bus.Device(0x50, 400000)
	if err != nil || dev == nil || dev.handle != 0x200 {
		t.Fatalf("Device = %v, %v", dev, err)
	}
	if f.addArg.bus != 0x100 || f.addArg.addr != 0x50 || f.addArg.speed != 400000 {
		t.Errorf("Device args = %+v", f.addArg)
	}

	// Driver failures map to sentinels / coded errors and return nil handles.
	f.newBusRet = errTimeout
	if b, err := NewBus(1, 2); b != nil || !errors.Is(err, ErrTimeout) {
		t.Errorf("NewBus failure = %v, %v", b, err)
	}
	f.newBusRet = 0x55
	if b, err := NewBus(1, 2); b != nil || esperr.Code(err) != 0x55 {
		t.Errorf("NewBus coded = %v, %v", b, err)
	}
	f.newBusRet = 0
	f.addRet = errNotFound
	if d, err := bus.Device(0x51, 100000); d != nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("Device failure = %v, %v", d, err)
	}
	// Zero-value bus guard.
	if d, err := (&Bus{}).Device(0x50, 100000); d != nil || !errors.Is(err, ErrInvalidArg) {
		t.Errorf("zero bus Device = %v, %v", d, err)
	}
}

func TestDeviceTransfers(t *testing.T) {
	f := &fakeDriver{}
	install(t, f)
	bus, _ := NewBus(8, 9)
	dev, _ := bus.Device(0x50, 100000)

	// Write
	if err := dev.Write([]byte{1, 2, 3}); err != nil {
		t.Fatalf("Write = %v", err)
	}
	if f.txArg.dev != 0x200 || string(f.txArg.data) != "\x01\x02\x03" || f.txArg.to != DefaultTimeoutMs {
		t.Errorf("Write args = %+v", f.txArg)
	}
	if err := dev.Write(nil); err != nil {
		t.Errorf("Write(nil) = %v", err)
	}
	f.txRet = errTimeout
	if err := dev.Write([]byte{1}); !errors.Is(err, ErrTimeout) {
		t.Errorf("Write failure = %v", err)
	}
	f.txRet = 0

	// Read
	buf := make([]byte, 3)
	if err := dev.Read(buf); err != nil {
		t.Fatalf("Read = %v", err)
	}
	if string(buf) != "\xa0\xa1\xa2" || f.rxArg.dev != 0x200 || f.rxArg.to != DefaultTimeoutMs {
		t.Errorf("Read result = % x args=%+v", buf, f.rxArg)
	}
	if err := dev.Read(nil); err != nil {
		t.Errorf("Read(nil) = %v", err)
	}
	f.rxRet = errNotFound
	if err := dev.Read(buf); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read failure = %v", err)
	}
	f.rxRet = 0

	// WriteRead: both halves
	rd := make([]byte, 2)
	if err := dev.WriteRead([]byte{0x10}, rd); err != nil {
		t.Fatalf("WriteRead = %v", err)
	}
	if string(rd) != "\xb0\xb1" || string(f.txrxArg.write) != "\x10" ||
		f.txrxArg.writeLen != 1 || f.txrxArg.readLen != 2 || f.txrxArg.to != DefaultTimeoutMs {
		t.Errorf("WriteRead args = %+v rd=% x", f.txrxArg, rd)
	}
	// Read-only half
	rd = make([]byte, 2)
	if err := dev.WriteRead(nil, rd); err != nil || string(rd) != "\xa0\xa1" {
		t.Errorf("WriteRead(read only) = %v rd=% x", err, rd)
	}
	// Write-only half
	if err := dev.WriteRead([]byte{7}, nil); err != nil || string(f.txArg.data) != "\x07" {
		t.Errorf("WriteRead(write only) = %v", err)
	}
	// Both empty: no transfer
	txBefore := f.txArg.data
	if err := dev.WriteRead(nil, nil); err != nil || &txBefore[0] != &f.txArg.data[0] {
		t.Errorf("WriteRead(empty) = %v", err)
	}
	// transmitReceive error mapping
	f.txrxRet = errInvalidState
	if err := dev.WriteRead([]byte{1}, rd); !errors.Is(err, errBusy) {
		t.Errorf("WriteRead failure = %v", err)
	}
	f.txrxRet = 0

	// WriteReg / ReadReg
	if err := dev.WriteReg(0x20, 0x99); err != nil {
		t.Fatalf("WriteReg = %v", err)
	}
	if string(f.txArg.data) != "\x20\x99" || f.txArg.to != DefaultTimeoutMs {
		t.Errorf("WriteReg args = %+v", f.txArg)
	}
	if err := dev.ReadReg(0x21, rd); err != nil {
		t.Fatalf("ReadReg = %v", err)
	}
	if string(rd) != "\xb0\xb1" || string(f.txrxArg.write) != "\x21" ||
		f.txrxArg.writeLen != 1 || f.txrxArg.readLen != 2 {
		t.Errorf("ReadReg args = %+v rd=% x", f.txrxArg, rd)
	}
	if err := dev.ReadReg(0x21, nil); err != nil {
		t.Errorf("ReadReg(empty) = %v", err)
	}
	f.txRet = 0x66
	if err := dev.WriteReg(1, 2); esperr.Code(err) != 0x66 {
		t.Errorf("WriteReg failure = %v", err)
	}
	f.txRet = 0
	f.txrxRet = 0x67
	if err := dev.ReadReg(1, rd); esperr.Code(err) != 0x67 {
		t.Errorf("ReadReg failure = %v", err)
	}
	f.txrxRet = 0

	// Nil and zero-value device guards for every method.
	var nilDev *Device
	zeroDev := &Device{}
	for name, err := range map[string]error{
		"nil Write":      nilDev.Write([]byte{1}),
		"zero Write":     zeroDev.Write([]byte{1}),
		"nil Read":       nilDev.Read(rd),
		"zero Read":      zeroDev.Read(rd),
		"nil WriteRead":  nilDev.WriteRead(nil, rd),
		"zero WriteRead": zeroDev.WriteRead(nil, rd),
		"nil WriteReg":   nilDev.WriteReg(1, 2),
		"zero WriteReg":  zeroDev.WriteReg(1, 2),
		"nil ReadReg":    nilDev.ReadReg(1, rd),
		"zero ReadReg":   zeroDev.ReadReg(1, rd),
	} {
		if !errors.Is(err, ErrInvalidArg) {
			t.Errorf("%s = %v, want ErrInvalidArg", name, err)
		}
	}
}

func TestClosePaths(t *testing.T) {
	f := &fakeDriver{}
	install(t, f)
	bus, _ := NewBus(8, 9)
	dev, _ := bus.Device(0x50, 100000)

	// Device close: calls rmDevice, zeroes handle, second close is ErrClosed.
	if err := dev.Close(); err != nil {
		t.Fatalf("Device.Close = %v", err)
	}
	if f.rmArg != 0x200 || dev.handle != 0 {
		t.Errorf("rmArg = %#x handle = %#x", f.rmArg, dev.handle)
	}
	if err := dev.Close(); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("second Device.Close = %v", err)
	}
	// rmDevice error still consumes the handle.
	dev2, _ := bus.Device(0x51, 100000)
	f.rmRet = errTimeout
	if err := dev2.Close(); !errors.Is(err, ErrTimeout) {
		t.Errorf("Device.Close error = %v", err)
	}
	if dev2.handle != 0 {
		t.Error("handle not zeroed after failed close")
	}
	f.rmRet = 0

	// Bus close: delBus called, handle zeroed, second close ErrClosed.
	if err := bus.Close(); err != nil {
		t.Fatalf("Bus.Close = %v", err)
	}
	if f.delArg != 0x100 || bus.handle != 0 {
		t.Errorf("delArg = %#x handle = %#x", f.delArg, bus.handle)
	}
	if err := bus.Close(); !errors.Is(err, esperr.ErrClosed) {
		t.Errorf("second Bus.Close = %v", err)
	}
	bus2, _ := NewBus(8, 9)
	f.delRet = errNotFound
	if err := bus2.Close(); !errors.Is(err, ErrNotFound) {
		t.Errorf("Bus.Close error = %v", err)
	}
	if bus2.handle != 0 {
		t.Error("bus handle not zeroed after failed close")
	}
	f.delRet = 0
}

func TestScanPaths(t *testing.T) {
	f := &fakeDriver{}
	install(t, f)
	bus, _ := NewBus(8, 9)

	// Mixed answers: ACK on 0x08, 0x50, 0x77; NACK-style codes skipped;
	// reserved addresses never probed.
	var probed []uint32
	f.probeFn = func(addr uint32) int32 {
		probed = append(probed, addr)
		switch addr {
		case 0x08, 0x50, 0x77:
			return 0
		case 0x10:
			return errNotFound
		case 0x11:
			return errInvalidState
		case 0x12:
			return errTimeout
		}
		return errNotFound
	}
	found, err := bus.Scan(0x00, 0x80)
	if err != nil {
		t.Fatalf("Scan = %v", err)
	}
	if len(found) != 3 || found[0] != 0x08 || found[1] != 0x50 || found[2] != 0x77 {
		t.Errorf("Scan found %v", found)
	}
	if len(probed) == 0 || probed[0] != 0x08 || probed[len(probed)-1] != 0x77 {
		t.Errorf("Scan probed reserved addresses: %v", probed)
	}
	if f.probeArg.bus != 0x100 || f.probeArg.to != DefaultTimeoutMs {
		t.Errorf("probe args = %+v", f.probeArg)
	}

	// A backend failure stops the scan and returns the addresses found so far.
	f.probeFn = func(addr uint32) int32 {
		if addr == 0x20 {
			return 0
		}
		if addr == 0x21 {
			return 0x88
		}
		return errNotFound
	}
	found, err = bus.Scan(0x20, 0x30)
	if esperr.Code(err) != 0x88 || len(found) != 1 || found[0] != 0x20 {
		t.Errorf("Scan failure = %v, %v", found, err)
	}

	// Single-address range.
	f.probeFn = func(addr uint32) int32 { return 0 }
	found, err = bus.Scan(0x33, 0x33)
	if err != nil || len(found) != 1 || found[0] != 0x33 {
		t.Errorf("single Scan = %v, %v", found, err)
	}
	// Range entirely in reserved space finds nothing and probes nothing.
	f.probeFn = func(addr uint32) int32 {
		t.Errorf("probed reserved address %#x", addr)
		return 0
	}
	found, err = bus.Scan(0x00, 0x07)
	if err != nil || len(found) != 0 {
		t.Errorf("reserved Scan = %v, %v", found, err)
	}
	// Upper bound includes 0x77 and ends at 0xff without wrapping.
	f.probeFn = func(addr uint32) int32 {
		if addr == 0x77 {
			return 0
		}
		return errNotFound
	}
	found, err = bus.Scan(0x77, 0xFF)
	if err != nil || len(found) != 1 || found[0] != 0x77 {
		t.Errorf("upper Scan = %v, %v", found, err)
	}
}
