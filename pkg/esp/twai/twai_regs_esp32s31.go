//go:build esp32s31

// TWAIFD register backend for ESP32-S31. The S31 has two CTU CAN FD style
// controllers (TWAIFD0 at 0x20394000, TWAIFD1 at 0x20395000). This driver
// uses them in classic CAN mode only: FDE stays enabled so the controller
// recognises CAN FD frame format, but FDF is always 0 and only 11/29-bit
// classic frames with up to 8 data bytes are sent or accepted.
//
// Register offsets and bit positions are transcribed from ESP-IDF
// components/soc/esp32s31/register/soc/twaifd_reg.h and twaifd_struct.h.
package twai

const (
	// twaiClockHz is the PLL_F80M clock selected in HP_SYS_CLKRST.
	twaiClockHz uint32 = 80_000_000
	// twaiCyclesPerUS is the RISC-V cycle CSR frequency (160 MHz).
	twaiCyclesPerUS uint32 = 160

	twaiMaxControllers = 2

	twaiS31Base0 uintptr = 0x20394000
	twaiS31Base1 uintptr = 0x20395000

	// HP_SYS_CLKRST TWAI0/1_CTRL0.
	twaiS31ClkrstBase uintptr = 0x20587000
	twaiS31ClkrstOff0 uintptr = 0x10C
	twaiS31ClkrstOff1 uintptr = 0x110
	twaiS31ApbClkEn   uint32  = 1 << 0
	twaiS31ClkSrc2    uint32  = 2 << 1 // PLL_F80M
	twaiS31ClkEn      uint32  = 1 << 3
	twaiS31RstEn      uint32  = 1 << 4

	// HP_SYSTEM CAN0/1_MEM_LP_CTRL: mode=2, lp_en=0, force_ctrl=0.
	twaiS31HpSysBase uintptr = 0x20586000
	twaiS31MemLpOff0 uintptr = 0x228
	twaiS31MemLpOff1 uintptr = 0x2A4

	// GPIO matrix for S31.
	twaiS31GpioBase   uintptr = 0x20583000
	twaiS31GpioOutSel uintptr = 0xAF4
	twaiS31GpioInSel  uintptr = 0x2F4
	twaiS31OutMask    uint32  = 0x1FF
	twaiS31InMask     uint32  = 0xFF
	twaiS31InMatrix   uint32  = 1 << 9
	twaiS31ConstHigh  uint32  = 0x80
	twaiS31PinCount   int     = 62
	twaiS31PinGapMask uint64  = 1<<29 | 1<<41

	// IO_MUX pad function for S31: pad0 at IO_MUX+0x00, 4 bytes per pad.
	twaiS31IomuxBase     uintptr = 0x20582000
	twaiS31IomuxMcuSel   uint32  = 0x7 << 12
	twaiS31IomuxFuncGPIO uint32  = 1
	twaiS31IomuxFunIE    uint32  = 1 << 9
	twaiS31IomuxFunPU    uint32  = 1 << 8
	twaiS31GpioEnW1TS    uintptr = 0x38
	twaiS31GpioEnW1TS1   uintptr = 0x44

	// TWAIFD register offsets.
	twaiS31RegMode      = 0x04
	twaiS31RegStatus    = 0x08
	twaiS31RegCommand   = 0x0C
	twaiS31RegIntStat   = 0x10
	twaiS31RegIntEnaClr = 0x18
	twaiS31RegBTR       = 0x24
	twaiS31RegEwl       = 0x2C
	twaiS31RegRecTec    = 0x30
	twaiS31RegFiltMaskA = 0x3C
	twaiS31RegFiltValA  = 0x40
	twaiS31RegFiltCtrl  = 0x5C
	twaiS31RegRxStatus  = 0x68
	twaiS31RegRxData    = 0x6C
	twaiS31RegTxStatus  = 0x70
	twaiS31RegTxCmd     = 0x74
	twaiS31RegTxBuf0    = 0x100

	// Mode register bits.
	twaiS31ModeRST   = 1 << 0
	twaiS31ModeBMM   = 1 << 1
	twaiS31ModeSTM   = 1 << 2
	twaiS31ModeAFM   = 1 << 3
	twaiS31ModeFDE   = 1 << 4
	twaiS31ModeROM   = 1 << 6
	twaiS31ModeRXBAM = 1 << 9
	twaiS31ModeILBP  = 1 << 21
	twaiS31ModeENA   = 1 << 22
	twaiS31ModeTBFBO = 1 << 25

	// Command register bits.
	twaiS31CmdRRB    = 1 << 2
	twaiS31CmdCDO    = 1 << 3
	twaiS31CmdERCRST = 1 << 4

	// TX buffer commands.
	twaiS31TxCE = 1 << 0
	twaiS31TxCR = 1 << 1
	twaiS31TxCA = 1 << 2
	twaiS31TxB0 = 1 << 8

	// Status bits.
	twaiS31StatusRXNE = 1 << 0
	twaiS31StatusDOR  = 1 << 1
	twaiS31StatusEWL  = 1 << 6

	// TX buffer states.
	twaiS31TxStateOK     = 4
	twaiS31TxStateFailed = 6
	twaiS31TxStateAbort  = 7
	twaiS31TxStateEmpty  = 8
)

