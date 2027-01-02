//go:build esp32c3 || esp32s3

package i2s

// i2sReg is the register window the I2S chip helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type i2sReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

func bmChipReg(port int8, off uintptr) uintptr {
	return i2sBase + uintptr(port)*i2sStride + off
}

// bmChipSetSlotShape programs the Philips slot shape on one direction
// (i2s_hal.c + i2s_ll.h).
func bmChipSetSlotShape(reg i2sReg, port int8, tx, slave, stereo bool, bits int32) {
	var conf, conf1, tdm uintptr
	if tx {
		conf, conf1, tdm = bmChipReg(port, i2sRegTxConf), bmChipReg(port, i2sRegTxConf1), bmChipReg(port, i2sRegTxTdm)
	} else {
		conf, conf1, tdm = bmChipReg(port, i2sRegRxConf), bmChipReg(port, i2sRegRxConf1), bmChipReg(port, i2sRegRxTdm)
	}
	reg.set(conf, i2sConfReset|i2sConfFifoRst)
	v := reg.read(conf)
	v &^= i2sConfStart | i2sConfSlaveMod | i2sConfChanEq | i2sConfMono |
		i2sConfBigEnd | i2sConfWsPol | i2sConfBitOrder | i2sConfPdmEn
	v |= i2sConfLeftAln | i2sConfMonoFst | i2sConfTdmEn
	if slave {
		v |= i2sConfSlaveMod
	}
	if !stereo {
		v |= i2sConfMono
		if tx {
			v |= i2sConfChanEq
		}
	}
	reg.write(conf, v)
	b := uint32(bits)
	reg.write(conf1, (b-1)&i2sConf1WsWidthMsk|
		((b-1)<<13)&i2sConf1BitsModMsk|
		((b-1)<<18)&i2sConf1HalfMsk|
		((b-1)<<24)&i2sConf1ChanBitsMsk|
		i2sConf1MsbShift)
	mask := i2sSlotBoth
	if !stereo {
		mask = i2sSlotLeft
	}
	reg.write(tdm, mask&i2sTdmChanEnMsk|1<<16&i2sTdmTotMsk)
}

// bmChipSetClock programs the clock tree: XTAL source, fractional mclk
// divider and the bck divider in CONF1.
func bmChipSetClock(reg i2sReg, port int8, tx, slave bool, bits int32, rateHz int32) int32 {
	clkmOff, divOff := i2sRegTxClkm, i2sRegTxDiv
	conf1Off := i2sRegTxConf1
	if !tx {
		clkmOff, divOff, conf1Off = i2sRegRxClkm, i2sRegRxDiv, i2sRegRxConf1
	}
	clkm := bmChipReg(port, clkmOff)
	div := bmChipReg(port, divOff)
	bmChipClockOn(reg, port, tx)
	mclkHz := uint32(rateHz) * i2sMclkMultiple
	if !mclkDivFeasible(i2sClkSrcXTALHz, mclkHz) {
		return erInvalidArg
	}
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, mclkHz)
	if !ok {
		return erInvalidArg
	}
	if ForceIntMclkDiv {
		d.numer, d.denom = 0, 0
	}
	x, y, z, yn1 := packMclkDiv(d)
	// mclk_sel (rx_clkm_conf b29): 0 TX clock, 1 RX clock; a master binds
	// the mclk output to its own module clock (i2s_ll.h:155-166).
	if !slave {
		bmChipBindMclk(reg, port, tx)
	}
	// Small division first (2), zero the fraction, then target.
	v := reg.read(clkm)
	v &^= i2sClkDivNumMsk
	v |= 2 & i2sClkDivNumMsk
	reg.write(clkm, v)
	reg.write(div, 0)
	reg.write(div, yn1<<27|(z<<0)&i2sClkDivZMsk|(y<<9)&i2sClkDivYMsk|x<<18&i2sClkDivXMsk)
	v &^= i2sClkDivNumMsk
	v |= d.integ & i2sClkDivNumMsk
	reg.write(clkm, v)
	bclk := uint32(rateHz) * i2sTotalSlots * uint32(bits)
	bckd := bckDiv(actualMclkHz(i2sClkSrcXTALHz, d), bclk)
	if bckd < 2 || bckd > 64 {
		return erInvalidArg
	}
	conf1 := bmChipReg(port, conf1Off)
	cv := reg.read(conf1)
	cv &^= i2sConf1BckDivMsk
	cv |= ((bckd - 1) << 7) & i2sConf1BckDivMsk
	reg.write(conf1, cv)
	return 0
}

// bmChipBindMclk binds the MCLK output to the TX (tx=true) or RX
// (tx=false) module clock. Full-duplex slaves leave MCLK on the running
// master's clock.
func bmChipBindMclk(reg i2sReg, port int8, tx bool) {
	rxclk := bmChipReg(port, i2sRegRxClkm)
	if tx {
		reg.clear(rxclk, i2sClkMclkSel)
	} else {
		reg.set(rxclk, i2sClkMclkSel)
	}
}

// bmChipRouteOut connects one pad to one output signal.
func bmChipRouteOut(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + i2sIoMuxFirst + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioOutSel+uintptr(pin)*4, sig&i2sOutSelMask)
	if pin < 32 {
		reg.write(i2sGpioBase+i2sGpioEnW1TS, 1<<uint(pin))
	} else {
		reg.write(i2sGpioBase+i2sGpioEn1W1TS, 1<<uint(pin-32))
	}
}

// bmChipRouteIn connects one pad to one input signal.
func bmChipRouteIn(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + i2sIoMuxFirst + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioInSel+uintptr(sig)*4,
		uint32(pin)&i2sInSelMask|i2sSigInSelB)
}

// bmChipSetDmaDest is a no-op on C3/S3: both controllers feed the GDMA
// without a DEST select register.
func bmChipSetDmaDest(reg i2sReg, port int8, tx bool) { _, _, _ = reg, port, tx }
