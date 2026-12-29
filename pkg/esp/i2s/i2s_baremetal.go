//go:build llgo && baremetal && esp32s31

// The register-level I2S backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (i2s.go) and
// drives the S31's two I2S controllers the way the IDF's esp_driver_i2s
// component does, so a plain `llgo build -target esp32s31` program can
// stream standard (Philips) audio.
//
// The backend is chosen by build tags: llgo.idf builds keep the driver
// path (i2s_idf.go), every other build keeps the honest stub (i2s_stub.go)
// - except a baremetal llgo build of the S31 (the only chip i2s.go
// documents), which is this file.
//
// # What one channel does
//
// The setup mirrors i2s_channel_init_std_mode
// (esp_driver_i2s/i2s_std.c:311-370): slot shape first (the Philips
// defaults - MSB shift on, left align on, WS width = slot bits, WS idle
// low, LSB-first off), then the clock tree, then the pads, then the DMA.
// The S31 splits the work in two register domains: the I2S block carries
// the slot/interrupt shape while the entire clock tree (source select,
// mclk division, the pad mclk gates) lives in HP_SYS_CLKRST and
// HP_ALIVE_SYS - i2s_ll.h drives both, this file transcribes the same
// fields.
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

// ForceIntMclkDiv forces an integer mclk divider (bring-up experiment).
var ForceIntMclkDiv bool

// esp_err codes this backend returns (the values the IDF glue reports for
// the same misuse), kept local per the family's dependency-free rule.
const (
	erInvalidArg   = 0x102 // ESP_ERR_INVALID_ARG
	erInvalidState = 0x103 // ESP_ERR_INVALID_STATE
	erNotFound     = 0x105 // ESP_ERR_NOT_FOUND: no free port/DMA channel
	erTimeout      = 0x107 // ESP_ERR_TIMEOUT: transfer budget exhausted
)

// bmPortCount is the chip's I2S instance count (soc_caps.h: 2).
const bmPortCount = 2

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
	used    bool
	port    int8
	tx      bool
	slave   bool
	state   int8 // 0 registered, 1 ready, 2 running
	gd      int  // AHB-GDMA channel pair
	fill    int  // ring cursor: next descriptor to fill (TX) / drain (RX)
	readOff int  // RX: drain offset inside the current descriptor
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

// cyclesPerMs is the bounded-poll budget scale (the ADC backend's tick:
// mmio.Cycles runs at the 160 MHz cycle count).
const bmCyclesPerMs = 160_000

func bmReg(port int8, off uintptr) uintptr {
	return i2sBase + uintptr(port)*i2sStride + off
}

func bmClk(port int8, off uintptr) uintptr {
	return i2sClkBase + off + uintptr(port)*i2sClkPortStep
}

// bmDelayUS spins approximately us microseconds (the adc backend's tick).
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*160 {
	}
}

// bmRouteOut connects one pad to one output signal: pad function GPIO,
// input buffer on, matrix OUT selector, pad output enable - the gpio
// backend's output route.
func bmRouteOut(pin int32, sig uint32) {
	mux := i2sIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, i2sIoMuxMcuSel)
	mmio.Set32(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	mmio.Write32(i2sGpioBase+i2sGpioOutSel+uintptr(pin)*4, sig&i2sOutSelMask)
	if pin < 32 {
		mmio.Write32(i2sGpioBase+i2sGpioEnW1TS, 1<<uint(pin))
	} else {
		mmio.Write32(i2sGpioBase+0x44, 1<<uint(pin-32))
	}
}

// bmRouteIn connects one pad to one input signal: pad function GPIO,
// matrix IN selector on the signal; no output enable.
func bmRouteIn(pin int32, sig uint32) {
	mux := i2sIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, i2sIoMuxMcuSel)
	mmio.Set32(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	mmio.Write32(i2sGpioBase+i2sGpioInSel+uintptr(sig)*4,
		uint32(pin)&i2sInSelMask|i2sSigInSelB)
}

