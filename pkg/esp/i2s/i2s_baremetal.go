//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// The register-level I2S backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (i2s.go) and
// drives the chip's two I2S controllers the way the IDF's esp_driver_i2s
// component does, so a plain `llgo build -target esp32s3` (or esp32s31)
// program can stream standard (Philips) audio.
//
// The backend is chosen by build tags: llgo.idf builds keep the driver
// path (i2s_idf.go), every other build keeps the honest stub (i2s_stub.go)
// - except a baremetal llgo build of a supported chip (esp32s31 or
// esp32s3), which is this file. The chip differences live behind the
// bmChip* hooks in i2s_regs_esp32*.go.
//
// # What one channel does
//
// The setup mirrors i2s_channel_init_std_mode
// (esp_driver_i2s/i2s_std.c:311-370): slot shape first (the Philips
// defaults - MSB shift on, left align on, WS width = slot bits, WS idle
// low, LSB-first off), then the clock tree, then the pads, then the DMA.
// The two chips split the work differently: on the S31 the clock tree
// lives in HP_SYS_CLKRST/HP_ALIVE_SYS while on the S3 it lives inside
// the I2S block; the chip hooks own both the register addresses and the
// field layout, this file owns the setup order and the DMA ring.
//
// The clock math is the pure-integer division search of
// hal_utils_calc_clk_div_frac_accurate (host-tested in i2s_timing_test.go):
// XTAL 40 MHz (the I2S_CLK_SRC_DEFAULT source) divided down to
// sample_rate * 256, with the fractional remainder folded into the
// div_x/y/z/yn1 fields via the i2s_ll_tx_set_mclk packing. The IDF's
// small-division-first workaround for the double-division hardware
// behavior is kept (i2s_ll.h:526-574).
//
// # The DMA ring
//
// TX and RX stream through the AHB GDMA (see pkg/esp/internal/gdma): each
// channel owns one ring of four descriptors over statically allocated
// 1920-byte buffers (the IDF defaults' shape: 240 frames * 4 bytes * 2
// slots, desc_num 6 shrunk to 4 - the API exposes no descriptor count, so
// the transfer semantics stay the same). Every descriptor carries the
// suc_eof mark and the ring loops onto itself, the i2s_mount_dma_link
// shape (i2s_common.c:740-778), so the engine streams silence when the
// CPU falls behind and Write/Read only ever handshake ownership bits:
// the CPU fills a descriptor whose owner bit says CPU and hands it back
// with the owner bit set, exactly the ring-buffer protocol the IDF's
// GDMA ISR services. The S31 baremetal layout runs uncached over internal
// SRAM, so descriptor words are naturally coherent with the engine.
//
// One port hosts one TX and one RX channel (the API's NewChannel picks
// any free slot, I2S_NUM_AUTO semantics); handles are slot indexes + 1,
// 0 stays invalid - the same opaque-handle contract the glue keeps.
package i2s

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/gdma"
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// hwRegs binds the register window to the volatile mmio accessors: the
// chip helpers in i2s_regs_esp32s3.go / i2s_regs_esp32s31.go take the
// window as an argument so host tests can drive them with a word map.
type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

// The DMA ring geometry: 4 descriptors of 960 words (3840 bytes) per
// channel slot. The playback frame is one 60 ms 16 kHz stereo block = 3840
// bytes, so a descriptor is exactly one frame: the ring queues 4 frames
// (240 ms) and the writer never splits a frame across two descriptors (the
// old 3200-byte descriptor forced a 3200 + 640 split that left the ring at
// one 640-byte remainder near the drain point).
const (
	bmDescNum   = 4
	bmBufWords  = 960
	bmBufBytes  = bmBufWords * 4  // 3840 = one 60 ms stereo frame
	bmSlotCount = 2 * bmPortCount // port0 TX, port0 RX, port1 TX, port1 RX
)

// bmSlot is one channel slot's driver state. State machine as the driver
// defines it (i2s_common.c): registered -> (init_std) ready -> (enable)
// running.
type bmSlot struct {
	used      bool
	port      int8
	tx        bool
	roleSlave bool // role requested at channel creation (RoleSlave)
	slave     bool // effective hardware role for the current configuration
	state     int8 // 0 registered, 1 ready, 2 running
	gd        int  // AHB-GDMA channel pair
	fill      int  // ring cursor: next descriptor to fill (TX) / drain (RX)
	readOff   int  // RX: drain offset inside the current descriptor
	// Configuration kept so enable() can re-evaluate the duplex role when
	// a half-duplex pair hands the port between directions.
	bits   int32
	stereo bool
	rate   int32
	// Pins recorded by initStd so enable() can re-route the clock and data
	// pads to this direction's matrix signals when a half-duplex pair
	// hands the port over (the OUT_SEL of a pad holds only one signal).
	mclk, bclk, ws, dout, din int32
}

