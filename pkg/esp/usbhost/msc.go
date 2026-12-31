// USB Mass Storage Bulk-Only Transport (BOT) and SCSI block driver.
package usbhost

import (
	"sync"
	"time"
)

const (
	mscClass         = 8
	mscSubClassSCSI  = 6
	mscProtoBOT      = 0x50
	mscGetMaxLUN     = 0xFE
	mscBulkOnlyReset = 0xFF
	mscCBWLen        = 31
	mscCSWLen        = 13
	mscCBWSignature  = 0x43425355 // "USBC" little-endian
	mscCSWSignature  = 0x53425355 // "USBS" little-endian
	mscFlagDataIn    = 0x80
	mscMaxTransfer   = 4096
)

// Inquiry holds the SCSI INQUIRY identification strings.
type Inquiry struct {
	Vendor   string
	Product  string
	Revision string
}

// MSC is an opened USB mass-storage device using Bulk-Only Transport with
// SCSI transparent command set (class 8 / subclass 6 / protocol 0x50).
type MSC struct {
	dev       *Device
	epIn      EndpointDescriptor
	epOut     EndpointDescriptor
	BlockSize uint32
	Blocks    uint32
	Inquiry   Inquiry
	mu        sync.Mutex
	tag       uint32
	timeout   time.Duration
	closed    bool
	// scratch is the one-block buffer the byte adapter (Read/Write) uses for
	// read-modify-write, kept across calls so a block-sized allocation does
	// not happen per transfer. Guarded by mu like the rest of the state.
	scratch []byte
}

func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func putBe32(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}

func trimSCSIString(b []byte) string {
	n := len(b)
	for n > 0 && (b[n-1] == ' ' || b[n-1] == 0) {
		n--
	}
	for n > 0 && b[0] == ' ' {
		b = b[1:]
		n--
	}
	return string(b[:n])
}

