//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

package usbhost

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/fs"
)

var _ fs.Device = (*MSC)(nil)

func mscConfigBlob() []byte {
	cfg := []byte{9, DescConfig, 32, 0, 1, 1, 0, 0x80, 50}
	iface := []byte{9, DescInterface, 0, 0, 2, 8, 6, 0x50, 0}
	epIn := []byte{7, DescEndpoint, 0x82, 2, 64, 0, 0}
	epOut := []byte{7, DescEndpoint, 0x02, 2, 64, 0, 0}
	out := append([]byte{}, cfg...)
	out = append(out, iface...)
	out = append(out, epIn...)
	out = append(out, epOut...)
	return out
}

type fakeMSC struct {
	f        *fakeController
	bs       uint32
	blocks   uint32
	storage  []byte
	write    *fakeMSCWrite
	failNext bool
	badCSW   bool
	noReply  bool
}

type fakeMSCWrite struct {
	tag    uint32
	off    int
	remain int
}

func newFakeMSC(t *testing.T) (*fakeController, *fakeMSC) {
	t.Helper()
	dev := newFakeDevice()
	dev.devDesc = hidDeviceDescriptor()
	dev.cfgDesc = mscConfigBlob()
	f := newFakeController(dev)
	s := &fakeMSC{f: f, bs: 512, blocks: 16}
	s.storage = make([]byte, s.bs*s.blocks)
	for i := range s.storage {
		s.storage[i] = byte(i)
	}
	dev.outHook = s.onOut
	return f, s
}

func (s *fakeMSC) queue(data []byte) {
	if s.noReply {
		s.noReply = false
		return
	}
	s.f.dev.inData[2] = append(s.f.dev.inData[2], append([]byte(nil), data...))
}

func (s *fakeMSC) queueCSW(tag uint32, status byte) {
	var csw [13]byte
	if s.badCSW {
		s.badCSW = false
		csw[0] = 0x55
	} else {
		putLe32(csw[0:4], mscCSWSignature)
	}
	putLe32(csw[4:8], tag)
	csw[12] = status
	s.queue(csw[:])
}

func (s *fakeMSC) onOut(ep uint8, data []byte) {
	if ep != 2 {
		return
	}
	if s.write != nil {
		n := len(data)
		if n > s.write.remain {
			n = s.write.remain
		}
		copy(s.storage[s.write.off:], data[:n])
		s.write.off += n
		s.write.remain -= n
		if s.write.remain == 0 {
			tag := s.write.tag
			s.write = nil
			s.queueCSW(tag, 0)
		}
		return
	}
	if len(data) != mscCBWLen || getLe32(data[0:4]) != mscCBWSignature {
		s.queueCSW(0, 1)
		return
	}
	tag := getLe32(data[4:8])
	length := int(getLe32(data[8:12]))
	flags := data[12]
	cdbLen := int(data[14])
	if cdbLen == 0 || cdbLen > 16 || 15+cdbLen > len(data) {
		s.queueCSW(tag, 1)
		return
	}
	cdb := data[15 : 15+cdbLen]
	if s.failNext {
		s.failNext = false
		s.queueCSW(tag, 1)
		return
	}
	switch cdb[0] {
	case 0x12: // INQUIRY
		var inq [36]byte
		copy(inq[8:], "ACME    ")
		copy(inq[16:], "USB DISK        ")
		copy(inq[32:], "1.00")
		data := inq[:]
		if length < len(data) {
			data = data[:length]
		}
		s.queue(data)
		s.queueCSW(tag, 0)
	case 0x00: // TEST UNIT READY
		s.queueCSW(tag, 0)
	case 0x25: // READ CAPACITY(10)
		var cap [8]byte
		putBe32(cap[0:4], s.blocks-1)
		putBe32(cap[4:8], s.bs)
		s.queue(cap[:])
		s.queueCSW(tag, 0)
	case 0x28: // READ(10)
		lba := uint32(cdb[2])<<24 | uint32(cdb[3])<<16 | uint32(cdb[4])<<8 | uint32(cdb[5])
		n := int(cdb[7])<<8 | int(cdb[8])
		off := int(lba) * int(s.bs)
		if n < 0 || lba >= s.blocks || uint32(n) > s.blocks-lba {
			s.queueCSW(tag, 1)
			return
		}
		if flags&mscFlagDataIn == 0 {
			s.queueCSW(tag, 1)
			return
		}
		s.queue(s.storage[off : off+n*int(s.bs)])
		s.queueCSW(tag, 0)
	case 0x2A: // WRITE(10)
		lba := uint32(cdb[2])<<24 | uint32(cdb[3])<<16 | uint32(cdb[4])<<8 | uint32(cdb[5])
		n := int(cdb[7])<<8 | int(cdb[8])
		if lba >= s.blocks || uint32(n) > s.blocks-lba || flags&mscFlagDataIn != 0 {
			s.queueCSW(tag, 1)
			return
		}
		s.write = &fakeMSCWrite{tag: tag, off: int(lba) * int(s.bs), remain: n * int(s.bs)}
	default:
		s.queueCSW(tag, 1)
	}
}