var (
	bmSlots [bmSlotCount]bmSlot
	bmDesc  [bmSlotCount][bmDescNum]gdma.Desc
	bmBuf   [bmSlotCount][bmDescNum][bmBufWords]uint32
)

// bmDelayUS spins approximately us microseconds at the linked target's
// counter rate (16 MHz C3 XIP SYSTIMER or 160 MHz C3 SRAM cycle CSR).
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*mmio.TicksPerUs() {
	}
}

// newChannel is the C.llgo_i2s_new_channel replacement: pick any free
// slot for the direction (I2S_NUM_AUTO), take one AHB-GDMA pair, and
// hand back the opaque handle (slot index + 1).
func newChannel(handle *uintptr, tx int32, slave int32) int32 {
	if handle == nil {
		return erInvalidArg
	}
	// Slots interleave per port: [p0tx p0rx p1tx p1rx] (bmSlotCount =
	// bmPortCount * 2 directions); the lowest free slot of the wanted
	// direction wins, the I2S_NUM_AUTO pick.
	dir := 1
	if tx != 0 {
		dir = 0
	}
	for p := 0; p < bmPortCount; p++ {
		i := 2*p + dir
		if bmSlots[i].used {
			continue
		}
		gdma.Init()
		ch, ok := gdma.Alloc()
		if !ok {
			return erNotFound
		}
		s := &bmSlots[i]
		s.used = true
		s.port = int8(i / 2)
		s.tx = tx != 0
		s.roleSlave = slave != 0
		s.slave = s.roleSlave
		s.state = 0
		s.gd = ch
		s.fill = 0
		s.readOff = 0
		*handle = uintptr(i + 1)
		return 0
	}
	return erNotFound
}

// bmSetSigLoop controls tx_conf.sig_loopback, which shares BCLK/WS between
// the TX and RX modules of one port. It is enabled only while a duplex pair
// is active; a half-duplex direction running alone uses its own clock.
func bmSetSigLoop(port int8, on bool) {
	addr := bmChipReg(port, i2sRegTxConf)
	if on {
		mmio.Set32(addr, i2sConfSigLoop)
	} else {
		mmio.Clear32(addr, i2sConfSigLoop)
	}
}

// bmRoutePins wires the requested pads. Master drives BCLK/WS as outputs;
// a slave takes them as inputs; MCLK (master) and DOUT/DIN follow the
// channel direction (i2s_std.c set_gpio:296-310 + i2s_pdm ... the
// signal table in i2s_periph.c).
func bmRoutePins(s *bmSlot, mclk, bclk, ws, dout, din int32) {
	mclkSig, bckSig, wsSig, sdSig := bmChipSigs(s.port)
	if !s.tx {
		// RX direction uses the I_BCK/I_WS matrix signals, TX the
		// O_BCK/O_WS ones (i2s_periph.c s_rx_bck_sig/s_rx_ws_sig).
		bckSig, wsSig = bmChipRxSigs(s.port)
	}
	out := !s.slave
	if mclk >= 0 && out {
		bmChipRouteOut(hwReg, mclk, mclkSig)
	}
	if bclk >= 0 {
		if out {
			bmChipRouteOut(hwReg, bclk, bckSig)
		} else {
			bmChipRouteIn(hwReg, bclk, bckSig)
		}
	}
	if ws >= 0 {
		if out {
			bmChipRouteOut(hwReg, ws, wsSig)
		} else {
			bmChipRouteIn(hwReg, ws, wsSig)
		}
	}
	if s.tx && dout >= 0 {
		bmChipRouteOut(hwReg, dout, sdSig)
	}
	if !s.tx && din >= 0 {
		bmChipRouteIn(hwReg, din, sdSig)
	}
}

// bmMountRing builds the descriptor ring over the static buffers: every
// descriptor suc_eof-marked, last linked onto the first, all DMA-owned so
// the engine streams silence/idle until the CPU fills entries
// (i2s_common.c:740-778).
func bmMountRing(s int) {
	for i := 0; i < bmDescNum; i++ {
		d := &bmDesc[s][i]
		d.Set(uintptr(unsafe.Pointer(&bmBuf[s][i][0])), bmBufBytes, bmBufBytes, true, gdma.OwnDMA)
		d.Link(uintptr(unsafe.Pointer(&bmDesc[s][(i+1)%bmDescNum])))
	}
}