func twaiS31Base(ctrl int) uintptr {
	if ctrl == 1 {
		return twaiS31Base1
	}
	return twaiS31Base0
}

func twaiS31ClkrstOff(ctrl int) uintptr {
	if ctrl == 1 {
		return twaiS31ClkrstOff1
	}
	return twaiS31ClkrstOff0
}

func twaiS31MemLpOff(ctrl int) uintptr {
	if ctrl == 1 {
		return twaiS31MemLpOff1
	}
	return twaiS31MemLpOff0
}

func twaiS31Pins(ctrl int) (rxSig, txSig uint32) {
	if ctrl == 1 {
		return 81, 83
	}
	return 80, 80
}

func twaiS31PinValid(pin int32) bool {
	if pin < 0 || int(pin) >= twaiS31PinCount {
		return false
	}
	return twaiS31PinGapMask&(uint64(1)<<uint(pin)) == 0
}

func twaiS31RoutePins(reg hwReg, ctrl int, txPin, rxPin int32, mode Mode) int32 {
	if txPin == -1 {
		if mode != ModeListenOnly {
			return errBadPin
		}
	} else {
		if !twaiS31PinValid(txPin) {
			return errBadPin
		}
		_, txSig := twaiS31Pins(ctrl)
		mux := twaiS31IomuxBase + uintptr(txPin)*4
		reg.clear(mux, twaiS31IomuxMcuSel)
		reg.set(mux, twaiS31IomuxFuncGPIO<<12|twaiS31IomuxFunIE)
		reg.write(twaiS31GpioBase+twaiS31GpioOutSel+uintptr(txPin)*4, txSig&twaiS31OutMask)
		if txPin < 32 {
			reg.write(twaiS31GpioBase+twaiS31GpioEnW1TS, 1<<uint(txPin))
		} else {
			reg.write(twaiS31GpioBase+twaiS31GpioEnW1TS1, 1<<uint(txPin-32))
		}
	}
	rxSig, _ := twaiS31Pins(ctrl)
	inReg := twaiS31GpioBase + twaiS31GpioInSel + uintptr(rxSig)*4
	if rxPin == -1 {
		reg.write(inReg, twaiS31ConstHigh|twaiS31InMatrix)
		return 0
	}
	if !twaiS31PinValid(rxPin) {
		return errBadPin
	}
	mux := twaiS31IomuxBase + uintptr(rxPin)*4
	reg.clear(mux, twaiS31IomuxMcuSel)
	reg.set(mux, twaiS31IomuxFuncGPIO<<12|twaiS31IomuxFunIE|twaiS31IomuxFunPU)
	reg.write(inReg, (uint32(rxPin)&twaiS31InMask)|twaiS31InMatrix)
	return 0
}

func twaiS31WriteFilter(reg hwReg, base uintptr, filter Filter) {
	var mask, val, ctrl uint32
	if !filter.active() {
		mask, val, ctrl = 0, 0, 3 // fanb | fane: accept classic std and ext
	} else if filter.Extended {
		mask = (filter.Mask & 0x1fffffff)
		val = (filter.ID & 0x1fffffff)
		ctrl = 1 << 1 // fane
	} else {
		mask = (filter.Mask & 0x7ff) << 18
		val = (filter.ID & 0x7ff) << 18
		ctrl = 1 << 0 // fanb
	}
	reg.write(base+twaiS31RegFiltMaskA, mask)
	reg.write(base+twaiS31RegFiltValA, val)
	reg.write(base+twaiS31RegFiltCtrl, ctrl)
}