// OpenMSC finds the mass-storage interface and identifies the device via
// SCSI INQUIRY and READ CAPACITY(10). It returns ErrNoMSC if the device has
// no BOT/SCSI interface.
func OpenMSC(dev *Device) (*MSC, error) {
	initSentinels()
	if dev == nil || dev.c == nil {
		return nil, ErrNotSupported
	}
	var iface *InterfaceDescriptor
	for ci := range dev.Configs {
		for ii := range dev.Configs[ci].Interfaces {
			it := &dev.Configs[ci].Interfaces[ii]
			if it.Class == mscClass && it.SubClass == mscSubClassSCSI && it.Protocol == mscProtoBOT {
				iface = it
				break
			}
		}
		if iface != nil {
			break
		}
	}
	if iface == nil {
		return nil, ErrNoMSC
	}
	var epIn, epOut EndpointDescriptor
	haveIn, haveOut := false, false
	for _, ep := range iface.Endpoints {
		if ep.Type() != epTypeBulk {
			continue
		}
		if ep.IsIn() && !haveIn {
			epIn, haveIn = ep, true
		} else if !ep.IsIn() && !haveOut {
			epOut, haveOut = ep, true
		}
	}
	if !haveIn || !haveOut {
		return nil, ErrNoMSC
	}
	m := &MSC{
		dev:     dev,
		epIn:    epIn,
		epOut:   epOut,
		tag:     1,
		timeout: 2 * time.Second,
	}
	// GET_MAX_LUN (class-specific interface request): return the maximum
	// LUN number (count = max+1). A STALL means a single LUN.
	var lun [1]byte
	n, err := dev.Control(0xA1, mscGetMaxLUN, 0, uint16(iface.Number), lun[:])
	if err != nil && !isErr(err, ErrStall) {
		return nil, err
	}
	if err == nil && n == 1 && lun[0] != 0 {
		return nil, ErrNotSupported // multi-LUN storage is not exposed yet
	}
	// Bulk-Only Mass Storage Reset (class request) prepares the device; some
	// devices STALL it before any command, which is harmless.
	_, _ = dev.Control(0x21, mscBulkOnlyReset, 0, uint16(iface.Number), nil)

	m.mu.Lock()
	if err := m.inquiryLocked(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if err := m.readCapacityLocked(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	m.mu.Unlock()
	return m, nil
}

// SetTimeout sets the timeout used for each bulk transfer.
func (m *MSC) SetTimeout(d time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.timeout = d
	m.mu.Unlock()
}

// Close releases the device driver state. It is idempotent.
func (m *MSC) Close() error {
	initSentinels()
	if m == nil || m.dev == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func (m *MSC) inquiryLocked() error {
	var cdb [16]byte
	cdb[0] = 0x12 // INQUIRY
	cdb[4] = 36
	var data [36]byte
	if _, err := m.commandLocked(cdb[:6], data[:], nil); err != nil {
		return err
	}
	m.Inquiry = Inquiry{
		Vendor:   trimSCSIString(data[8:16]),
		Product:  trimSCSIString(data[16:32]),
		Revision: trimSCSIString(data[32:36]),
	}
	return nil
}

func (m *MSC) readCapacityLocked() error {
	var cdb [16]byte
	cdb[0] = 0x25 // READ CAPACITY(10)
	var data [8]byte
	if _, err := m.commandLocked(cdb[:10], data[:], nil); err != nil {
		return err
	}
	last := be32(data[0:4])
	bs := be32(data[4:8])
	if bs == 0 {
		return ErrInvalidDescriptor
	}
	if last == 0xffffffff {
		return ErrNotSupported // READ CAPACITY(16) is required for >2 TiB
	}
	m.Blocks = last + 1
	m.BlockSize = bs
	return nil
}

// InquiryData returns the SCSI INQUIRY strings.
func (m *MSC) InquiryData() (Inquiry, error) {
	initSentinels()
	if m == nil || m.dev == nil {
		return Inquiry{}, ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.BlockSize == 0 {
		return Inquiry{}, ErrClosed
	}
	return m.Inquiry, nil
}

func (m *MSC) checkOpen() error {
	if m == nil || m.dev == nil || m.dev.c == nil {
		return ErrNotSupported
	}
	if m.closed {
		return ErrClosed
	}
	return nil
}

// commandLocked performs one BOT command: CBW, optional data stage and CSW.
// The caller holds m.mu.
func (m *MSC) commandLocked(cdb []byte, dataIn, dataOut []byte) (int, error) {
	if len(cdb) == 0 || len(cdb) > 16 {
		return 0, ErrInvalidDescriptor
	}
	tag := m.tag
	m.tag++
	if m.tag == 0 {
		m.tag = 1
	}
	var cbw [mscCBWLen]byte
	putLe32(cbw[0:4], mscCBWSignature)
	putLe32(cbw[4:8], tag)
	length := len(dataIn)
	flags := byte(mscFlagDataIn)
	if dataOut != nil {
		length = len(dataOut)
		flags = 0
	}
	if dataIn == nil && dataOut == nil {
		length = 0
	}
	putLe32(cbw[8:12], uint32(length))
	cbw[12] = flags
	cbw[13] = 0 // LUN
	cbw[14] = byte(len(cdb))
	copy(cbw[15:], cdb)
	if n, err := m.dev.Transfer(m.epOut, cbw[:], m.timeout); err != nil {
		return 0, err
	} else if n != len(cbw) {
		return 0, ErrTransaction
	}
	nread := 0
	if dataIn != nil && len(dataIn) > 0 {
		n, err := m.dev.Transfer(m.epIn, dataIn, m.timeout)
		if err != nil {
			return 0, err
		}
		nread = n
	}
	if dataOut != nil && len(dataOut) > 0 {
		for off := 0; off < len(dataOut); {
			chunk := len(dataOut) - off
			if chunk > mscMaxTransfer {
				chunk = mscMaxTransfer
			}
			n, err := m.dev.Transfer(m.epOut, dataOut[off:off+chunk], m.timeout)
			if err != nil {
				return nread, err
			}
			if n != chunk {
				return nread, ErrTransaction
			}
			off += n
		}
	}
	var csw [mscCSWLen]byte
	n, err := m.dev.Transfer(m.epIn, csw[:], m.timeout)
	if err != nil {
		return nread, err
	}
	if n != mscCSWLen || getLe32(csw[0:4]) != mscCSWSignature || getLe32(csw[4:8]) != tag {
		return nread, ErrCSW
	}
	switch csw[12] {
	case 0:
		return nread, nil
	case 1:
		return nread, ErrSCSI
	case 2:
		return nread, ErrCSW
	default:
		return nread, ErrCSW
	}
}

// TestUnitReady issues SCSI TEST UNIT READY.
func (m *MSC) TestUnitReady() error {
	initSentinels()
	if m == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return err
	}
	var cdb [6]byte
	_, err := m.commandLocked(cdb[:], nil, nil)
	return err
}

// ReadBlocks reads blocks starting at lba into dst and returns the number of
// bytes transferred. dst must hold at least blocks*BlockSize bytes.
func (m *MSC) ReadBlocks(lba, blocks uint32, dst []byte) (int, error) {
	initSentinels()
	if m == nil {
		return 0, ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return 0, err
	}
	return m.readBlocksLocked(lba, blocks, dst)
}

func (m *MSC) readBlocksLocked(lba, blocks uint32, dst []byte) (int, error) {
	bs := m.BlockSize
	if bs == 0 {
		return 0, ErrNotSupported
	}
	need := uint64(blocks) * uint64(bs)
	if uint64(len(dst)) < need {
		return 0, ErrTransferTooLarge
	}
	if blocks == 0 {
		return 0, nil
	}
	if lba >= m.Blocks || uint64(lba)+uint64(blocks) > uint64(m.Blocks) {
		return 0, ErrInvalidDescriptor
	}
	maxBlocks := uint32(mscMaxTransfer / bs)
	if maxBlocks == 0 {
		maxBlocks = 1
	}
	total := 0
	for off := uint32(0); off < blocks; {
		n := blocks - off
		if n > maxBlocks {
			n = maxBlocks
		}
		var cdb [16]byte
		cdb[0] = 0x28 // READ(10)
		putBe32(cdb[2:6], lba+off)
		cdb[7] = byte(n >> 8)
		cdb[8] = byte(n)
		buf := dst[total : total+int(n*bs)]
		got, err := m.commandLocked(cdb[:10], buf, nil)
		if err != nil {
			return total, err
		}
		if got != len(buf) {
			return total + got, ErrSCSI
		}
		total += got
		off += n
	}
	return total, nil
}

// WriteBlocks writes blocks starting at lba from src. src must contain
// exactly blocks*BlockSize bytes.
func (m *MSC) WriteBlocks(lba, blocks uint32, src []byte) error {
	initSentinels()
	if m == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return err
	}
	return m.writeBlocksLocked(lba, blocks, src)
}

func (m *MSC) writeBlocksLocked(lba, blocks uint32, src []byte) error {
	bs := m.BlockSize
	if bs == 0 {
		return ErrNotSupported
	}
	if uint64(len(src)) != uint64(blocks)*uint64(bs) {
		return ErrTransferTooLarge
	}
	if blocks == 0 {
		return nil
	}
	if lba >= m.Blocks || uint64(lba)+uint64(blocks) > uint64(m.Blocks) {
		return ErrInvalidDescriptor
	}
	maxBlocks := uint32(mscMaxTransfer / bs)
	if maxBlocks == 0 {
		maxBlocks = 1
	}
	for off := uint32(0); off < blocks; {
		n := blocks - off
		if n > maxBlocks {
			n = maxBlocks
		}
		var cdb [16]byte
		cdb[0] = 0x2A // WRITE(10)
		putBe32(cdb[2:6], lba+off)
		cdb[7] = byte(n >> 8)
		cdb[8] = byte(n)
		buf := src[off*bs : (off+n)*bs]
		if _, err := m.commandLocked(cdb[:10], nil, buf); err != nil {
			return err
		}
		off += n
	}
	return nil
}

// Read implements the raw block-device interface used by pkg/esp/fs. It
// supports arbitrary byte offsets via block-aligned reads.
func (m *MSC) Read(offset uint32, dst []byte) error {
	initSentinels()
	if m == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return err
	}
	return m.readBytesLocked(offset, dst)
}

func (m *MSC) readBytesLocked(offset uint32, dst []byte) error {
	bs := m.BlockSize
	total := uint64(m.Blocks) * uint64(bs)
	// The fs.Device adapter takes a 32-bit offset: the end of the range
	// must also fit in 32 bits, otherwise the byte position below would
	// wrap and silently read the wrong block on a disk larger than 4 GiB.
	end := uint64(offset) + uint64(len(dst))
	if bs == 0 || end > total || end > 0xffffffff {
		return ErrInvalidDescriptor
	}
	tmp := m.scratchBuf(bs)
	for done := 0; done < len(dst); {
		pos := uint64(offset) + uint64(done)
		lba := uint32(pos / uint64(bs))
		in := int(pos % uint64(bs))
		take := int(bs) - in
		if take > len(dst)-done {
			take = len(dst) - done
		}
		if _, err := m.readBlocksLocked(lba, 1, tmp); err != nil {
			return err
		}
		copy(dst[done:done+take], tmp[in:in+take])
		done += take
	}
	return nil
}

// Write implements the raw block-device interface used by pkg/esp/fs,
// preserving untouched bytes in partially covered blocks.
func (m *MSC) Write(offset uint32, src []byte) error {
	initSentinels()
	if m == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return err
	}
	return m.writeBytesLocked(offset, src)
}

