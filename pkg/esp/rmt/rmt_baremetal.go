//go:build llgo && baremetal && esp32s31

// The register-level RMT backend: no ESP-IDF, no FreeRTOS, no C glue. It
// keeps the package's public API byte for byte (rmt.go) and drives the S31's
// RMT group the way the IDF's esp_hal_rmt/esp_driver_rmt pair does, so a
// plain `llgo build -target esp32s31` program can send and receive pulse
// trains.
//
// The group is clocked from the 40 MHz crystal through a divide-by-4 group
// prescaler (rmt_ll_set_group_clock_src(..., integral=4, denom=1, num=0) in
// the LL's parameter order), giving the package's fixed 10 MHz tick. RMT
// memory is accessed directly over APB (SYS_CONF.apb_fifo_mask=1): channel n
// owns 48 words at RMTMEM + n*192.
//
// TX writes the symbols into the channel's memory, resets the read/APB
// pointers, clears the channel's TX_END interrupt bit, starts the transmitter
// (conf_update then tx_start) and polls INT_RAW for TX_END. RX enables the
// receiver with a 100 us idle threshold, polls INT_RAW for RX_END within the
// caller's budget, then takes memory ownership on the APB side
// (mem_owner=0), reads the write cursor from CHmSTATUS and copies the words
// out.
package rmt

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// ticksPerUs is the runtime clock's calibrated tick rate (ticks per
// microsecond): the SYSTIMER runs at 16 MHz on the S31 while the cycle CSR
// varies with the CPU clock, so wait budgets must convert through this
// runtime-provided factor rather than a fixed frequency.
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

// bmInitGroup brings the RMT group up once: clock source XTAL / 4 = 10 MHz,
// memory block forced on, direct APB memory access, register clock forced on,
// pending interrupts cleared.
func bmInitGroup() {
	if s_bmInited {
		return
	}
	// Force the RMT memory power domain on (rmt_ll_mem_force_power_on).
	mem := hpSysBase + hpRmtMemLpCtrl
	mmio.Set32(mem, hpRmtMemForceCtl)
	mmio.Clear32(mem, hpRmtMemLpEn)
	// Group clock: bus clock on, reset pulse, XTAL source, div 4 (num 0 /
	// den 1), functional clock on.
	ctrl := hpClkrstBase + hpClkrstRmtCtrl
	mmio.Set32(ctrl, hpRmtSysClkEn)
	mmio.Set32(ctrl, hpRmtRstEn)
	mmio.Clear32(ctrl, hpRmtRstEn)
	v := mmio.Read32(ctrl)
	v &^= hpRmtClkSrcMsk | hpRmtDivNumMsk | hpRmtNumerMsk | hpRmtDenomMsk
	v |= (uint32(3) << hpRmtDivNumSh) | // divider integral 4 -> field 3
		(uint32(0) << hpRmtNumerSh) |
		(uint32(1) << hpRmtDenomSh) |
		hpRmtClkEn
	mmio.Write32(ctrl, v)
	// SYS_CONF: direct APB memory access, memory clock forced on, memory
	// not forced down, register clock on.
	sc := mmio.Read32(rmtBase + rmtRegSysConf)
	sc |= rmtSysApbFifoMask | rmtSysMemClkForceOn | rmtSysMemForcePu | rmtSysClkEn
	sc &^= rmtSysMemForcePd
	mmio.Write32(rmtBase+rmtRegSysConf, sc)
	// Clear every pending interrupt/event.
	mmio.Write32(rmtBase+rmtRegIntClr, 0xFFFFFFFF)
	s_bmInited = true
}

// bmRouteOut routes a pad to a peripheral output signal (IDF
// gpio_hal_matrix_out shape); the peripheral owns the output enable.
func bmRouteOut(pin int32, sig uint32) {
	mux := ioMuxBase + uintptr(pin)*4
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
		mux := ioMuxBase + uintptr(pin)*4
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

// bmWaitBit polls INT_RAW for bit until timeoutCycles (160 MHz cycle tick)
// or the iteration cap elapses.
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

// configTX_ is the TX-channel configuration backend.
func configTX_(ch int32, pin int32) int32 {
	if ch < 0 || ch > 3 {
		return errBadChannel
	}
	if !bmValidPin(pin) {
		return errBadPin
	}
	bmInitGroup()
	// Reset the channel clock divider, then program CONF0: div 1, one
	// memory block, idle-low output enabled, carrier modulation off.
	mmio.Write32(rmtBase+rmtRegRefCntRst, 1<<uint(ch))
	conf := rmtBase + rmtRegTxConf0Base + uintptr(ch)*4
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
	if ch < 0 || ch > 3 {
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
	// with both durations zero (rmt_tx_mark_eof).
	mmio.Write32(mem+uintptr(len(words))*4, 0)
	conf := rmtBase + rmtRegTxConf0Base + uintptr(ch)*4
	mmio.Set32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	mmio.Clear32(conf, rmtTxMemRdRst|rmtTxApbMemRst)
	doneBit := uint32(1) << (rmtIntTxEndBase + uint(ch))
	mmio.Write32(rmtBase+rmtRegIntClr, doneBit)
	mmio.Set32(conf, rmtTxConfUpdate)
	mmio.Set32(conf, rmtTxStart)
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
	if ch < 4 || ch > 7 {
		return errBadChannel
	}
	if !bmValidPin(pin) {
		return errBadPin
	}
	bmInitGroup()
	rx := ch - 4
	mmio.Write32(rmtBase+rmtRegRefCntRst, 1<<uint(4+rx))
	c0 := rmtBase + rmtRegRxConf0Base + uintptr(rx)*rmtRxConfStride
	v := mmio.Read32(c0)
	v &^= rmtRxDivMsk | rmtRxIdleMsk | rmtRxMemSizeMsk | rmtRxCarrierEn
	v |= 1 // channel clock divider 1
	v |= (rmtRxIdleThres << rmtRxIdleSh) & rmtRxIdleMsk
	v |= 1 << rmtRxMemSizeSh // one memory block (48 symbols)
	mmio.Write32(c0, v)
	c1 := c0 + 4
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
	if ch < 4 || ch > 7 {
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
	rx := ch - 4
	c0 := rmtBase + rmtRegRxConf0Base + uintptr(rx)*rmtRxConfStride
	c1 := c0 + 4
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

	st := mmio.Read32(rmtBase + rmtRegChStatus + uintptr(ch)*4)
	waddr := st & 0x3FF
	startWord := uint32(ch) * MaxSymbols
	count := int32(0)
	if waddr > startWord {
		count = int32(waddr - startWord)
	}
	if count > MaxSymbols {
		count = MaxSymbols
	}
	*n = count
	mem := rmtMemBase + uintptr(ch)*MaxSymbols*4
	for i := int32(0); i < count && int(i) < len(out); i++ {
		out[i] = mmio.Read32(mem + uintptr(i)*4)
	}
	bmRxArm(c1, doneBit)
	return 0
}
