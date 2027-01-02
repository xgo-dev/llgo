//go:build llgo && baremetal && esp32c3

// The register-level RMT backend for the ESP32-C3: no ESP-IDF, no FreeRTOS,
// no C glue. It keeps the package's public API byte for byte (rmt.go).
//
// The C3 is the legacy four-channel RMT controller: two TX channels
// (hardware channels 0,1) and two RX channels (hardware channels 2,3). The
// public Channel numbering is unchanged (TX0..TX3 = 0..3, RX0..RX3 = 4..7),
// so the backend maps RX0/RX1 to hardware channels 2/3 and refuses TX2+ and
// RX2+ with errBadChannel.
//
// The group is clocked from the 40 MHz crystal through a divide-by-4 group
// prescaler (rmt_ll_set_group_clock_src), giving the package's fixed 10 MHz
// tick. RMT memory is accessed directly over APB (SYS_CONF.fifo_mask=1):
// hardware channel n owns 48 words at RMTMEM + n*192.
package rmt

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// ticksPerUs is the runtime clock's calibrated tick rate (ticks per
// microsecond): the C3 XIP target uses the 16 MHz SYSTIMER and the SRAM
// target the 160 MHz cycle CSR, supplied by C.llgoTimeTicksPerUs.
//
//go:linkname ticksPerUs C.llgoTimeTicksPerUs
func ticksPerUs() uint32

var s_bmInited bool

func bmValidPin(pin int32) bool {
	if pin < 0 || pin >= rmtPinCount {
		return false
	}
	return rmtPinGapMask&(uint64(1)<<uint(pin)) == 0
}

// bmInitGroup brings the RMT group up once: chip clock source XTAL / 4 =
// 10 MHz, memory block forced on, direct APB memory access, register clock
// forced on, pending interrupts cleared.
func bmInitGroup() {
	if s_bmInited {
		return
	}
	bmChipInitGroup()
	mmio.Write32(rmtBase+rmtRegIntClr, 0xFFFFFFFF)
	s_bmInited = true
}

// bmRouteOut routes a pad to a peripheral output signal (IDF
// gpio_hal_matrix_out shape); the peripheral owns the output enable.
func bmRouteOut(pin int32, sig uint32) {
	mux := ioMuxBase + ioMuxFirstOffset + uintptr(pin)*ioMuxStride
	v := mmio.Read32(mux)
	v &^= ioMuxMcuSelMsk
	v |= ioMuxMcuSelGpio
	mmio.Write32(mux, v)
	mmio.Write32(gpioBase+gpioFuncOutSelOff+uintptr(pin)*4, sig)
}

// bmRouteIn routes a GPIO or constant to a peripheral input signal.
func bmRouteIn(pin int32, sig uint32, virtHigh bool) {
	var sel uint32
	if pin >= 0 {
		mux := ioMuxBase + ioMuxFirstOffset + uintptr(pin)*ioMuxStride
		v := mmio.Read32(mux)
		v &^= ioMuxMcuSelMsk
		v |= ioMuxMcuSelGpio | ioMuxFunIE
		mmio.Write32(mux, v)
		sel = uint32(pin)
	} else if virtHigh {
		sel = gpioConstHigh
	} else {
		sel = gpioConstLow
	}
	reg := gpioBase + gpioFuncInSelOff + uintptr(sig)*4
	v := mmio.Read32(reg)
	v &^= gpioFuncInSelMsk | gpioFuncInInv
	v |= sel & gpioFuncInSelMsk
	v |= gpioFuncInMatrixSel
	mmio.Write32(reg, v)
}

// bmWaitBit polls INT_RAW for bit until timeoutCycles (mmio.Cycles ticks) or
// the iteration cap elapses.
func bmWaitBit(bit uint32, timeoutCycles uint32) bool {
	start := mmio.Cycles()
	iters := timeoutCycles/4 + 1024
	for i := uint32(0); i < iters; i++ {
		if mmio.Read32(rmtBase+rmtRegIntRaw)&bit != 0 {
			return true
		}
		if mmio.Cycles()-start >= timeoutCycles {
			return false
		}
	}
	return false
}