// bmSigs returns the four matrix signal ids of one port (i2s_periph.c):
// mclk, bclk, ws, sd - on this chip input and output share the id.
func bmSigs(port int8) (mclk, bck, ws, sd uint32) {
	if port == 0 {
		return i2sSigI2S0Mclk, i2sSigI2S0Bck, i2sSigI2S0Ws, i2sSigI2S0Sd
	}
	return i2sSigI2S1Mclk, i2sSigI2S1Bck, i2sSigI2S1Ws, i2sSigI2S1Sd
}

// newChannel is the C.llgo_i2s_new_channel replacement: pick any free
// slot for the direction (I2S_NUM_AUTO), take one AHB-GDMA pair, and
// hand back the opaque handle (slot index + 1).
func newChannel(handle *uintptr, tx int32, slave int32) int32 {
	if handle == nil {
		return erInvalidArg
	}
	// Slots interleave per port: [p0tx p0rx p1tx p1rx] (bmSlotCount = 2
	// ports * 2 directions); the lowest free slot of the wanted direction
	// wins, the I2S_NUM_AUTO pick.
	slots := [2]int{0, 2}
	if tx == 0 {
		slots = [2]int{1, 3}
	}
	for _, i := range slots {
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
		s.slave = slave != 0
		s.state = 0
		s.gd = ch
		s.fill = 0
		s.readOff = 0
		*handle = uintptr(i + 1)
		return 0
	}
	return erNotFound
}

// bmSetSlotShape programs the Philips slot shape on one direction
// (i2s_std.c set_slot:311-352 + i2s_hal.c:167-186).
func bmSetSlotShape(port int8, tx, slave, stereo bool, bits int32) {
	var conf, conf1, tdm uintptr
	if tx {
		conf, conf1, tdm = bmReg(port, i2sRegTxConf), bmReg(port, i2sRegTxConf1), bmReg(port, i2sRegTxTdm)
	} else {
		conf, conf1, tdm = bmReg(port, i2sRegRxConf), bmReg(port, i2sRegRxConf1), bmReg(port, i2sRegRxTdm)
	}
	// Reset the FSM and FIFO (write-one-to-transmit pulses).
	mmio.Set32(conf, i2sConfReset|i2sConfFifoRst)
	// slave_mod from the channel role; the rest mirrors the Philips
	// defaults: bit shift on, left align on, WS idle low, LSB-first off,
	// mono off (mono handled below), big endian off, PDM off, the TDM
	// enable that selects std mode.
	v := mmio.Read32(conf)
	v &^= i2sConfStart | i2sConfChanEq | i2sConfMono | i2sConfBigEnd |
		i2sConfWsPol | i2sConfBitOrder | i2sConfPdmEn
	v |= i2sConfMsbShift | i2sConfLeftAln | i2sConfMonoFst | i2sConfTdmEn
	if slave {
		v |= i2sConfSlaveMod
	}
	if !stereo {
		v |= i2sConfMono
		if tx {
			v |= i2sConfChanEq // copy-mono: both slots carry the same data
		}
	}
	v &^= i2sConfBckDivMsk // bck_div programmed by the clock step
	mmio.Write32(conf, v)
	// CONF1: ws_width, data bits, slot bits and half-sample bits all set
	// to slot_bits, each packed as value-1 (i2s_ll.h:784-843).
	b := uint32(bits)
	mmio.Write32(conf1, (b-1)&i2sConf1WsWidthMsk|
		((b-1)<<14)&i2sConf1BitsModMsk|
		((b-1)<<19)&i2sConf1HalfMsk|
		((b-1)<<27)&i2sConf1ChanBitsMsk)
	// TDM_CTRL: two total slots, stereo enables both slots, mono enables
	// the left slot (i2s_ll_tx_select_std_slot); no skip mask.
	mask := i2sSlotBoth
	if !stereo {
		mask = i2sSlotLeft
	}
	mmio.Write32(tdm, mask&i2sTdmChanEnMsk|1<<16&i2sTdmTotMsk)
}