// bmMountTXEmpty resets the TX ring for a fresh start: every descriptor is
// CPU-owned and zero-length, so a re-enabled channel stays idle until
// write() hands it buffers instead of replaying the previous session's
// samples (the hardware stops at a CPU-owned descriptor, as observed after
// a full ring drains).
func bmMountTXEmpty(s int) {
	for i := 0; i < bmDescNum; i++ {
		d := &bmDesc[s][i]
		d.Set(uintptr(unsafe.Pointer(&bmBuf[s][i][0])), bmBufBytes, 0, true, gdma.OwnCPU)
		d.Link(uintptr(unsafe.Pointer(&bmDesc[s][(i+1)%bmDescNum])))
	}
}

// initStd is the C.llgo_i2s_init_std replacement: slot shape, clock tree,
// pads, DMA connect - the i2s_channel_init_std_mode sequence.
func initStd(chan_ uintptr, mclk int32, bclk int32, ws int32, dout int32,
	din int32, bits int32, stereo int32, sampleRateHz int32) int32 {
	if chan_ == 0 || chan_ > bmSlotCount {
		return erInvalidArg
	}
	if bits != 16 && bits != 32 {
		return erInvalidArg // the glue's explicit no-silent-fallback check
	}
	s := &bmSlots[chan_-1]
	if s.state != 0 {
		return erInvalidState
	}
	st := stereo != 0
	// Full-duplex on one port: TX and RX share the BCLK/WS signals
	// (tx_conf.sig_loopback, i2s_ll_share_bck_ws). Only a channel whose
	// peer is already running joins as the hardware slave; a merely
	// configured peer may never be enabled (a half-duplex pair enables one
	// direction at a time), and demoting the active direction in that case
	// would leave it without a clock. enable() re-evaluates the same rule
	// so the second direction of a full-duplex pair can join later.
	other := s.port * 2
	if s.tx {
		other = s.port*2 + 1
	}
	otherRunning := bmSlots[other].state == 2
	slave := bmEffectiveSlave(s.roleSlave, otherRunning, bmSlots[other].slave, bmChipDuplexSlave)
	s.slave = slave
	s.bits = bits
	s.stereo = st
	s.rate = sampleRateHz
	// Slot shape + clocks + pads. The bus clock must be running before the
	// slot registers are written: a write issued while it is gated is
	// dropped (the readback keeps the reset defaults).
	bmChipClockOn(hwReg, s.port, s.tx)
	bmChipSetSlotShape(hwReg, s.port, s.tx, slave, st, bits)
	if e := bmChipSetClock(hwReg, s.port, s.tx, slave, bits, sampleRateHz); e != 0 {
		return e
	}
	bmSetSigLoop(s.port, bmLoopbackRequired(slave, otherRunning, bmSlots[other].slave, bmChipFullDuplexShare))
	s.mclk, s.bclk, s.ws, s.dout, s.din = mclk, bclk, ws, dout, din
	bmRoutePins(s, mclk, bclk, ws, dout, din)
	// DMA: static ring, peripheral trigger select, GDMA destination, RX
	// end-of-frame count (i2s_common.c:740-812).
	bmMountRing(int(chan_ - 1))
	trig := gdma.PeriI2S0()
	if s.port == 1 {
		trig = gdma.PeriI2S1()
	}
	if s.tx {
		gdma.ConnectTX(s.gd, trig)
		bmChipSetDmaDest(hwReg, s.port, true)
	} else {
		gdma.ConnectRX(s.gd, trig)
		bmChipSetDmaDest(hwReg, s.port, false)
		mmio.Write32(bmChipReg(s.port, i2sRegRxEofNum), uint32(bmBufBytes)) // [15:0]
	}
	// Commit the configuration register batch (the self-clearing update
	// bit, i2s_ll_tx_update / i2s_ll_rx_update).
	bmUpdate(s.port, s.tx)
	s.state = 1
	return 0
}

// bmUpdate pulses the direction's update bit and waits for the hardware
// to clear it (i2s_ll_tx_update:676-684).
func bmUpdate(port int8, tx bool) {
	conf := bmChipReg(port, i2sRegTxConf)
	if !tx {
		conf = bmChipReg(port, i2sRegRxConf)
	}
	mmio.Set32(conf, i2sConfUpdate)
	for mmio.Read32(conf)&i2sConfUpdate != 0 {
	}
}

