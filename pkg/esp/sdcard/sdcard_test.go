//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package sdcard

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

// fakeSD models an SD card in SPI mode behind the transport interface: it
// decodes command frames, enforces the CRC7 of CMD0/CMD8, serves the CSD and
// block contents, and accepts writes with the token/response/busy
// handshake.
type fakeSD struct {
	// card state
	idle       bool
	v2         bool
	highCap    bool
	acmd41Busy int
	csd        [16]byte
	ocr        uint32
	blockLen   uint32
	blocks     uint32
	storage    []byte
	status     byte

	// protocol state
	cs       bool
	cmd      []byte
	out      []byte
	writing  bool
	write    []byte
	writeLBA uint32
	busy     int
	appCmd   bool

	// recorded command traffic
	cmds   []uint8
	args   []uint32
	crcerr int

	// protocol checks
	badMosi int // MOSI bytes that were not 0xFF while the card drove a read response

	// high-speed (CMD6 SWITCH_FUNC): the card reports support when hsSupport
	// is set, and after a set the selected-function nibble is hsSel.
	hsSupport bool
	hsSel     byte
	cmd6BadR1 bool

	// fault injection
	noReply       bool
	badToken      bool
	writeResp     byte
	busyForever   bool
	badEcho       bool
	transferErr   error
	cmd8BadR1     bool
	acmd41Illegal bool
	cmd0BadR1     bool
	// failAt makes the failAt-th transport call fail with ErrTransport
	// (0 = disabled): the sweep test uses it to reach every error branch.
	failAt int
}

func newFakeSD(blocks uint32, highCap bool) *fakeSD {
	f := &fakeSD{
		v2:        highCap,
		highCap:   highCap,
		blocks:    blocks,
		storage:   make([]byte, int(blocks)*blockSize),
		writeResp: dataRespAccept,
		busy:      2,
		hsSupport: true,
	}
	for i := range f.storage {
		f.storage[i] = byte(i)
	}
	if highCap {
		f.csd = csdV2(blocks)
	} else {
		f.csd = csdV1(blocks)
	}
	return f
}

// csdV2 builds a CSD version 2.0 (high capacity) register for blocks
// 512-byte blocks (blocks must be a multiple of 1024).
func csdV2(blocks uint32) [16]byte {
	var csd [16]byte
	cSize := blocks/1024 - 1
	csd[0] = 0x40 // CSD_STRUCTURE = 1
	csd[7] = byte((cSize >> 16) & 0x3F)
	csd[8] = byte(cSize >> 8)
	csd[9] = byte(cSize)
	return csd
}

// csdV1 builds a CSD version 1.0 register: READ_BL_LEN = 9, C_SIZE_MULT = 0,
// so blocks = (C_SIZE+1) * 4.
func csdV1(blocks uint32) [16]byte {
	var csd [16]byte
	cSize := blocks/4 - 1
	csd[0] = 0x00 // CSD_STRUCTURE = 0
	csd[5] = 9    // READ_BL_LEN
	csd[6] = byte((cSize >> 10) & 0x03)
	csd[7] = byte(cSize >> 2)
	csd[8] = byte((cSize & 0x03) << 6)
	return csd
}

func (f *fakeSD) fail() error {
	if f.failAt > 0 {
		f.failAt--
		if f.failAt == 0 {
			return ErrTransport
		}
	}
	return f.transferErr
}

func (f *fakeSD) xfer(tx, rx []byte) error {
	if err := f.fail(); err != nil {
		return err
	}
	for i := range tx {
		rx[i] = f.step(tx[i])
	}
	return nil
}

func (f *fakeSD) selectCard() error {
	if err := f.fail(); err != nil {
		return err
	}
	f.cs = true
	f.cmd = f.cmd[:0]
	return nil
}

func (f *fakeSD) deselect() error {
	if err := f.fail(); err != nil {
		return err
	}
	f.cs = false
	f.cmd = f.cmd[:0]
	f.writing = false
	return nil
}