// bmSetClock programs the port's clock tree for one direction. Master:
// source select XTAL, mclk division via the integer search and the
// div_x/y/z/yn1 packing (with the IDF's small-division-first sequence),
// bck division into CONF. A slave still gets the same coefficients: a
// full-duplex slave samples with the on-chip master's clock
// (i2s_std_calculate_clock treats full_duplex_slave like a master); only
// the mst_clk_sel bind is left with the master.
// bmClockOn turns on the port's bus clock (the register interface) and
// the direction's module clock, and selects the XTAL source. Register
// writes issued before the bus clock is on are dropped, so initStd calls
// this before bmSetSlotShape - otherwise the slot config is lost.
func bmClockOn(port int8, tx bool) {
	ctrl0 := bmClk(port, i2sClkCtrl0Off)
	mmio.Set32(ctrl0, i2sClkApbEn)
	alive := i2sAliveMclkOff
	if port == 1 {
		alive = i2sAliveMclk1Off
	}
	mmio.Set32(i2sAliveBase+alive, i2sAliveMclkEn)
	modCtl := bmClk(port, i2sClkTxCtlOff)
	if !tx {
		modCtl = bmClk(port, i2sClkRxCtlOff)
	}
	mmio.Set32(modCtl, i2sClkModEn)
	// Source select XTAL (clk_src_sel = 0, the I2S_CLK_SRC_DEFAULT map).
	v := mmio.Read32(modCtl)
	v &^= i2sClkSrcMsk
	mmio.Write32(modCtl, v)
}

func bmSetClock(port int8, tx, slave bool, bits int32, rateHz int32) int32 {
	modCtlOff, modDivOff := i2sClkTxCtlOff, i2sClkTxDivOff
	if !tx {
		modCtlOff, modDivOff = i2sClkRxCtlOff, i2sClkRxDivOff
	}
	modCtl := bmClk(port, modCtlOff)
	modDiv := bmClk(port, modDivOff)
	bmClockOn(port, tx)
	// mclk = rate * 256, bclk = rate * 2 * slot_bits (i2s_std.c:39-41).
	mclkHz := uint32(rateHz) * i2sMclkMultiple
	if !mclkDivFeasible(i2sClkSrcXTALHz, mclkHz) {
		return erInvalidArg
	}
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, mclkHz)
	if !ok {
		return erInvalidArg
	}
	// experiment knob: drop the fractional part so the mclk divider is an
	// integer (steady clock, wrong rate) - isolates divider dithering.
	if ForceIntMclkDiv {
		d.numer, d.denom = 0, 0
	}
	x, y, z, yn1 := packMclkDiv(d)
	// mst_clk_sel: S31 routes the mclk signal from TX or RX (i2s_ll.h:238).
	// Only a master binds it; in a full-duplex pair the master's binding
	// stays in force.
	if !slave {
		rc := mmio.Read32(bmClk(port, i2sClkRxCtlOff))
		if tx {
			rc |= i2sClkMstSel
		} else {
			rc &^= i2sClkMstSel
		}
		mmio.Write32(bmClk(port, i2sClkRxCtlOff), rc)
	}
	// Small division first, then the target coefficients, then the
	// integer part (i2s_ll.h:526-574 workaround).
	r := mmio.Read32(modCtl)
	r &^= i2sClkDivNMsk
	r |= 2 << i2sClkDivNSh
	mmio.Write32(modCtl, r)
	mmio.Write32(modDiv, 0) // yn1=0 y=0 z=0 x=0
	mmio.Write32(modDiv, yn1<<27|(z<<18)&i2sClkDivZMsk|(y<<9)&i2sClkDivYMsk|x&i2sClkDivXMsk)
	r &^= i2sClkDivNMsk
	r |= (d.integ << i2sClkDivNSh) & i2sClkDivNMsk
	mmio.Write32(modCtl, r)
	// bck_div = mclk / (rate * 2 * slot_bits), packed as value-1
	// (i2s_ll_tx_set_bck_div_num).
	bclk := uint32(rateHz) * i2sTotalSlots * uint32(bits)
	div := bckDiv(actualMclkHz(i2sClkSrcXTALHz, d), bclk)
	if div < 2 {
		return erInvalidArg
	}
	conf := bmReg(port, i2sRegTxConf)
	if !tx {
		conf = bmReg(port, i2sRegRxConf)
	}
	cv := mmio.Read32(conf)
	cv &^= i2sConfBckDivMsk
	cv |= ((div - 1) << 21) & i2sConfBckDivMsk
	mmio.Write32(conf, cv)
	return 0
}