func (m *MSC) writeBytesLocked(offset uint32, src []byte) error {
	bs := m.BlockSize
	total := uint64(m.Blocks) * uint64(bs)
	end := uint64(offset) + uint64(len(src))
	if bs == 0 || end > total || end > 0xffffffff {
		return ErrInvalidDescriptor
	}
	tmp := m.scratchBuf(bs)
	for done := 0; done < len(src); {
		pos := uint64(offset) + uint64(done)
		lba := uint32(pos / uint64(bs))
		in := int(pos % uint64(bs))
		take := int(bs) - in
		if take > len(src)-done {
			take = len(src) - done
		}
		if in != 0 || take != int(bs) {
			if _, err := m.readBlocksLocked(lba, 1, tmp); err != nil {
				return err
			}
		}
		copy(tmp[in:in+take], src[done:done+take])
		if err := m.writeBlocksLocked(lba, 1, tmp); err != nil {
			return err
		}
		done += take
	}
	return nil
}

// scratchBuf returns a BlockSize-byte buffer for the byte adapter. The
// caller holds m.mu.
func (m *MSC) scratchBuf(bs uint32) []byte {
	if len(m.scratch) < int(bs) {
		m.scratch = make([]byte, bs)
	}
	return m.scratch[:bs]
}

// EraseSector zero-fills one logical block (FS erase semantics).
func (m *MSC) EraseSector(sector uint32) error {
	initSentinels()
	if m == nil {
		return ErrNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen(); err != nil {
		return err
	}
	bs := m.BlockSize
	if bs == 0 || sector >= m.Blocks {
		return ErrInvalidDescriptor
	}
	zeros := make([]byte, bs)
	return m.writeBlocksLocked(sector, 1, zeros)
}

// SectorSize returns the logical block size for the FS Device adapter.
func (m *MSC) SectorSize() uint32 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.BlockSize
}

// putLe32/getLe32 are local little-endian helpers (avoid encoding/binary on
// baremetal targets).
func putLe32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func getLe32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