func openMSC(t *testing.T) (*MSC, *fakeController, *fakeMSC) {
	t.Helper()
	f, s := newFakeMSC(t)
	dev := enumerateOK(t, f)
	m, err := OpenMSC(dev)
	if err != nil {
		t.Fatalf("OpenMSC: %v", err)
	}
	return m, f, s
}

func TestMSCReadWriteAndBlockDevice(t *testing.T) {
	m, _, s := openMSC(t)
	if m.Blocks != s.blocks || m.BlockSize != s.bs || m.SectorSize() != s.bs {
		t.Fatalf("capacity: blocks=%d bs=%d sector=%d", m.Blocks, m.BlockSize, m.SectorSize())
	}
	inq, err := m.InquiryData()
	if err != nil || inq.Vendor != "ACME" || inq.Product != "USB DISK" || inq.Revision != "1.00" {
		t.Fatalf("InquiryData: %+v %v", inq, err)
	}
	if err := m.TestUnitReady(); err != nil {
		t.Fatalf("TestUnitReady: %v", err)
	}
	// READ(10) spanning one 4 KiB BOT chunk and a tail transfer.
	buf := make([]byte, 3*512)
	n, err := m.ReadBlocks(2, 3, buf)
	if err != nil || n != len(buf) || !bytes.Equal(buf, s.storage[2*512:5*512]) {
		t.Fatalf("ReadBlocks: n=%d err=%v", n, err)
	}
	// READ(10) larger than 8 blocks splits into two commands.
	big := make([]byte, 10*512)
	if n, err := m.ReadBlocks(1, 10, big); err != nil || n != len(big) || !bytes.Equal(big, s.storage[512:11*512]) {
		t.Fatalf("ReadBlocks split: n=%d err=%v", n, err)
	}
	// WRITE(10) and read-back.
	wdata := make([]byte, 2*512)
	for i := range wdata {
		wdata[i] = byte(0xa0 + i)
	}
	if err := m.WriteBlocks(4, 2, wdata); err != nil {
		t.Fatalf("WriteBlocks: %v", err)
	}
	if !bytes.Equal(s.storage[4*512:6*512], wdata) {
		t.Fatal("WriteBlocks storage mismatch")
	}
	// Raw byte-device adapter: unaligned read/write and erase.
	out := make([]byte, 100)
	if err := m.Read(700, out); err != nil || !bytes.Equal(out, s.storage[700:800]) {
		t.Fatalf("Read raw: %v", err)
	}
	if err := m.Write(710, []byte("unaligned-block-write")); err != nil {
		t.Fatalf("Write raw: %v", err)
	}
	if !bytes.Equal(s.storage[710:710+len("unaligned-block-write")], []byte("unaligned-block-write")) {
		t.Fatal("raw write mismatch")
	}
	if err := m.EraseSector(3); err != nil {
		t.Fatalf("EraseSector: %v", err)
	}
	for _, b := range s.storage[3*512 : 4*512] {
		if b != 0 {
			t.Fatal("EraseSector did not zero block")
		}
	}
	// Bounds and argument validation.
	if _, err := m.ReadBlocks(0, 0, nil); err != nil {
		t.Fatalf("zero ReadBlocks: %v", err)
	}
	if _, err := m.ReadBlocks(15, 2, make([]byte, 1024)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("ReadBlocks range err = %v", err)
	}
	if _, err := m.ReadBlocks(0, 2, make([]byte, 10)); !errors.Is(err, ErrTransferTooLarge) {
		t.Fatalf("ReadBlocks short dst err = %v", err)
	}
	if err := m.WriteBlocks(0, 2, make([]byte, 10)); !errors.Is(err, ErrTransferTooLarge) {
		t.Fatalf("WriteBlocks wrong len err = %v", err)
	}
	if err := m.WriteBlocks(16, 1, make([]byte, 512)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("WriteBlocks range err = %v", err)
	}
	if err := m.Read(16*512, make([]byte, 1)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("Read range err = %v", err)
	}
	if err := m.Write(16*512, []byte{1}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("Write range err = %v", err)
	}
	if err := m.EraseSector(16); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("EraseSector range err = %v", err)
	}
	// On a disk larger than 4 GiB the byte adapter still takes a 32-bit
	// offset: a range that runs past 0xffffffff must be rejected instead of
	// wrapping to block 0.
	huge := &MSC{dev: m.dev, Blocks: 0xffffffff, BlockSize: 512}
	if err := huge.Read(0xffffff00, make([]byte, 512)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("Read 32-bit wrap err = %v", err)
	}
	if err := huge.Write(0xffffff00, make([]byte, 512)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("Write 32-bit wrap err = %v", err)
	}
}

