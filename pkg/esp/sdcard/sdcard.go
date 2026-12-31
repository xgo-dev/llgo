// Package sdcard drives an SD/SDHC/SDXC memory card over SPI in SPI mode.
//
// It implements the SPI-mode subset of the SD Physical Layer Simplified
// Specification: CMD0/CMD8/CMD55+ACMD41/CMD58/CMD9 identification, CMD16
// block length for standard-capacity cards, CMD17 single-block read, CMD24
// single-block write with the CRC16 and data-response handshake, and CMD13
// status after a write. Multi-block commands (CMD18/CMD25) are not used:
// the driver reads and writes one 512-byte block per command, which is what
// the filesystem layer asks for anyway.
//
// # Wiring
//
// The card is a four-wire SPI device: MOSI, MISO, SCLK and a chip select
// (CS) line. On the ESP32-C3/S3/S31 the bus is the GPSPI2 peripheral driven
// by pkg/esp/spi; Open() initializes it at the 400 kHz identification rate,
// runs the card's initialization sequence, then switches to cfg.Freq (10
// MHz by default). One card per bus.
//
// # Block device
//
// *Card implements the pkg/esp/fs Device interface (Read/Write at byte
// offsets, EraseSector, SectorSize) and the block-level ReadBlocks /
// WriteBlocks API. EraseSector writes 0xFF to one block (NOR-flash erase
// semantics; the fs only relies on magic/CRC fields, so either value works).
//
// # Limits
//
//   - SPI mode only: no 4-bit SD bus, no UHS, no SDMMC host controller.
//     The S3 and S31 have an SDMMC host (the C3 does not), but the SPI path
//     is the one that works on all three targets.
//   - Single card per SPI bus; no card-detect (CD) or write-protect (WP)
//     pins. Call Open after the card is powered and inserted.
//   - Byte offsets in the fs Device adapter are 32-bit (pkg/esp/fs's
//     Device contract), so a filesystem on a card is limited to 4 GiB even
//     when the card is larger.
//   - A write waits for the card's busy signal to clear (polling); there is
//     no background queue. All operations are serialized by one mutex.
package sdcard