func twaiS31SetOperateCmd(reg hwReg, base uintptr, cmd uint32) bool {
	reg.write(base+twaiS31RegCommand, cmd)
	for i := 0; i < 1000; i++ {
		if reg.read(base+twaiS31RegCommand)&cmd == 0 {
			return true
		}
		reg.delayUS(1)
	}
	return false
}

func twaiS31Init(reg hwReg, cfg *hwConfig) int32 {
	if cfg.controller < 0 || cfg.controller >= twaiMaxControllers {
		return errBadController
	}
	rt, ok := resolveTiming(twaiClockHz, cfg.bitrate, cfg.timing, s31TimingLimits)
	if !ok {
		if cfg.timing != nil {
			return errBadTiming
		}
		return errBadBitrate
	}
	// Validate pins before enabling clocks so a rejected configuration does not
	// leave a controller powered.
	if txPin := cfg.txPin; txPin == -1 {
		if cfg.mode != ModeListenOnly {
			return errBadPin
		}
	} else if !twaiS31PinValid(txPin) {
		return errBadPin
	}
	if cfg.rxPin != -1 && !twaiS31PinValid(cfg.rxPin) {
		return errBadPin
	}

	ctrl := cfg.controller
	base := twaiS31Base(ctrl)
	clk := twaiS31ClkrstBase + twaiS31ClkrstOff(ctrl)
	memlp := twaiS31HpSysBase + twaiS31MemLpOff(ctrl)

	// Leave CAN memory under PMU control in SHUT_DOWN (mode=2) with low
	// power disabled, matching IDF's S31 TWAI bring-up.
	v := reg.read(memlp)
	v = (v &^ 0x0F) | 0x02
	reg.write(memlp, v)
	// Enable APB clock, select PLL_F80M and pulse the controller reset.
	reg.set(clk, twaiS31ApbClkEn|twaiS31ClkSrc2|twaiS31ClkEn)
	reg.set(clk, twaiS31RstEn)
	reg.delayUS(2)
	reg.clear(clk, twaiS31RstEn)
	reg.delayUS(2)

	// Soft-reset the TWAIFD block and wait for the self-clearing RST bit.
	reg.write(base+twaiS31RegMode, twaiS31ModeRST)
	rst := newPollBudget(reg, 1000, 2, reg.cyclesPerUS())
	for reg.read(base+twaiS31RegMode)&twaiS31ModeRST != 0 {
		if !rst.more() {
			return errTxFailed
		}
		reg.delayUS(1)
	}
	// Controller must be disabled while mode/filter settings are written.
	reg.clear(base+twaiS31RegMode, twaiS31ModeENA)

	mode := uint32(twaiS31ModeAFM | twaiS31ModeFDE | twaiS31ModeRXBAM | twaiS31ModeTBFBO)
	switch cfg.mode {
	case ModeListenOnly:
		// Restricted operation mode together with bus monitoring mode avoids
		// dominant acknowledgements / error frames on an absent bus.
		mode |= twaiS31ModeBMM | twaiS31ModeROM
	case ModeSelfTest:
		mode |= twaiS31ModeSTM | twaiS31ModeILBP
	}
	reg.write(base+twaiS31RegMode, mode)

	btr := (rt.propSeg & 0x7f) |
		((rt.tseg1 & 0x3f) << 7) |
		((rt.tseg2 & 0x3f) << 13) |
		((rt.brp & 0xff) << 19) |
		((rt.sjw & 0x1f) << 27)
	reg.write(base+twaiS31RegBTR, btr)
	// No error warning / interrupt sources are used by the polling driver.
	reg.write(base+twaiS31RegIntEnaClr, 0xFFFFFFFF)
	reg.write(base+twaiS31RegIntStat, 0xFFFFFFFF)
	twaiS31WriteFilter(reg, base, cfg.filter)

	if code := twaiS31RoutePins(reg, ctrl, cfg.txPin, cfg.rxPin, cfg.mode); code != 0 {
		return code
	}
	reg.set(base+twaiS31RegMode, twaiS31ModeENA)
	twaiS31WaitIntegration(reg, base)
	return 0
}