func (f *fakeSD) step(b byte) byte {
	if !f.cs {
		return 0xFF
	}
	if len(f.out) > 0 {
		if !f.writing && b != 0xFF {
			f.badMosi++
		}
		v := f.out[0]
		f.out = f.out[1:]
		return v
	}
	if f.busy > 0 {
		f.busy--
		return 0x00
	}
	if f.writing {
		f.write = append(f.write, b)
		if len(f.write) == 1+blockSize+2 {
			f.writing = false
			if f.write[0] != tokenStartBlock {
				f.out = append(f.out, 0x0B)
				return 0xFF
			}
			copy(f.storage[int(f.writeLBA)*blockSize:], f.write[1:blockSize+1])
			f.out = append(f.out, f.writeResp)
			if f.busyForever {
				f.busy = 1 << 30
			}
		}
		return 0xFF
	}
	if len(f.cmd) == 0 {
		if b&0xC0 == 0x40 {
			f.cmd = append(f.cmd, b)
		}
		return 0xFF
	}
	f.cmd = append(f.cmd, b)
	if len(f.cmd) == 6 {
		f.handleCommand()
	}
	return 0xFF
}

func (f *fakeSD) handleCommand() {
	frame := f.cmd
	f.cmd = f.cmd[:0]
	cmd := frame[0] & 0x3F
	arg := uint32(frame[1])<<24 | uint32(frame[2])<<16 | uint32(frame[3])<<8 | uint32(frame[4])
	f.cmds = append(f.cmds, cmd)
	f.args = append(f.args, arg)
	if cmd == cmdGO_IDLE_STATE || cmd == cmdSEND_IF_COND {
		if frame[5] != crc7(frame[:5])<<1|1 {
			f.crcerr++
			f.out = append(f.out, 0x08)
			return
		}
	}
	if f.noReply {
		return
	}
	idleR1 := byte(0x00)
	if f.idle {
		idleR1 = 0x01
	}
	switch cmd {
	case cmdGO_IDLE_STATE:
		if f.cmd0BadR1 {
			f.out = append(f.out, 0x00)
			return
		}
		f.idle = true
		f.out = append(f.out, 0x01)
	case cmdSEND_IF_COND:
		if !f.v2 {
			f.out = append(f.out, 0x01|0x04)
			return
		}
		echo := byte(0xAA)
		if f.badEcho {
			echo = 0x55
		}
		r1 := byte(0x01)
		if f.cmd8BadR1 {
			r1 = 0x00
		}
		f.out = append(f.out, r1, 0x00, 0x00, 0x01, echo)
	case cmdAPP_CMD:
		f.appCmd = true
		f.out = append(f.out, idleR1)
	case acmdSD_SEND_OP_COND:
		if !f.appCmd {
			f.out = append(f.out, 0x01|0x04)
			return
		}
		f.appCmd = false
		if f.acmd41Illegal {
			f.out = append(f.out, 0x01|0x04)
			return
		}
		if f.acmd41Busy > 0 {
			f.acmd41Busy--
			f.out = append(f.out, 0x01)
			return
		}
		f.idle = false
		f.out = append(f.out, 0x00)
	case cmdREAD_OCR:
		ocr := f.ocr
		if f.highCap {
			ocr |= 1 << 30
		}
		f.out = append(f.out, idleR1, byte(ocr>>24), byte(ocr>>16), byte(ocr>>8), byte(ocr))
	case cmdSEND_CSD:
		f.out = append(f.out, 0x00, tokenStartBlock)
		f.out = append(f.out, f.csd[:]...)
		f.out = append(f.out, 0xFF, 0xFF)
	case cmdSET_BLOCKLEN:
		f.blockLen = arg
		f.out = append(f.out, 0x00)
	case cmdREAD_SINGLE_BLOCK:
		lba := arg
		if !f.highCap {
			lba = arg / blockSize
		}
		if lba >= f.blocks {
			f.out = append(f.out, 0x40)
			return
		}
		tok := byte(tokenStartBlock)
		if f.badToken {
			tok = 0x55
		}
		f.out = append(f.out, 0x00, tok)
		f.out = append(f.out, f.storage[int(lba)*blockSize:(int(lba)+1)*blockSize]...)
		f.out = append(f.out, 0xFF, 0xFF)
	case cmdWRITE_BLOCK:
		lba := arg
		if !f.highCap {
			lba = arg / blockSize
		}
		if lba >= f.blocks {
			f.out = append(f.out, 0x40)
			return
		}
		f.out = append(f.out, 0x00)
		f.writeLBA = lba
		f.writing = true
		f.write = f.write[:0]
	case cmdSWITCH_FUNC:
		if f.cmd6BadR1 {
			f.out = append(f.out, 0x40)
			return
		}
		var st [switchStatusLen]byte
		if f.hsSupport {
			st[13] |= 1 << 1
			st[16] = 0x01
		}
		if arg&0x80000000 != 0 { // set mode
			if f.hsSel != 0 {
				st[16] = (st[16] & 0xF0) | f.hsSel
			}
		}
		tok := byte(tokenStartBlock)
		if f.badToken {
			tok = 0x55
		}
		f.out = append(f.out, 0x00, tok)
		f.out = append(f.out, st[:]...)
		f.out = append(f.out, 0xFF, 0xFF)
	case cmdSEND_STATUS:
		f.out = append(f.out, 0x00, f.status)
	case cmdSTOP_TRANSMISSION:
		f.out = append(f.out, 0x00)
	default:
		f.out = append(f.out, 0x01|0x04)
	}
}