import (
	"sync"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

// validFreq reports whether hz is a usable SPI clock after identification:
// 0 (the default 10 MHz), 10/20 MHz (inside the default SD SPI limit of
// 25 MHz) or 40 MHz (needs the high-speed mode negotiated with CMD6). 80 MHz
// is above the SD SPI limit of 50 MHz and is refused.
func validFreq(hz uint32) bool {
	switch hz {
	case 0, spi.Freq10MHz, spi.Freq20MHz, spi.Freq40MHz:
		return true
	}
	return false
}

// Error sentinels. Device-level failures (a SPI transfer error, a card that
// does not answer) wrap the transport error or one of these values, so
// errors.Is classifies them.
var (
	ErrNotInit     = esperr.New("esp/sdcard: not initialized")
	ErrNoCard      = esperr.New("esp/sdcard: no card response")
	ErrBadResponse = esperr.New("esp/sdcard: unexpected card response")
	ErrBadCard     = esperr.New("esp/sdcard: unsupported card")
	ErrTimeout     = esperr.New("esp/sdcard: timeout")
	ErrInvalidArg  = esperr.New("esp/sdcard: invalid argument")
	ErrTransport   = esperr.New("esp/sdcard: SPI transport error")
	ErrUnsupported = esperr.New("esp/sdcard: unsupported on this build")
)

// Config describes how the card is wired to the SPI bus.
type Config struct {
	MOSI spi.Pin
	MISO spi.Pin
	SCLK spi.Pin
	CS   spi.Pin
	// Freq is the clock used after the identification sequence. Zero
	// selects 10 MHz. The identification always runs at 400 kHz.
	Freq uint32
}

const (
	// blockSize is the only block length the driver uses (512 bytes, the
	// SD card block size and the sector size of the fs Device adapter).
	blockSize = 512

	// Command indices (SD spec, SPI mode).
	cmdGO_IDLE_STATE     = 0
	cmdSEND_IF_COND      = 8
	cmdSWITCH_FUNC       = 6
	cmdSEND_CSD          = 9
	cmdSTOP_TRANSMISSION = 12
	cmdSEND_STATUS       = 13
	cmdSET_BLOCKLEN      = 16
	cmdREAD_SINGLE_BLOCK = 17
	cmdWRITE_BLOCK       = 24
	cmdAPP_CMD           = 55
	cmdREAD_OCR          = 58
	acmdSD_SEND_OP_COND  = 41

	// CMD6 (SWITCH_FUNC): mode bit 31 selects check (0) or set (1); the
	// access-mode function group (1) sits in bits 3:0 with function 1
	// (high speed) and the other groups marked "no change" (0xF).
	switchModeCheck = 0x00FFFFF0
	switchModeSet   = 0x80FFFFF1

	// The 64-byte SWITCH_FUNC status data block: byte 13 bit 1 reports the
	// high-speed access mode as supported; after a set, byte 16's low
	// nibble is the selected function (1 = high speed).
	switchStatusLen = 64

	// R1 bits.
	r1Idle           = 0x01
	r1IllegalCommand = 0x04

	// Data tokens and the write data-response token.
	tokenStartBlock = 0xFE
	dataRespMask    = 0x1F
	dataRespAccept  = 0x05

	// Bounds on the polling loops. Every wait is bounded: a card that
	// never answers produces a timeout, never an infinite loop. The token /
	// busy byte bases are also scaled to at least 250 ms at the configured
	// clock (pollLimit).
	r1PollMax      = 8       // bytes clocked while waiting for R1
	tokenPollBase  = 1 << 16 // minimum bytes for a data-token wait
	busyPollBase   = 1 << 16 // minimum bytes for a busy wait
	initPollMax    = 2000    // CMD55+ACMD41 pairs during initialization
	cmd0Retries    = 5
	tokenPollChunk = 16 // bytes per token-poll transfer (multiple of 4)
)

// transport is the byte-level SPI link the protocol runs on. selectCard
// asserts CS and keeps it asserted across xfer calls; deselect releases it.
// xfer clocks len(tx) bytes out and stores the same number of received
// bytes into rx (len(rx) must equal len(tx)).
type transport interface {
	xfer(tx, rx []byte) error
	selectCard() error
	deselect() error
}

// Card is an initialized SD card on an SPI bus.
type Card struct {
	mu      sync.Mutex
	t       transport
	closeFn func() error

	blocks  uint32 // capacity in 512-byte blocks
	freq    uint32 // current SPI clock (400 kHz during identify)
	highCap bool   // SDHC/SDXC block addressing
	v2      bool   // card answered CMD8 (SD spec 2.00+)
	closed  bool

	// Scratch buffers, reused across calls so a block operation does not
	// allocate on the GC heap: tx is the all-0xFF MOSI scratch (block+3
	// bytes for the write frame), wr the MISO scratch for the same frame,
	// poll the token-poll chunk, and blk the read-modify-write / erase
	// block buffer.
	tx   []byte
	wr   []byte
	poll []byte
	blk  []byte
}

func newCard(t transport) (*Card, error) {
	c := &Card{
		t:    t,
		freq: 400_000,
		tx:   make([]byte, blockSize+3),
		wr:   make([]byte, blockSize+3),
		poll: make([]byte, tokenPollChunk),
		blk:  make([]byte, blockSize),
	}
	for i := range c.tx {
		c.tx[i] = 0xFF
	}
	for i := range c.blk {
		c.blk[i] = 0xFF
	}
	if err := c.identify(); err != nil {
		return nil, err
	}
	return c, nil
}

// BlockSize returns the card's block size (512 bytes).
func (c *Card) BlockSize() uint32 {
	if c == nil {
		return 0
	}
	return blockSize
}

// Blocks returns the number of 512-byte blocks on the card.
func (c *Card) Blocks() uint32 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocks
}

// Capacity returns the card capacity in bytes.
func (c *Card) Capacity() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return uint64(c.blocks) * blockSize
}

// HighCapacity reports whether the card uses block addressing (SDHC/SDXC).
func (c *Card) HighCapacity() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.highCap
}

// Close releases the card. In the baremetal backend it also tears the SPI
// bus down (spi.Deinit). It is idempotent.
func (c *Card) Close() error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	fn := c.closeFn
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return nil
}

// ---- SPI framing helpers ----