func twaiS31BuildFrame(f *Frame, out *[20]uint32) {
	for i := range out {
		out[i] = 0
	}
	dlc := len(f.Data)
	if dlc > 8 {
		dlc = 8
	}
	w0 := uint32(dlc & 0x0f)
	if f.RTR {
		w0 |= 1 << 5
	}
	if f.Extended {
		w0 |= 1 << 6
		// fdf=0, brs=0: classic CAN frame.
		out[1] = f.ID & 0x1fffffff
	} else {
		out[1] = (f.ID & 0x7ff) << 18
	}
	out[0] = w0
	// data starts at word 4; bytes are packed little-endian into words.
	for i := 0; i < dlc; i++ {
		out[4+i/4] |= uint32(f.Data[i]) << uint(8*(i%4))
	}
}

func twaiS31ParseFrame(words *[20]uint32) Frame {
	w0 := words[0]
	dlc := int(w0 & 0x0f)
	if dlc > 8 {
		dlc = 8
	}
	f := Frame{
		Extended: w0&(1<<6) != 0,
		RTR:      w0&(1<<5) != 0,
	}
	if f.Extended {
		f.ID = words[1] & 0x1fffffff
	} else {
		f.ID = (words[1] >> 18) & 0x7ff
	}
	if !f.RTR && dlc > 0 {
		f.Data = make([]byte, dlc)
		for i := 0; i < dlc; i++ {
			f.Data[i] = byte(words[4+i/4] >> uint(8*(i%4)))
		}
	}
	return f
}

func twaiS31TxState(reg hwReg, base uintptr) uint32 {
	return reg.read(base+twaiS31RegTxStatus) & 0x0f
}

func twaiS31FaultBusOff(reg hwReg, base uintptr) bool {
	return reg.read(base+twaiS31RegEwl)&(1<<18) != 0
}

// twaiS31WaitIntegration waits (bounded) for bus integration after enabling
// the controller. Disabling or resetting puts the fault state in bus-off;
// the controller needs 11 consecutive recessive bits on RX before it can
// transmit, so an immediate Send would otherwise return ErrBusOff. On an
// absent or stuck bus the wait is capped and the controller stays bus-off.
func twaiS31WaitIntegration(reg hwReg, base uintptr) {
	p := newPollBudget(reg, 10_000, 2, reg.cyclesPerUS())
	for twaiS31FaultBusOff(reg, base) {
		if !p.more() {
			return
		}
		reg.delayUS(1)
	}
}

func twaiS31ClearTxBuffer(reg hwReg, base uintptr) {
	reg.write(base+twaiS31RegTxCmd, twaiS31TxCE|twaiS31TxB0)
}

func twaiS31AbortTx(reg hwReg, base uintptr) {
	reg.write(base+twaiS31RegTxCmd, twaiS31TxCA|twaiS31TxB0)
}

func twaiS31Send(reg hwReg, ctrl int, f *Frame, self bool, timeoutUS uint32) int32 {
	_ = self // S31 loopback is enabled in the controller mode, not per frame.
	base := twaiS31Base(ctrl)
	if twaiS31FaultBusOff(reg, base) {
		return errBusOff
	}
	// Ensure buffer 0 is empty before mounting a fresh frame.
	if twaiS31TxState(reg, base) != twaiS31TxStateEmpty {
		twaiS31ClearTxBuffer(reg, base)
		wait := newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
		for twaiS31TxState(reg, base) != twaiS31TxStateEmpty {
			if !wait.more() {
				return errTimeout
			}
			reg.delayUS(1)
		}
	}
	var words [20]uint32
	twaiS31BuildFrame(f, &words)
	for i := 0; i < 20; i++ {
		reg.write(base+twaiS31RegTxBuf0+uintptr(i)*4, words[i])
	}
	reg.write(base+twaiS31RegTxCmd, twaiS31TxCR|twaiS31TxB0)
	wait := newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
	for {
		st := twaiS31TxState(reg, base)
		switch st {
		case twaiS31TxStateOK:
			twaiS31ClearTxBuffer(reg, base)
			return 0
		case twaiS31TxStateFailed:
			twaiS31ClearTxBuffer(reg, base)
			if twaiS31FaultBusOff(reg, base) {
				return errBusOff
			}
			return errTxFailed
		case twaiS31TxStateAbort:
			twaiS31ClearTxBuffer(reg, base)
			return errTxFailed
		}
		if twaiS31FaultBusOff(reg, base) {
			return errBusOff
		}
		if !wait.more() {
			twaiS31AbortTx(reg, base)
			return errTimeout
		}
		reg.delayUS(1)
	}
}