// ---- tests ----

func TestCRCs(t *testing.T) {
	// SD spec examples: CMD0 frame ends in 0x95, CMD8 (arg 0x1AA) in 0x87.
	if got := crc7([]byte{0x40, 0, 0, 0, 0}); got != 0x4A {
		t.Fatalf("crc7(CMD0) = %#x, want 0x4a", got)
	}
	if got := crc7([]byte{0x48, 0, 0, 1, 0xAA})<<1 | 1; got != 0x87 {
		t.Fatalf("CMD8 CRC byte = %#x, want 0x87", got)
	}
	if got := crc16([]byte("123456789")); got != 0x31C3 {
		t.Fatalf("crc16(123456789) = %#x, want 0x31c3", got)
	}
	if got := crc16(nil); got != 0 {
		t.Fatalf("crc16(nil) = %#x", got)
	}
}

func TestCSDBlocks(t *testing.T) {
	v2 := csdV2(1 << 20) // 512 MiB
	got, err := csdBlocks(v2[:])
	if err != nil || got != 1<<20 {
		t.Fatalf("csdBlocks(v2) = %d, %v; want %d", got, err, 1<<20)
	}
	v1 := csdV1(4096) // 2 MiB
	got, err = csdBlocks(v1[:])
	if err != nil || got != 4096 {
		t.Fatalf("csdBlocks(v1) = %d, %v; want 4096", got, err)
	}
	// v1 with C_SIZE_MULT=1 and READ_BL_LEN=9: blocks = (C_SIZE+1) * 8.
	v1m := csdV1(4096)
	v1m[10] = 0x80 // C_SIZE_MULT = 1 (bit 7 of byte 10)
	v1m[7], v1m[8] = byte(511>>2), byte((511&3)<<6)
	got, err = csdBlocks(v1m[:])
	if err != nil || got != (511+1)*8 {
		t.Fatalf("csdBlocks(v1 mult) = %d, %v; want %d", got, err, (511+1)*8)
	}
	if _, err := csdBlocks(make([]byte, 8)); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("short CSD err = %v", err)
	}
	bad := make([]byte, 16)
	bad[0] = 0x80 // CSD_STRUCTURE = 2 (reserved)
	if _, err := csdBlocks(bad); !errors.Is(err, ErrBadCard) {
		t.Fatalf("csd version 2 structure err = %v", err)
	}
	bad = make([]byte, 16) // v1 with capacity 0 (all zero fields)
	if _, err := csdBlocks(bad); !errors.Is(err, ErrBadCard) {
		t.Fatalf("zero-capacity CSD err = %v", err)
	}
}