// bmTxConf returns the TX channel's CONF0 address.
func bmTxConf(ch int32) uintptr {
	return rmtBase + rmtRegTxConf0Base + uintptr(ch)*4
}

// bmRxConf returns the RX channel's CONF0 and CONF1 addresses (rx is the
// hardware RX index 0..1; the C3 RX channels are hardware channels 2,3).
func bmRxConf(rx int32) (c0, c1 uintptr) {
	c0 = rmtBase + rmtRegRxConf0Base + uintptr(rx)*rmtRxConfStride
	return c0, c0 + 4
}

// configTX_ is the TX-channel configuration backend.
func configTX_(ch int32, pin int32) int32 {
	if ch < 0 || ch >= rmtTxChannelCount {
		return errBadChannel
	}
	if !bmValidPin(pin) {
		return errBadPin
	}
	bmInitGroup()
	// Reset the channel clock divider, then program CONF0: div 1, one
	// memory block, idle-low output enabled, carrier modulation off.
	mmio.Write32(rmtBase+rmtRegRefCntRst, 1<<uint(ch))
	conf := bmTxConf(ch)
	v := mmio.Read32(conf)
	v &^= rmtTxDivMsk | rmtTxMemSizeMsk | rmtTxCarrierEn |
		rmtTxConti | rmtTxWrap | rmtTxIdleOutLv
	v |= (1 << rmtTxDivSh) | (1 << rmtTxMemSizeSh) | rmtTxIdleOutEn
	mmio.Write32(conf, v)
	// Reset the read and APB memory pointers.
	mmio.Set32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	mmio.Clear32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	mmio.Set32(conf, rmtTxConfUpdate)
	bmRouteOut(pin, rmtSigOut0+uint32(ch))
	return 0
}

// send_ is the TX-send backend: load the words into channel memory, start
// the transmitter, and wait for TX_END.
func send_(ch int32, words []uint32) int32 {
	if ch < 0 || ch >= rmtTxChannelCount {
		return errBadChannel
	}
	if len(words) == 0 || len(words) > MaxSendSymbols {
		return errTooManySymbols
	}
	bmInitGroup()
	mem := rmtMemBase + uintptr(ch)*MaxSymbols*4
	for i, w := range words {
		mmio.Write32(mem+uintptr(i)*4, w)
	}
	// Zero-duration EOF marker: the transmitter stops when it reads a word
	// with both durations zero.
	mmio.Write32(mem+uintptr(len(words))*4, 0)
	conf := bmTxConf(ch)
	mmio.Set32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	mmio.Clear32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	doneBit := uint32(1) << (rmtIntTxEndBase + uint(ch))
	mmio.Write32(rmtBase+rmtRegIntClr, doneBit)
	mmio.Set32(conf, rmtTxConfUpdate|rmtTxStart)
	timeoutCycles := uint32(1000 * 1000 * ticksPerUs()) // 1 s
	if !bmWaitBit(doneBit, timeoutCycles) {
		return 0x107 // ESP_ERR_TIMEOUT
	}
	mmio.Write32(rmtBase+rmtRegIntClr, doneBit)
	return 0
}

// bmRxArm resets the RX channel's memory pointers, takes memory ownership on
// the receiver side and enables reception, clearing the channel's pending
// RX_END bit first.
func bmRxArm(c1 uintptr, doneBit uint32) {
	mmio.Write32(rmtBase+rmtRegIntClr, doneBit)
	mmio.Set32(c1, rmtRxMemWrRst|rmtRxApbMemRst)
	mmio.Clear32(c1, rmtRxMemWrRst|rmtRxApbMemRst)
	v := mmio.Read32(c1)
	v &^= rmtRxEn
	v |= rmtRxMemOwnerHw
	mmio.Write32(c1, v)
	mmio.Set32(c1, rmtRxConfUpdate)
	mmio.Set32(c1, rmtRxEn)
	mmio.Set32(c1, rmtRxConfUpdate)
}