func bmConf(port int8, tx bool) uintptr {
	if tx {
		return bmChipReg(port, i2sRegTxConf)
	}
	return bmChipReg(port, i2sRegRxConf)
}

// txRing reports how many of the slot's descriptors are owned by the DMA
// (queued, not yet transmitted), their total byte count, and the fill
// cursor. Read-only state the caller uses to decide whether the ring still
// has queued audio; (-1, -1, -1) for a non-TX or unused slot.
func txRing(chan_ uintptr) (busy, bytes, fill int32) {
	if chan_ == 0 || chan_ > bmSlotCount {
		return -1, -1, -1
	}
	s := &bmSlots[chan_-1]
	if !s.used || !s.tx {
		return -1, -1, -1
	}
	si := int(chan_ - 1)
	for i := 0; i < bmDescNum; i++ {
		dw := mmio.Read32(uintptr(unsafe.Pointer(&bmDesc[si][i].Dw0)))
		if dw&(1<<31) != 0 {
			busy++
			bytes += int32(dw>>12) & 0xfff
		}
	}
	return busy, bytes, int32(s.fill)
}

// enable is the C.llgo_i2s_enable replacement (i2s_common.c:285-330):
// FIFO reset, GDMA reset then start at the ring head, the direction's
// update, and the serial start bit.
func enable(chan_ uintptr) int32 {
	if chan_ == 0 || chan_ > bmSlotCount {
		return erInvalidArg
	}
	s := &bmSlots[chan_-1]
	if !s.used || s.state != 1 {
		return erInvalidState
	}
	si := int(chan_ - 1)
	other := s.port * 2
	if s.tx {
		other = s.port*2 + 1
	}
	otherRunning := bmSlots[other].state == 2
	eff := bmEffectiveSlave(s.roleSlave, otherRunning, bmSlots[other].slave, bmChipDuplexSlave)
	if eff != s.slave {
		// The peer became active (or stopped) since initStd; reprogram the
		// slot/clock role before starting this direction. The clock divider
		// is recomputed either way, while a slave leaves MCLK on the
		// running master's module clock.
		s.slave = eff
		bmChipSetSlotShape(hwReg, s.port, s.tx, s.slave, s.stereo, s.bits)
		if e := bmChipSetClock(hwReg, s.port, s.tx, s.slave, s.bits, s.rate); e != 0 {
			return e
		}
	}
	if !s.slave {
		bmChipBindMclk(hwReg, s.port, s.tx)
	} else if otherRunning && !bmSlots[other].slave {
		bmChipBindMclk(hwReg, s.port, bmSlots[other].tx)
	}
	bmSetSigLoop(s.port, bmLoopbackRequired(s.slave, otherRunning, bmSlots[other].slave, bmChipFullDuplexShare))
	conf := bmConf(s.port, s.tx)
	// Reset the channel FSM/FIFO (i2s_ll_tx_reset / _reset_fifo pulses).
	mmio.Set32(conf, i2sConfReset|i2sConfFifoRst)
	// The pad's OUT_SEL holds one matrix signal, so a half-duplex pair
	// must re-route the clock/data pads to the direction being enabled.
	bmRoutePins(s, s.mclk, s.bclk, s.ws, s.dout, s.din)
	if s.tx {
		bmMountTXEmpty(si)
		s.fill = 0
		gdma.ResetTX(s.gd)
		gdma.StartTX(s.gd, &bmDesc[si][0])
	} else {
		bmMountRing(si)
		s.fill = 0
		s.readOff = 0
		gdma.ResetRX(s.gd)
		gdma.StartRX(s.gd, &bmDesc[si][0])
	}
	bmUpdate(s.port, s.tx)
	mmio.Set32(conf, i2sConfStart)
	s.state = 2
	return 0
}

// disable is the C.llgo_i2s_disable replacement: serial stop, DMA stop
// and reset, state back to ready.
func disable(chan_ uintptr) int32 {
	if chan_ == 0 || chan_ > bmSlotCount {
		return erInvalidArg
	}
	s := &bmSlots[chan_-1]
	if !s.used || s.state != 2 {
		return erInvalidState
	}
	conf := bmConf(s.port, s.tx)
	mmio.Clear32(conf, i2sConfStart)
	if s.tx {
		gdma.StopTX(s.gd)
		gdma.ResetTX(s.gd)
	} else {
		gdma.StopRX(s.gd)
		gdma.ResetRX(s.gd)
	}
	other := s.port * 2
	if s.tx {
		other = s.port*2 + 1
	}
	if bmSlots[other].state != 2 {
		bmSetSigLoop(s.port, false)
	}
	s.state = 1
	return 0
}