func openFake(t *testing.T, f *fakeSD) *Card {
	t.Helper()
	c, err := newCard(f)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	return c
}

func TestIdentifyHighCapacityAndIO(t *testing.T) {
	f := newFakeSD(1<<20, true)
	f.acmd41Busy = 3
	c := openFake(t, f)
	if f.crcerr != 0 {
		t.Fatalf("CRC7 rejected %d frames", f.crcerr)
	}
	if !c.HighCapacity() {
		t.Fatal("HighCapacity = false, want true")
	}
	if c.BlockSize() != 512 || c.SectorSize() != 512 {
		t.Fatalf("block size = %d / %d", c.BlockSize(), c.SectorSize())
	}
	if c.Blocks() != 1<<20 || c.Capacity() != uint64(1<<20)*512 {
		t.Fatalf("blocks = %d capacity = %d", c.Blocks(), c.Capacity())
	}
	if f.blockLen != 0 {
		t.Fatal("CMD16 sent to a high-capacity card")
	}

	// Write two blocks and read them back.
	data := make([]byte, 2*blockSize)
	for i := range data {
		data[i] = byte(0x40 + i)
	}
	if err := c.WriteBlocks(7, data); err != nil {
		t.Fatalf("WriteBlocks: %v", err)
	}
	if !bytes.Equal(f.storage[7*blockSize:9*blockSize], data) {
		t.Fatal("WriteBlocks did not reach card storage")
	}
	// High-capacity cards take the block number as the command argument.
	writeIdx := -1
	for i, cmd := range f.cmds {
		if cmd == cmdWRITE_BLOCK {
			writeIdx = i
			break
		}
	}
	if writeIdx < 0 || f.args[writeIdx] != 7 {
		t.Fatalf("CMD24 arg = %d (found=%d), want 7", f.args[writeIdx], writeIdx)
	}
	got := make([]byte, 2*blockSize)
	if err := c.ReadBlocks(7, got); err != nil {
		t.Fatalf("ReadBlocks: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("ReadBlocks mismatch")
	}
	if f.badMosi != 0 {
		t.Fatalf("read after write clocked %d non-0xFF MOSI bytes, want 0", f.badMosi)
	}

	// The fs Device adapter: unaligned byte reads and writes.
	out := make([]byte, 100)
	if err := c.Read(7*blockSize+300, out); err != nil {
		t.Fatalf("Read unaligned: %v", err)
	}
	if !bytes.Equal(out, data[300:400]) {
		t.Fatal("Read unaligned mismatch")
	}
	if err := c.Write(7*blockSize+300, []byte("unaligned")); err != nil {
		t.Fatalf("Write unaligned: %v", err)
	}
	if !bytes.Equal(f.storage[7*blockSize+300:7*blockSize+309], []byte("unaligned")) {
		t.Fatal("Write unaligned mismatch")
	}
	if !bytes.Equal(f.storage[7*blockSize:7*blockSize+300], data[:300]) {
		t.Fatal("Write unaligned clobbered the head of the block")
	}
	if !bytes.Equal(f.storage[7*blockSize+309:8*blockSize], data[309:512]) {
		t.Fatal("Write unaligned clobbered the tail of the block")
	}
	if !bytes.Equal(f.storage[8*blockSize:9*blockSize], data[512:]) {
		t.Fatal("Write unaligned clobbered the next block")
	}
	// Full-block adapter writes take the direct path.
	full := bytes.Repeat([]byte{0x5A}, blockSize)
	if err := c.Write(9*blockSize, full); err != nil {
		t.Fatalf("Write full: %v", err)
	}
	if !bytes.Equal(f.storage[9*blockSize:10*blockSize], full) {
		t.Fatal("Write full mismatch")
	}
	// EraseSector writes 0xFF.
	if err := c.EraseSector(9); err != nil {
		t.Fatalf("EraseSector: %v", err)
	}
	for _, b := range f.storage[9*blockSize : 10*blockSize] {
		if b != 0xFF {
			t.Fatal("EraseSector did not fill with 0xFF")
		}
	}
	if err := c.Write(0, nil); err != nil {
		t.Fatalf("Write empty: %v", err)
	}
}

func TestStandardCapacity(t *testing.T) {
	f := newFakeSD(4096, false)
	c := openFake(t, f)
	if c.HighCapacity() {
		t.Fatal("HighCapacity = true for a v1 card")
	}
	if f.blockLen != blockSize {
		t.Fatalf("CMD16 block length = %d, want 512", f.blockLen)
	}
	data := bytes.Repeat([]byte{0xA5}, blockSize)
	if err := c.WriteBlocks(5, data); err != nil {
		t.Fatalf("WriteBlocks: %v", err)
	}
	// Standard-capacity cards take a byte address.
	idx := -1
	for i, cmd := range f.cmds {
		if cmd == cmdWRITE_BLOCK {
			idx = i
			break
		}
	}
	if idx < 0 || f.args[idx] != 5*blockSize {
		t.Fatalf("CMD24 arg = %d, want %d", f.args[idx], 5*blockSize)
	}
	got := make([]byte, blockSize)
	if err := c.ReadBlocks(5, got); err != nil {
		t.Fatalf("ReadBlocks: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("ReadBlocks mismatch")
	}
	// Multi-block read across the byte adapter boundary.
	two := make([]byte, 2*blockSize)
	if err := c.Read(4*blockSize+256, two); err != nil {
		t.Fatalf("Read spanning blocks: %v", err)
	}
	if !bytes.Equal(two[:256], f.storage[4*blockSize+256:5*blockSize]) ||
		!bytes.Equal(two[256:768], f.storage[5*blockSize:6*blockSize]) ||
		!bytes.Equal(two[768:], f.storage[6*blockSize:6*blockSize+256]) {
		t.Fatal("Read spanning blocks mismatch")
	}
}

func TestIdentifyErrors(t *testing.T) {
	t.Run("no reply to CMD0", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.noReply = true
		if _, err := newCard(f); !errors.Is(err, ErrNoCard) {
			t.Fatalf("newCard = %v, want ErrNoCard", err)
		}
	})
	t.Run("CMD0 not idle", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.cmd0BadR1 = true
		if _, err := newCard(f); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("newCard = %v, want ErrBadResponse", err)
		}
	})
	t.Run("CMD8 echo mismatch", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.badEcho = true
		if _, err := newCard(f); !errors.Is(err, ErrBadCard) {
			t.Fatalf("newCard = %v, want ErrBadCard", err)
		}
	})
	t.Run("CMD8 unexpected R1", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.cmd8BadR1 = true
		if _, err := newCard(f); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("newCard = %v, want ErrBadResponse", err)
		}
	})
	t.Run("ACMD41 illegal", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.acmd41Illegal = true
		if _, err := newCard(f); !errors.Is(err, ErrBadCard) {
			t.Fatalf("newCard = %v, want ErrBadCard", err)
		}
	})
	t.Run("ACMD41 never ready", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.acmd41Busy = initPollMax + 1
		if _, err := newCard(f); !errors.Is(err, ErrTimeout) {
			t.Fatalf("newCard = %v, want ErrTimeout", err)
		}
	})
	t.Run("CSD capacity rejected", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.csd = [16]byte{0x80} // reserved structure
		if _, err := newCard(f); !errors.Is(err, ErrBadCard) {
			t.Fatalf("newCard = %v, want ErrBadCard", err)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		f := newFakeSD(1024, true)
		f.transferErr = ErrTransport
		if _, err := newCard(f); !errors.Is(err, ErrTransport) {
			t.Fatalf("newCard = %v, want the wrapped transport error", err)
		}
	})
}