// transportError tags a transport failure with ErrTransport while keeping the
// underlying SPI error reachable through Unwrap (errors.Is / errors.As /
// esperr.Code).
type transportError struct {
	op  string
	err error
}

func (e *transportError) Error() string { return e.op + ": " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }
func (e *transportError) Is(target error) bool {
	return target == ErrTransport
}

func wrapTransport(op string, err error) error {
	if err == nil {
		return nil
	}
	return &transportError{op: op, err: err}
}

// pollLimit returns the byte budget for a token or busy poll: at least base
// bytes, and at least 250 ms at the current SPI clock. Byte-count limits
// alone become too short as Freq rises.
func (c *Card) pollLimit(base uint32) uint32 {
	freq := c.freq
	if freq == 0 {
		freq = 400_000
	}
	want := freq / 8 * 25 / 100
	if want < base {
		return base
	}
	return want
}

// xfer1 clocks one byte and returns the byte received in the same slot.
func (c *Card) xfer1(v byte) (byte, error) {
	var tx, rx [1]byte
	tx[0] = v
	if err := c.t.xfer(tx[:], rx[:]); err != nil {
		return 0, wrapTransport("esp/sdcard: spi", err)
	}
	return rx[0], nil
}

// readBytes clocks len(dst) bytes out (all 0xFF) and stores the response in
// dst.
func (c *Card) readBytes(dst []byte) error {
	for i := 0; i < len(dst); i += len(c.tx) {
		n := len(dst) - i
		if n > len(c.tx) {
			n = len(c.tx)
		}
		if err := c.t.xfer(c.tx[:n], dst[i:i+n]); err != nil {
			return wrapTransport("esp/sdcard: spi", err)
		}
	}
	return nil
}

// cmdStart asserts CS, sends one command frame and polls for R1, leaving
// CS asserted so the caller can read extra response bytes (R3/R7) or data.
// The CRC7 is computed for every command; SPI mode ignores it after CMD0,
// but the two commands that need it (CMD0/CMD8) are always valid.
func (c *Card) cmdStart(cmd uint8, arg uint32) (uint8, error) {
	if err := c.t.selectCard(); err != nil {
		return 0, wrapTransport("esp/sdcard: select", err)
	}
	var frame [6]byte
	frame[0] = 0x40 | cmd
	frame[1] = byte(arg >> 24)
	frame[2] = byte(arg >> 16)
	frame[3] = byte(arg >> 8)
	frame[4] = byte(arg)
	frame[5] = crc7(frame[:5])<<1 | 1
	var echo [6]byte
	if err := c.t.xfer(frame[:], echo[:]); err != nil {
		c.t.deselect()
		return 0, wrapTransport("esp/sdcard: spi", err)
	}
	for i := 0; i < r1PollMax; i++ {
		b, err := c.xfer1(0xFF)
		if err != nil {
			c.t.deselect()
			return 0, err
		}
		if b&0x80 == 0 {
			return b, nil
		}
	}
	c.t.deselect()
	return 0, ErrNoCard
}

// cmdEnd clocks one idle byte (so the card can release DO) and deasserts CS.
func (c *Card) cmdEnd() error {
	if _, err := c.xfer1(0xFF); err != nil {
		c.t.deselect()
		return err
	}
	if err := c.t.deselect(); err != nil {
		return wrapTransport("esp/sdcard: deselect", err)
	}
	return nil
}

// command runs one complete command exchange: CS asserted for the command
// and the R1 response, then released.
func (c *Card) command(cmd uint8, arg uint32) (uint8, error) {
	r1, err := c.cmdStart(cmd, arg)
	if err != nil {
		return 0, err
	}
	if err := c.cmdEnd(); err != nil {
		return 0, err
	}
	return r1, nil
}

// waitToken polls for a data token, reading in chunks. Bytes clocked past
// the token are returned as pending (they are the start of the block
// payload) and must be copied before the next transfer.
func (c *Card) waitToken(tok byte) ([]byte, error) {
	const chunk = tokenPollChunk
	limit := c.pollLimit(tokenPollBase)
	for i := uint32(0); i < limit; i += chunk {
		if err := c.t.xfer(c.tx[:chunk], c.poll); err != nil {
			return nil, wrapTransport("esp/sdcard: spi", err)
		}
		for j := 0; j < chunk; j++ {
			if c.poll[j] == tok {
				return c.poll[j+1 : chunk], nil
			}
			if c.poll[j] != 0xFF {
				return nil, ErrBadResponse
			}
		}
	}
	return nil, ErrTimeout
}