func TestMSCErrorsAndClose(t *testing.T) {
	m, _, s := openMSC(t)
	m.SetTimeout(time.Millisecond)
	// SCSI failed status.
	s.failNext = true
	if err := m.TestUnitReady(); !errors.Is(err, ErrSCSI) {
		t.Fatalf("failNext err = %v", err)
	}
	// Bad CSW signature.
	s.badCSW = true
	if err := m.TestUnitReady(); !errors.Is(err, ErrCSW) {
		t.Fatalf("bad CSW err = %v", err)
	}
	// No response -> timeout.
	s.noReply = true
	if err := m.TestUnitReady(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("noReply err = %v", err)
	}
	// Short read is a SCSI error.
	// Get a fresh device so the transfer/toggle state is clean.
	m2, _, s2 := openMSC(t)
	s2.blocks = 1
	if err := m2.readCapacityLocked(); err != nil { // direct command path
		t.Fatalf("readCapacityLocked: %v", err)
	}
	if err := m2.Close(); err != nil || m2.Close() != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := m2.InquiryData(); !errors.Is(err, ErrClosed) {
		t.Fatalf("InquiryData closed err = %v", err)
	}
	if err := m2.TestUnitReady(); !errors.Is(err, ErrClosed) {
		t.Fatalf("TestUnitReady closed err = %v", err)
	}
	if _, err := m2.ReadBlocks(0, 1, make([]byte, 512)); !errors.Is(err, ErrClosed) {
		t.Fatalf("ReadBlocks closed err = %v", err)
	}
	if err := m2.WriteBlocks(0, 1, make([]byte, 512)); !errors.Is(err, ErrClosed) {
		t.Fatalf("WriteBlocks closed err = %v", err)
	}
	if err := m2.Read(0, []byte{1}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read closed err = %v", err)
	}
	if err := m2.Write(0, []byte{1}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write closed err = %v", err)
	}
	if err := m2.EraseSector(0); !errors.Is(err, ErrClosed) {
		t.Fatalf("EraseSector closed err = %v", err)
	}
	// Non-MSC and malformed configurations.
	f2 := newHIDFake()
	if _, err := OpenMSC(enumerateOK(t, f2)); !errors.Is(err, ErrNoMSC) {
		t.Fatalf("non-MSC err = %v", err)
	}
	if _, err := OpenMSC(nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil OpenMSC err = %v", err)
	}
	noEP := newFakeDevice()
	noEP.devDesc = hidDeviceDescriptor()
	noEP.cfgDesc = []byte{9, DescConfig, 18, 0, 1, 1, 0, 0x80, 50, 9, DescInterface, 0, 0, 0, 8, 6, 0x50, 0}
	if _, err := OpenMSC(enumerateOK(t, newFakeController(noEP))); !errors.Is(err, ErrNoMSC) {
		t.Fatalf("MSC no endpoints err = %v", err)
	}
	// Multi-LUN is rejected; stalled GET_MAX_LUN is tolerated.
	f3, _ := newFakeMSC(t)
	f3.dev.mscMaxLUN = 1
	if _, err := OpenMSC(enumerateOK(t, f3)); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("multi-LUN err = %v", err)
	}
	f4, s4 := newFakeMSC(t)
	f4.dev.maxLUNStall = true
	m4, err := OpenMSC(enumerateOK(t, f4))
	if err != nil {
		t.Fatalf("stalled maxLUN OpenMSC: %v", err)
	}
	if m4.Blocks != s4.blocks {
		t.Fatalf("stalled maxLUN capacity: %d", m4.Blocks)
	}
	// Invalid capacity block size and nil receiver paths.
	f5, _ := newFakeMSC(t)
	f5.dev.outHook = func(ep uint8, data []byte) {
		if ep != 2 || len(data) != 31 || getLe32(data[0:4]) != mscCBWSignature {
			return
		}
		tag := getLe32(data[4:8])
		var csw [13]byte
		putLe32(csw[0:4], mscCSWSignature)
		putLe32(csw[4:8], tag)
		switch data[15] {
		case 0x12:
			var inq [36]byte
			copy(inq[8:], "X       ")
			f5.dev.inData[2] = append(f5.dev.inData[2], inq[:], csw[:])
		case 0x25:
			var cap [8]byte
			putBe32(cap[0:4], 15)
			putBe32(cap[4:8], 0)
			f5.dev.inData[2] = append(f5.dev.inData[2], cap[:], csw[:])
		}
	}
	if _, err := OpenMSC(enumerateOK(t, f5)); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("zero block size err = %v", err)
	}
	var nilM *MSC
	if err := nilM.Close(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Close err = %v", err)
	}
	if nilM.SectorSize() != 0 {
		t.Fatal("nil SectorSize non-zero")
	}
	if _, err := nilM.InquiryData(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil InquiryData err = %v", err)
	}
	if err := nilM.TestUnitReady(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil TestUnitReady err = %v", err)
	}
	if _, err := nilM.ReadBlocks(0, 1, make([]byte, 512)); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil ReadBlocks err = %v", err)
	}
	if err := nilM.WriteBlocks(0, 1, make([]byte, 512)); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil WriteBlocks err = %v", err)
	}
	if err := nilM.Read(0, []byte{1}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Read err = %v", err)
	}
	if err := nilM.Write(0, []byte{1}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Write err = %v", err)
	}
	if err := nilM.EraseSector(0); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil EraseSector err = %v", err)
	}
}