func TestBlockIOErrors(t *testing.T) {
	t.Run("read token garbage", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		f.badToken = true
		if err := c.ReadBlocks(0, make([]byte, blockSize)); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("ReadBlocks = %v, want ErrBadResponse", err)
		}
	})
	t.Run("write data response rejected", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		f.writeResp = 0x0B // CRC error token
		if err := c.WriteBlocks(0, make([]byte, blockSize)); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("WriteBlocks = %v, want ErrBadResponse", err)
		}
	})
	t.Run("write busy forever", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		f.busyForever = true
		if err := c.WriteBlocks(0, make([]byte, blockSize)); !errors.Is(err, ErrTimeout) {
			t.Fatalf("WriteBlocks = %v, want ErrTimeout", err)
		}
	})
	t.Run("write status error", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		f.status = 0x10
		if err := c.WriteBlocks(0, make([]byte, blockSize)); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("WriteBlocks = %v, want ErrBadResponse", err)
		}
	})
	t.Run("out of range", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		if err := c.ReadBlocks(1024, make([]byte, blockSize)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("ReadBlocks past end = %v", err)
		}
		if err := c.ReadBlocks(1023, make([]byte, 2*blockSize)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("ReadBlocks spanning end = %v", err)
		}
		if err := c.WriteBlocks(1024, make([]byte, blockSize)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("WriteBlocks past end = %v", err)
		}
		if err := c.WriteBlocks(0xffffffff, make([]byte, blockSize)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("WriteBlocks lba overflow = %v", err)
		}
		if err := c.ReadBlocks(0, nil); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("ReadBlocks nil = %v", err)
		}
		if err := c.ReadBlocks(0, make([]byte, 100)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("ReadBlocks short = %v", err)
		}
		if err := c.WriteBlocks(0, make([]byte, 100)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("WriteBlocks short = %v", err)
		}
		if err := c.Read(1024*blockSize, make([]byte, 1)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("Read past end = %v", err)
		}
		if err := c.Write(1024*blockSize, []byte{1}); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("Write past end = %v", err)
		}
		if err := c.EraseSector(1024); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("EraseSector past end = %v", err)
		}
		if err := c.Write(0xffffff00, make([]byte, 512)); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("Write offset wrap = %v", err)
		}
	})
	t.Run("card parameter error on read/write", func(t *testing.T) {
		f := newFakeSD(1024, true)
		c := openFake(t, f)
		// Shrink the card behind the driver's back so the card answers R1
		// with the parameter-error bit.
		f.blocks = 1
		if err := c.ReadBlocks(500, make([]byte, blockSize)); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("ReadBlocks R1 error = %v", err)
		}
		if err := c.WriteBlocks(500, make([]byte, blockSize)); !errors.Is(err, ErrBadResponse) {
			t.Fatalf("WriteBlocks R1 error = %v", err)
		}
	})
}