// ---- identification ----

func (c *Card) identify() error {
	// Power-up: at least 74 clocks with CS high and MOSI high.
	if err := c.t.deselect(); err != nil {
		return wrapTransport("esp/sdcard: deselect", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := c.xfer1(0xFF); err != nil {
			return err
		}
	}

	// CMD0 puts the card in SPI mode and the idle state. A card that is
	// already in SPI mode answers 0x01; a few retries cover a slow
	// power-up.
	var r1 uint8
	var err error
	for i := 0; i < cmd0Retries; i++ {
		r1, err = c.command(cmdGO_IDLE_STATE, 0)
		if err == nil && r1 == r1Idle {
			break
		}
	}
	if err != nil {
		return err
	}
	if r1 != r1Idle {
		return ErrBadResponse
	}

	// CMD8 (SEND_IF_COND): tells v2 cards apart from v1 and checks the
	// supply voltage. An illegal-command R1 means a v1 card.
	r1, err = c.cmdStart(cmdSEND_IF_COND, 0x1AA)
	if err != nil {
		return err
	}
	switch {
	case r1&r1IllegalCommand != 0:
		c.v2 = false
		if err := c.cmdEnd(); err != nil {
			return err
		}
	case r1&r1Idle != 0:
		var r7 [4]byte
		if err := c.readBytes(r7[:]); err != nil {
			c.cmdEnd()
			return err
		}
		if r7[3] != 0xAA || r7[2]&0x0F != 0x01 {
			c.cmdEnd()
			return ErrBadCard
		}
		c.v2 = true
		if err := c.cmdEnd(); err != nil {
			return err
		}
	default:
		c.cmdEnd()
		return ErrBadResponse
	}

	// ACMD41 until the card leaves the idle state. HCS (bit 30) asks a
	// v2 card for high-capacity (block) addressing.
	ready := false
	for i := 0; i < initPollMax; i++ {
		r1, err := c.command(cmdAPP_CMD, 0)
		if err != nil {
			return err
		}
		if r1&r1IllegalCommand != 0 {
			return ErrBadCard
		}
		arg := uint32(0)
		if c.v2 {
			arg = 1 << 30
		}
		r1, err = c.command(acmdSD_SEND_OP_COND, arg)
		if err != nil {
			return err
		}
		if r1 == 0 {
			ready = true
			break
		}
		if r1&r1IllegalCommand != 0 {
			return ErrBadCard
		}
		if r1 != r1Idle {
			return ErrBadResponse
		}
	}
	if !ready {
		return ErrTimeout
	}

	// CMD58 (READ_OCR): the CCS bit reports block addressing.
	r1, err = c.cmdStart(cmdREAD_OCR, 0)
	if err != nil {
		return err
	}
	if r1 != 0 {
		c.cmdEnd()
		return ErrBadResponse
	}
	var ocr [4]byte
	if err := c.readBytes(ocr[:]); err != nil {
		c.cmdEnd()
		return err
	}
	if err := c.cmdEnd(); err != nil {
		return err
	}
	c.highCap = c.v2 && ocr[0]&0x40 != 0

	// CMD9 (SEND_CSD): capacity from the card-specific data register.
	csd, err := c.readRegister(cmdSEND_CSD)
	if err != nil {
		return err
	}
	blocks, err := csdBlocks(csd[:])
	if err != nil {
		return err
	}
	c.blocks = blocks

	// Standard-capacity cards default to 512-byte blocks only after CMD16
	// (they reset to 1024 or the CSD READ_BL_LEN); high-capacity cards are
	// fixed at 512.
	if !c.highCap {
		r1, err := c.command(cmdSET_BLOCKLEN, blockSize)
		if err != nil {
			return err
		}
		if r1 != 0 {
			return ErrBadResponse
		}
	}
	return nil
}

// readTokenBlock reads a data block payload of len(dst) bytes after the
// start token, consuming the trailing 2-byte CRC. The caller holds CS.
func (c *Card) readTokenBlock(dst []byte) error {
	pending, err := c.waitToken(tokenStartBlock)
	if err != nil {
		return err
	}
	off := copy(dst, pending)
	if off < len(dst) {
		if err := c.readBytes(dst[off:]); err != nil {
			return err
		}
	}
	var crc [2]byte
	return c.readBytes(crc[:])
}

// switchCommand sends one CMD6 SWITCH_FUNC and returns the 64-byte status
// data block. R1 and the data token must both succeed.
func (c *Card) switchCommand(arg uint32) ([switchStatusLen]byte, error) {
	var st [switchStatusLen]byte
	r1, err := c.cmdStart(cmdSWITCH_FUNC, arg)
	if err != nil {
		return st, err
	}
	if r1 != 0 {
		c.cmdEnd()
		return st, ErrBadResponse
	}
	if err := c.readTokenBlock(st[:]); err != nil {
		c.cmdEnd()
		return st, err
	}
	if err := c.cmdEnd(); err != nil {
		return st, err
	}
	return st, nil
}

// switchHighSpeed negotiates the high-speed access mode (up to 50 MHz) with
// CMD6: a check (mode 0) confirms the card supports it (status byte 13 bit
// 1), then a set (mode 1) selects function 1 and the status confirms the
// selection (byte 16 low nibble == 1). The caller switches the SPI clock
// after this returns nil.
func (c *Card) switchHighSpeed() error {
	st, err := c.switchCommand(switchModeCheck)
	if err != nil {
		return err
	}
	if st[13]&(1<<1) == 0 {
		return ErrBadCard
	}
	st, err = c.switchCommand(switchModeSet)
	if err != nil {
		return err
	}
	if st[16]&0x0F != 1 {
		return ErrBadCard
	}
	return nil
}

// readRegister reads a 16-byte card register (CSD/CID) addressed by cmd.
func (c *Card) readRegister(cmd uint8) ([16]byte, error) {
	var reg [16]byte
	r1, err := c.cmdStart(cmd, 0)
	if err != nil {
		return reg, err
	}
	if r1 != 0 {
		c.cmdEnd()
		return reg, ErrBadResponse
	}
	if err := c.readTokenBlock(reg[:]); err != nil {
		c.cmdEnd()
		return reg, err
	}
	if err := c.cmdEnd(); err != nil {
		return reg, err
	}
	return reg, nil
}

// csdBlocks decodes the CSD register (SD spec 5.3.2/5.3.3) into the number
// of 512-byte blocks.
func csdBlocks(csd []byte) (uint32, error) {
	if len(csd) < 16 {
		return 0, ErrBadResponse
	}
	switch csd[0] >> 6 {
	case 0: // CSD version 1.0 (standard capacity)
		readBlLen := uint32(csd[5] & 0x0F)
		cSize := uint32(csd[6]&0x03)<<10 | uint32(csd[7])<<2 | uint32(csd[8])>>6
		cSizeMult := uint32(csd[9]&0x03)<<1 | uint32(csd[10])>>7
		bytes := (uint64(cSize) + 1) << (cSizeMult + 2 + readBlLen)
		blocks := bytes / blockSize
		if blocks == 0 || blocks > 0xFFFFFFFF {
			return 0, ErrBadCard
		}
		return uint32(blocks), nil
	case 1: // CSD version 2.0 (high capacity): capacity = (C_SIZE+1) * 512 KiB
		cSize := uint32(csd[7]&0x3F)<<16 | uint32(csd[8])<<8 | uint32(csd[9])
		blocks := (uint64(cSize) + 1) << 10
		if blocks > 0xFFFFFFFF {
			return 0, ErrBadCard
		}
		return uint32(blocks), nil
	}
	return 0, ErrBadCard
}

// ---- block I/O ----

func (c *Card) checkLocked() error {
	if c == nil || c.t == nil {
		return ErrNotInit
	}
	if c.closed {
		return ErrNotInit
	}
	if c.blocks == 0 {
		return ErrNotInit
	}
	return nil
}

// blockAddr maps a block number to the command argument: block addressing
// for SDHC/SDXC, byte addressing for standard-capacity cards.
func (c *Card) blockAddr(lba uint32) uint32 {
	if c.highCap {
		return lba
	}
	return lba * blockSize
}

// ReadBlocks reads len(dst)/512 consecutive blocks starting at lba. len(dst)
// must be a non-zero multiple of 512 and the range must lie inside the card.
func (c *Card) ReadBlocks(lba uint32, dst []byte) error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(); err != nil {
		return err
	}
	if len(dst) == 0 || len(dst)%blockSize != 0 {
		return ErrInvalidArg
	}
	n := uint32(len(dst) / blockSize)
	if lba >= c.blocks || n > c.blocks-lba {
		return ErrInvalidArg
	}
	for i := uint32(0); i < n; i++ {
		if err := c.readBlockLocked(lba+i, dst[i*blockSize:(i+1)*blockSize]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Card) readBlockLocked(lba uint32, dst []byte) error {
	r1, err := c.cmdStart(cmdREAD_SINGLE_BLOCK, c.blockAddr(lba))
	if err != nil {
		return err
	}
	if r1 != 0 {
		c.cmdEnd()
		return ErrBadResponse
	}
	pending, err := c.waitToken(tokenStartBlock)
	if err != nil {
		c.cmdEnd()
		return err
	}
	off := copy(dst, pending)
	if off < blockSize {
		if err := c.readBytes(dst[off:blockSize]); err != nil {
			c.cmdEnd()
			return err
		}
	}
	var crc [2]byte
	if err := c.readBytes(crc[:]); err != nil {
		c.cmdEnd()
		return err
	}
	return c.cmdEnd()
}

// WriteBlocks writes len(src)/512 consecutive blocks starting at lba.
// len(src) must be a non-zero multiple of 512 and the range must lie inside
// the card. Each block waits for the card's busy signal to clear and is
// checked with CMD13.
func (c *Card) WriteBlocks(lba uint32, src []byte) error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(); err != nil {
		return err
	}
	if len(src) == 0 || len(src)%blockSize != 0 {
		return ErrInvalidArg
	}
	n := uint32(len(src) / blockSize)
	if lba >= c.blocks || n > c.blocks-lba {
		return ErrInvalidArg
	}
	for i := uint32(0); i < n; i++ {
		if err := c.writeBlockLocked(lba+i, src[i*blockSize:(i+1)*blockSize]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Card) writeBlockLocked(lba uint32, src []byte) error {
	r1, err := c.cmdStart(cmdWRITE_BLOCK, c.blockAddr(lba))
	if err != nil {
		return err
	}
	if r1 != 0 {
		c.cmdEnd()
		return ErrBadResponse
	}
	// Data frame: start token, block, CRC16.
	frame := c.tx[:blockSize+3]
	frame[0] = tokenStartBlock
	copy(frame[1:blockSize+1], src)
	crc := crc16(src)
	frame[blockSize+1] = byte(crc >> 8)
	frame[blockSize+2] = byte(crc)
	err = c.t.xfer(frame, c.wr)
	// tx is also the all-0xFF MOSI scratch used by readBytes/waitToken;
	// restore it after the write frame so later reads clock 0xFF on DI.
	for i := range c.tx {
		c.tx[i] = 0xFF
	}
	if err != nil {
		c.cmdEnd()
		return wrapTransport("esp/sdcard: spi", err)
	}
	resp, err := c.xfer1(0xFF)
	if err != nil {
		c.cmdEnd()
		return err
	}
	if resp&dataRespMask != dataRespAccept {
		c.cmdEnd()
		return ErrBadResponse
	}
	// Busy: the card holds DO low while programming the block.
	busy := true
	limit := c.pollLimit(busyPollBase)
	for i := uint32(0); i < limit; i++ {
		b, err := c.xfer1(0xFF)
		if err != nil {
			c.cmdEnd()
			return err
		}
		if b == 0xFF {
			busy = false
			break
		}
	}
	if busy {
		c.cmdEnd()
		return ErrTimeout
	}
	if err := c.cmdEnd(); err != nil {
		return err
	}
	// CMD13 reports the card status (0 = no error).
	r1, err = c.cmdStart(cmdSEND_STATUS, 0)
	if err != nil {
		return err
	}
	if r1 != 0 {
		c.cmdEnd()
		return ErrBadResponse
	}
	var status [1]byte
	if err := c.readBytes(status[:]); err != nil {
		c.cmdEnd()
		return err
	}
	if err := c.cmdEnd(); err != nil {
		return err
	}
	if status[0] != 0 {
		return ErrBadResponse
	}
	return nil
}

// ---- pkg/esp/fs Device adapter ----

// SectorSize returns the card's logical block size (512) for the fs Device
// adapter.
func (c *Card) SectorSize() uint32 {
	if c == nil {
		return 0
	}
	return blockSize
}

// Read reads len(dst) bytes starting at the byte offset, handling unaligned
// offsets and lengths with single-block reads.
func (c *Card) Read(offset uint32, dst []byte) error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(); err != nil {
		return err
	}
	return c.readBytesLocked(offset, dst)
}

// maxByteOffset is the exclusive byte-offset end of the fs Device contract:
// offsets are uint32, so a 4 GiB filesystem ends at 1<<32, not at MaxUint32.
const maxByteOffset = uint64(1) << 32

func checkRange(offset uint32, n int, total uint64) bool {
	end := uint64(offset) + uint64(n)
	return end <= total && end <= maxByteOffset
}

func (c *Card) readBytesLocked(offset uint32, dst []byte) error {
	total := uint64(c.blocks) * blockSize
	if !checkRange(offset, len(dst), total) {
		return ErrInvalidArg
	}
	for done := 0; done < len(dst); {
		pos := uint64(offset) + uint64(done)
		lba := uint32(pos / blockSize)
		in := int(pos % blockSize)
		take := blockSize - in
		if take > len(dst)-done {
			take = len(dst) - done
		}
		if in == 0 && take == blockSize {
			if err := c.readBlockLocked(lba, dst[done:done+blockSize]); err != nil {
				return err
			}
		} else {
			if err := c.readBlockLocked(lba, c.blk); err != nil {
				return err
			}
			copy(dst[done:done+take], c.blk[in:in+take])
		}
		done += take
	}
	return nil
}

// Write writes src at the byte offset, reading back partially covered
// blocks so untouched bytes are preserved.
func (c *Card) Write(offset uint32, src []byte) error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(); err != nil {
		return err
	}
	return c.writeBytesLocked(offset, src)
}

func (c *Card) writeBytesLocked(offset uint32, src []byte) error {
	total := uint64(c.blocks) * blockSize
	if !checkRange(offset, len(src), total) {
		return ErrInvalidArg
	}
	if len(src) == 0 {
		return nil
	}
	tmp := c.blk
	for done := 0; done < len(src); {
		pos := uint64(offset) + uint64(done)
		lba := uint32(pos / blockSize)
		in := int(pos % blockSize)
		take := blockSize - in
		if take > len(src)-done {
			take = len(src) - done
		}
		if in == 0 && take == blockSize {
			if err := c.writeBlockLocked(lba, src[done:done+blockSize]); err != nil {
				return err
			}
		} else {
			if err := c.readBlockLocked(lba, tmp); err != nil {
				return err
			}
			copy(tmp[in:in+take], src[done:done+take])
			if err := c.writeBlockLocked(lba, tmp); err != nil {
				return err
			}
		}
		done += take
	}
	return nil
}

// EraseSector writes 0xFF to one block (NOR-flash erase semantics) for the
// fs Device adapter.
func (c *Card) EraseSector(sector uint32) error {
	if c == nil {
		return ErrNotInit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(); err != nil {
		return err
	}
	if sector >= c.blocks {
		return ErrInvalidArg
	}
	// blk doubles as the erase-fill buffer, so refill it (a partial Write
	// may have left other bytes there).
	for i := range c.blk {
		c.blk[i] = 0xFF
	}
	return c.writeBlockLocked(sector, c.blk)
}

// crc7 computes the SD command CRC7 (polynomial x^7 + x^3 + 1) over b.
func crc7(b []byte) byte {
	crc := byte(0)
	for _, v := range b {
		crc ^= v
		for i := 0; i < 8; i++ {
			if crc&0x80 != 0 {
				crc ^= 0x09
			}
			crc <<= 1
		}
	}
	return crc >> 1
}

// crc16 computes the SD data CRC16 (CCITT, polynomial 0x1021, init 0).
func crc16(b []byte) uint16 {
	crc := uint16(0)
	for _, v := range b {
		crc ^= uint16(v) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