// configRX_ is the RX-channel configuration backend. It leaves the receiver
// armed, so a Send issued from the same single-threaded program is observed.
func configRX_(ch int32, pin int32) int32 {
	if ch < int32(RX0) || ch >= int32(RX0)+rmtRxChannelCount {
		return errBadChannel
	}
	if !bmValidPin(pin) {
		return errBadPin
	}
	bmInitGroup()
	rx := ch - int32(RX0)
	hwCh := rx + 2 // hardware channel 2 or 3
	mmio.Write32(rmtBase+rmtRegRefCntRst, 1<<uint(hwCh))
	c0, c1 := bmRxConf(rx)
	v := mmio.Read32(c0)
	v &^= rmtRxDivMsk | rmtRxIdleMsk | rmtRxMemSizeMsk | rmtRxCarrierEn
	v |= 1 // channel clock divider 1
	v |= (rmtRxIdleThres << rmtRxIdleSh) & rmtRxIdleMsk
	v |= 1 << rmtRxMemSizeSh // one memory block (48 symbols)
	mmio.Write32(c0, v)
	v = mmio.Read32(c1)
	v &^= rmtRxEn | rmtRxFilterEn | rmtRxWrap
	mmio.Write32(c1, v)
	mmio.Set32(c1, rmtRxConfUpdate)
	bmRouteIn(pin, rmtSigIn0+uint32(rx), false)
	doneBit := uint32(1) << (rmtIntRxEndBase + uint(rx))
	bmRxArm(c1, doneBit)
	return 0
}

// receive_ is the RX-receive backend: wait for the armed receiver's RX_END
// within timeoutMs, then copy up to len(out) words out of channel memory,
// store the total received count in *n, and re-arm for the next reception.
func receive_(ch int32, out []uint32, timeoutMs int32, n *int32) int32 {
	if ch < int32(RX0) || ch >= int32(RX0)+rmtRxChannelCount {
		return errBadChannel
	}
	if n == nil {
		return errBadChannel
	}
	*n = 0
	if timeoutMs < 0 {
		return errBadTimeout
	}
	bmInitGroup()
	rx := ch - int32(RX0)
	hwCh := rx + 2
	_, c1 := bmRxConf(rx)
	doneBit := uint32(1) << (rmtIntRxEndBase + uint(rx))
	cyc := uint64(timeoutMs) * 1000 * uint64(ticksPerUs())
	timeoutCycles := uint32(0xFFFFFFFF)
	if cyc < uint64(timeoutCycles) {
		timeoutCycles = uint32(cyc)
	}
	if !bmWaitBit(doneBit, timeoutCycles) {
		return 0x107 // ESP_ERR_TIMEOUT; the receiver stays armed
	}
	mmio.Write32(rmtBase+rmtRegIntClr, doneBit)
	// Stop reception and hand memory ownership to the APB side.
	v := mmio.Read32(c1)
	v &^= rmtRxEn | rmtRxMemOwnerHw
	mmio.Write32(c1, v)
	mmio.Set32(c1, rmtRxConfUpdate)

	// mem_waddr_ex is the absolute word offset into RMTMEM; the channel's
	// window starts at hwCh*48 (rmt_ll_rx_get_memory_writer_offset).
	st := mmio.Read32(rmtBase + rmtRegRxStatus + uintptr(rx)*4)
	waddr := st & 0x1FF
	startWord := uint32(hwCh) * MaxSymbols
	count := int32(0)
	if waddr > startWord {
		count = int32(waddr - startWord)
	}
	if count > MaxSymbols {
		count = MaxSymbols
	}
	*n = count
	mem := rmtMemBase + uintptr(hwCh)*MaxSymbols*4
	for i := int32(0); i < count && int(i) < len(out); i++ {
		out[i] = mmio.Read32(mem + uintptr(i)*4)
	}
	bmRxArm(c1, doneBit)
	return 0
}