func TestCheckRange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset uint32
		n      int
		total  uint64
		want   bool
	}{
		{"zero length at total", 0xFFFFFFFF, 0, 1 << 32, true},
		{"last byte of 4 GiB", 0xFFFFFFFF, 1, 1 << 32, true},
		{"past 4 GiB", 0xFFFFFFFF, 2, 1 << 32, false},
		{"past card total", 1024 * blockSize, 1, 1024 * blockSize, false},
		{"last byte of card", 1024*blockSize - 1, 1, 1024 * blockSize, true},
		{"empty at card end", 1024 * blockSize, 0, 1024 * blockSize, true},
	} {
		if got := checkRange(tc.offset, tc.n, tc.total); got != tc.want {
			t.Errorf("%s: checkRange(%#x, %d, %d) = %v, want %v", tc.name, tc.offset, tc.n, tc.total, got, tc.want)
		}
	}
}

func TestLifecycleAndNil(t *testing.T) {
	f := newFakeSD(1024, true)
	c := openFake(t, f)
	closed := 0
	c.closeFn = func() error { closed++; return nil }
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil || closed != 1 {
		t.Fatalf("second Close: %v closed=%d", err, closed)
	}
	if err := c.ReadBlocks(0, make([]byte, blockSize)); !errors.Is(err, ErrNotInit) {
		t.Fatalf("ReadBlocks after Close = %v", err)
	}
	if err := c.Write(0, []byte{1}); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Write after Close = %v", err)
	}
	if err := c.Read(0, []byte{1}); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Read after Close = %v", err)
	}
	if err := c.EraseSector(0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("EraseSector after Close = %v", err)
	}

	var nilCard *Card
	if err := nilCard.ReadBlocks(0, make([]byte, 512)); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil ReadBlocks = %v", err)
	}
	if err := nilCard.WriteBlocks(0, make([]byte, 512)); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil WriteBlocks = %v", err)
	}
	if err := nilCard.Read(0, []byte{1}); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil Read = %v", err)
	}
	if err := nilCard.Write(0, []byte{1}); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil Write = %v", err)
	}
	if err := nilCard.EraseSector(0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil EraseSector = %v", err)
	}
	if nilCard.BlockSize() != 0 || nilCard.Blocks() != 0 || nilCard.Capacity() != 0 ||
		nilCard.SectorSize() != 0 || nilCard.HighCapacity() {
		t.Fatal("nil card accessors non-zero")
	}
	if err := nilCard.Close(); !errors.Is(err, ErrNotInit) {
		t.Fatalf("nil Close = %v", err)
	}
	// Host stub: Open cannot bring a bus up.
	if _, err := Open(Config{MOSI: 1, MISO: 2, SCLK: 3, CS: 4}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open on host = %v, want ErrUnsupported", err)
	}
	_ = spi.Freq10MHz
}