func twaiS31Recv(reg hwReg, ctrl int, f *Frame, timeoutUS uint32, filter Filter) int32 {
	base := twaiS31Base(ctrl)
	poll := newPollBudget(reg, timeoutUS, 1, reg.cyclesPerUS())
	for {
		if twaiS31FaultBusOff(reg, base) {
			return errBusOff
		}
		st := reg.read(base + twaiS31RegStatus)
		if st&twaiS31StatusDOR != 0 {
			twaiS31SetOperateCmd(reg, base, twaiS31CmdCDO)
		}
		if st&twaiS31StatusRXNE != 0 {
			var words [20]uint32
			words[0] = reg.read(base + twaiS31RegRxData)
			rwcnt := (words[0] >> 11) & 0x1f
			if rwcnt > 19 {
				rwcnt = 19
			}
			for i := uint32(1); i <= rwcnt; i++ {
				words[i] = reg.read(base + twaiS31RegRxData)
			}
			fr := twaiS31ParseFrame(&words)
			if filterMatches(filter, &fr) {
				*f = fr
				return 0
			}
			if timeoutUS == 0 {
				return errNoMessage
			}
		} else if timeoutUS == 0 {
			return errNoMessage
		}
		if !poll.more() {
			if timeoutUS == 0 {
				return errNoMessage
			}
			return errTimeout
		}
		reg.delayUS(1)
	}
}

func twaiS31Status(reg hwReg, ctrl int, st *Status) int32 {
	base := twaiS31Base(ctrl)
	status := reg.read(base + twaiS31RegStatus)
	ewl := reg.read(base + twaiS31RegEwl)
	rt := reg.read(base + twaiS31RegRecTec)
	st.REC = uint16(rt & 0x1ff)
	st.TEC = uint16((rt >> 16) & 0x1ff)
	st.BusOff = ewl&(1<<18) != 0
	st.ErrorPassive = !st.BusOff && ewl&(1<<17) != 0
	st.ErrorWarning = status&twaiS31StatusEWL != 0
	st.RXOverrun = status&twaiS31StatusDOR != 0
	st.RXMissed = false
	st.RXCount = int((reg.read(base+twaiS31RegRxStatus) >> 4) & 0x7ff)
	switch {
	case st.BusOff:
		st.State = StateBusOff
	case st.ErrorPassive:
		st.State = StateErrorPassive
	default:
		st.State = StateErrorActive
	}
	return 0
}

func twaiS31SetFilter(reg hwReg, ctrl int, filter Filter) int32 {
	base := twaiS31Base(ctrl)
	// Filters can only be changed while the controller is disabled.
	reg.clear(base+twaiS31RegMode, twaiS31ModeENA)
	twaiS31WriteFilter(reg, base, filter)
	reg.set(base+twaiS31RegMode, twaiS31ModeENA)
	twaiS31WaitIntegration(reg, base)
	return 0
}

func twaiS31Recover(reg hwReg, ctrl int, timeoutUS uint32) int32 {
	base := twaiS31Base(ctrl)
	if !twaiS31FaultBusOff(reg, base) {
		return errNotBusOff
	}
	if !twaiS31SetOperateCmd(reg, base, twaiS31CmdERCRST) {
		return errTxFailed
	}
	p := newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
	for twaiS31FaultBusOff(reg, base) {
		if !p.more() {
			return errTimeout
		}
		reg.delayUS(1)
	}
	return 0
}

func twaiS31Close(reg hwReg, ctrl int) int32 {
	base := twaiS31Base(ctrl)
	reg.clear(base+twaiS31RegMode, twaiS31ModeENA)
	twaiS31ClearTxBuffer(reg, base)
	reg.write(base+twaiS31RegIntEnaClr, 0xFFFFFFFF)
	clk := twaiS31ClkrstBase + twaiS31ClkrstOff(ctrl)
	reg.clear(clk, twaiS31ApbClkEn|twaiS31ClkEn)
	reg.set(clk, twaiS31RstEn)
	memlp := twaiS31HpSysBase + twaiS31MemLpOff(ctrl)
	v := reg.read(memlp)
	v = (v &^ 0x0F) | 0x06 // mode=2, lp_en=1
	reg.write(memlp, v)
	return 0
}