// write is the C.llgo_i2s_write replacement: fill ring descriptors whose
// owner bit says CPU, handing each back to the DMA; the budget bounds the
// wait, a timeout reports the partial count like i2s_channel_write.
func write(chan_ uintptr, data *uint8, length int32, written *int32, timeoutMs int32) int32 {
	if chan_ == 0 || chan_ > bmSlotCount || data == nil || written == nil {
		return erInvalidArg
	}
	s := &bmSlots[chan_-1]
	if !s.used || s.state != 2 {
		return erInvalidState
	}
	si := int(chan_ - 1)
	var n int32
	start := mmio.Cycles()
	budget := uint32(timeoutMs) * (mmio.TicksPerUs() * 1000)
	for n < length {
		d := &bmDesc[si][s.fill]
		if mmio.Read32(uintptr(unsafe.Pointer(&d.Dw0)))&(1<<31) == 0 { // owner says CPU: the buffer came around
			chunk := length - n
			if int(chunk) > bmBufBytes {
				chunk = bmBufBytes
			}
			dst := uintptr(unsafe.Pointer(&bmBuf[si][s.fill][0]))
			src := uintptr(unsafe.Pointer(data)) + uintptr(n)
			for k := int32(0); k < chunk; k++ {
				*(*uint8)(unsafe.Pointer(dst + uintptr(k))) = *(*uint8)(unsafe.Pointer(src + uintptr(k)))
			}
			d.Set(uintptr(unsafe.Pointer(&bmBuf[si][s.fill][0])), bmBufBytes, int(chunk), true, gdma.OwnDMA)
			s.fill = (s.fill + 1) % bmDescNum
			n += chunk
			continue
		}
		if uint32(mmio.Cycles()-start) >= budget {
			*written = n
			return erTimeout
		}
	}
	*written = n
	return 0
}

// read is the C.llgo_i2s_read replacement: drain ring descriptors the DMA
// handed back (owner CPU and never left that way by us, so CPU-owned
// always means fresh samples), refilling them to DMA ownership.
func read(chan_ uintptr, data *uint8, length int32, filled *int32, timeoutMs int32) int32 {
	if chan_ == 0 || chan_ > bmSlotCount || data == nil || filled == nil {
		return erInvalidArg
	}
	s := &bmSlots[chan_-1]
	if !s.used || s.state != 2 {
		return erInvalidState
	}
	si := int(chan_ - 1)
	var n int32
	start := mmio.Cycles()
	budget := uint32(timeoutMs) * (mmio.TicksPerUs() * 1000)
	for n < length {
		d := &bmDesc[si][s.fill]
		if mmio.Read32(uintptr(unsafe.Pointer(&d.Dw0)))&(1<<31) == 0 {
			total := d.Length()
			if total > bmBufBytes {
				total = bmBufBytes
			}
			chunk := total - s.readOff
			rest := int(length - n)
			if chunk > rest {
				chunk = rest
			}
			src := uintptr(unsafe.Pointer(&bmBuf[si][s.fill][0])) + uintptr(s.readOff)
			dst := uintptr(unsafe.Pointer(data)) + uintptr(n)
			for k := 0; k < chunk; k++ {
				*(*uint8)(unsafe.Pointer(dst + uintptr(k))) = *(*uint8)(unsafe.Pointer(src + uintptr(k)))
			}
			s.readOff += chunk
			n += int32(chunk)
			// Hand the descriptor back only once fully drained; a short
			// read keeps it CPU-owned with the drain offset for the next
			// call (the ring-buffer read semantics).
			if s.readOff >= total {
				d.Set(uintptr(unsafe.Pointer(&bmBuf[si][s.fill][0])), bmBufBytes, bmBufBytes, true, gdma.OwnDMA)
				s.readOff = 0
				s.fill = (s.fill + 1) % bmDescNum
			}
			continue
		}
		if uint32(mmio.Cycles()-start) >= budget {
			*filled = n
			return erTimeout
		}
	}
	*filled = n
	return 0
}

// del is the C.llgo_i2s_del replacement: refuse a running channel (the
// driver's i2s_del_channel), then release the GDMA pair and the slot.
func del(chan_ uintptr) int32 {
	if chan_ == 0 || chan_ > bmSlotCount {
		return erInvalidArg
	}
	s := &bmSlots[chan_-1]
	if !s.used {
		return erInvalidArg
	}
	if s.state == 2 {
		return erInvalidState
	}
	gdma.Free(s.gd)
	*s = bmSlot{}
	return 0
}