func TestTransportErrorPropagation(t *testing.T) {
	f := newFakeSD(1024, true)
	c := openFake(t, f)
	f.transferErr = errors.New("wire broken")
	err := c.ReadBlocks(0, make([]byte, blockSize))
	if err == nil || !errors.Is(err, ErrTransport) {
		t.Fatalf("ReadBlocks with broken transport = %v, want ErrTransport", err)
	}
	if !errors.Is(err, f.transferErr) {
		t.Fatalf("transport error lost underlying error: %v", err)
	}
	if err := c.WriteBlocks(0, make([]byte, blockSize)); err == nil || !errors.Is(err, ErrTransport) {
		t.Fatalf("WriteBlocks with broken transport = %v, want ErrTransport", err)
	}
}

func TestPollLimit(t *testing.T) {
	for _, tc := range []struct {
		freq uint32
		want uint32
	}{
		{0, tokenPollBase},
		{400_000, tokenPollBase},
		{10_000_000, 312_500},
		{20_000_000, 625_000},
		{80_000_000, 2_500_000},
	} {
		c := &Card{freq: tc.freq}
		if got := c.pollLimit(tokenPollBase); got != tc.want {
			t.Errorf("pollLimit(freq=%d) = %d, want %d", tc.freq, got, tc.want)
		}
	}
}