// bmRoutePins wires the requested pads. Master drives BCLK/WS as outputs;
// a slave takes them as inputs; MCLK (master) and DOUT/DIN follow the
// channel direction (i2s_std.c set_gpio:296-310 + i2s_pdm ... the
// signal table in i2s_periph.c).
func bmRoutePins(s *bmSlot, mclk, bclk, ws, dout, din int32) {
	mclkSig, bckSig, wsSig, sdSig := bmSigs(s.port)
	if !s.tx {
		// RX direction uses the I_BCK/I_WS matrix signals (29/30), TX the
		// O_BCK/O_WS ones (25/27): i2s_periph.c s_rx_bck_sig/s_rx_ws_sig.
		if s.port == 0 {
			bckSig, wsSig = 29, 30
		} else {
			bckSig, wsSig = 35, 36 // I2S1_I_BCK_PAD / I2S1_I_WS_PAD
		}
	}
	out := !s.slave
	if mclk >= 0 && out {
		bmRouteOut(mclk, mclkSig)
	}
	if bclk >= 0 {
		if out {
			bmRouteOut(bclk, bckSig)
		} else {
			bmRouteIn(bclk, bckSig)
		}
	}
	if ws >= 0 {
		if out {
			bmRouteOut(ws, wsSig)
		} else {
			bmRouteIn(ws, wsSig)
		}
	}
	if s.tx && dout >= 0 {
		bmRouteOut(dout, sdSig)
	}
	if !s.tx && din >= 0 {
		bmRouteIn(din, sdSig)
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
	// Slot shape + clocks + pads. The bus clock must be running before the
	// slot registers are written: a write issued while it is gated is
	// dropped (the readback keeps the reset defaults).
	bmClockOn(s.port, s.tx)
	bmSetSlotShape(s.port, s.tx, s.slave, st, bits)
	if e := bmSetClock(s.port, s.tx, s.slave, bits, sampleRateHz); e != 0 {
		return e
	}
	// Full-duplex on one port: TX and RX share the BCLK/WS signals
	// (tx_conf.sig_loopback, i2s_ll_share_bck_ws). Whichever direction is
	// configured second sees the other slot already taken.
	other := s.port * 2
	if s.tx {
		other = s.port*2 + 1
	}
	if bmSlots[other].used && (s.slave || bmSlots[other].slave) {
		mmio.Set32(bmReg(s.port, i2sRegTxConf), i2sConfSigLoop)
	}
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
		mmio.Clear32(bmReg(s.port, i2sRegDest), 1<<1) // tx_destination = GDMA
	} else {
		gdma.ConnectRX(s.gd, trig)
		mmio.Clear32(bmReg(s.port, i2sRegDest), 1<<0)                   // rx_destination = GDMA
		mmio.Write32(bmReg(s.port, i2sRegRxEofNum), uint32(bmBufBytes)) // [15:0]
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
	conf := bmReg(port, i2sRegTxConf)
	if !tx {
		conf = bmReg(port, i2sRegRxConf)
	}
	mmio.Set32(conf, i2sConfUpdate)
	for mmio.Read32(conf)&i2sConfUpdate != 0 {
	}
}

func bmConf(port int8, tx bool) uintptr {
	if tx {
		return bmReg(port, i2sRegTxConf)
	}
	return bmReg(port, i2sRegRxConf)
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
	budget := uint32(timeoutMs) * bmCyclesPerMs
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
	budget := uint32(timeoutMs) * bmCyclesPerMs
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