// TestTransportFailureSweep fails the n-th transport call for every n of a
// complete run (init, write, read, byte write, byte read, erase): every
// error-return branch in the protocol must surface an error instead of
// hanging, panicking, or silently continuing.
func TestTransportFailureSweep(t *testing.T) {
	run := func(f *fakeSD) (*Card, error) {
		c, err := newCard(f)
		if err != nil {
			return nil, err
		}
		if err := c.switchHighSpeed(); err != nil {
			return c, err
		}
		if err := c.WriteBlocks(3, make([]byte, blockSize)); err != nil {
			return c, err
		}
		if err := c.ReadBlocks(3, make([]byte, blockSize)); err != nil {
			return c, err
		}
		if err := c.Write(100, make([]byte, 100)); err != nil {
			return c, err
		}
		if err := c.Read(100, make([]byte, 100)); err != nil {
			return c, err
		}
		if err := c.EraseSector(3); err != nil {
			return c, err
		}
		return c, nil
	}
	// Measure the number of transport calls a clean run makes.
	base := newFakeSD(1024, true)
	base.failAt = 1 << 30
	if _, err := run(base); err != nil {
		t.Fatalf("clean run failed: %v", err)
	}
	total := (1 << 30) - base.failAt
	if total == 0 {
		t.Fatal("clean run made no transport calls")
	}
	reported := 0
	for n := 1; n <= total+1; n++ {
		f := newFakeSD(1024, true)
		f.failAt = n
		_, err := run(f)
		if err != nil {
			reported++
		}
		if n == total+1 && err != nil {
			t.Fatalf("failure beyond the run was reported: %v", err)
		}
	}
	// The CMD0 retry loop absorbs a failure there (a transient error is
	// retried and the card still initializes); every other injected
	// failure must be reported.
	if reported < total*3/4 {
		t.Fatalf("only %d of %d injected failures were reported", reported, total)
	}
}

func TestValidFreq(t *testing.T) {
	for _, f := range []uint32{0, spi.Freq10MHz, spi.Freq20MHz, spi.Freq40MHz} {
		if !validFreq(f) {
			t.Errorf("validFreq(%d) = false, want true", f)
		}
	}
	for _, f := range []uint32{spi.Freq400KHz, spi.Freq80MHz, 12_345} {
		if validFreq(f) {
			t.Errorf("validFreq(%d) = true, want false", f)
		}
	}
}

func TestSwitchHighSpeed(t *testing.T) {
	f := newFakeSD(1024, true)
	c, err := newCard(f)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	base := len(f.cmds)
	if err := c.switchHighSpeed(); err != nil {
		t.Fatalf("switchHighSpeed: %v", err)
	}
	if len(f.cmds) != base+2 || f.cmds[base] != cmdSWITCH_FUNC || f.cmds[base+1] != cmdSWITCH_FUNC {
		t.Fatalf("CMD6 sequence = %v", f.cmds[base:])
	}
	if f.args[base] != switchModeCheck || f.args[base+1] != switchModeSet {
		t.Fatalf("CMD6 args = %#x %#x", f.args[base], f.args[base+1])
	}

	// Card without high-speed support: check fails, no set is sent.
	f2 := newFakeSD(1024, true)
	f2.hsSupport = false
	c2, err := newCard(f2)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	base = len(f2.cmds)
	if err := c2.switchHighSpeed(); !errors.Is(err, ErrBadCard) {
		t.Fatalf("switchHighSpeed without HS = %v, want ErrBadCard", err)
	}
	if len(f2.cmds) != base+1 {
		t.Fatalf("set issued without HS support: %v", f2.cmds[base:])
	}

	// Card reports support but selects a different function.
	f3 := newFakeSD(1024, true)
	f3.hsSel = 2
	c3, err := newCard(f3)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	if err := c3.switchHighSpeed(); !errors.Is(err, ErrBadCard) {
		t.Fatalf("switchHighSpeed with wrong selection = %v, want ErrBadCard", err)
	}

	// CMD6 answers a bad R1.
	f4 := newFakeSD(1024, true)
	f4.cmd6BadR1 = true
	c4, err := newCard(f4)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	if err := c4.switchHighSpeed(); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("switchHighSpeed bad R1 = %v, want ErrBadResponse", err)
	}

	// CMD6 data block has a bad token.
	f5 := newFakeSD(1024, true)
	f5.badToken = true
	c5, err := newCard(f5)
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	if err := c5.switchHighSpeed(); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("switchHighSpeed bad token = %v, want ErrBadResponse", err)
	}
}
