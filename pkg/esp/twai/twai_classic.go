//go:build esp32c3 || esp32s3

// Classic TWAI register backend shared by ESP32-C3 and ESP32-S3. The two chips
// expose the same 128-byte TWAI register block; only the system clock/reset
// bit and GPIO matrix mapping live in the chip files.
package twai

// Register offsets inside the TWAI block (ESP-IDF soc/esp32s3/register/soc/
// twai_struct.h; C3 is identical).
const (
	twaiRegMode   = 0x00
	twaiRegCmd    = 0x04
	twaiRegStatus = 0x08
	twaiRegInt    = 0x0C
	twaiRegIntEn  = 0x10
	twaiRegBTR0   = 0x18
	twaiRegBTR1   = 0x1C
	twaiRegEWL    = 0x34
	twaiRegREC    = 0x38
	twaiRegTEC    = 0x3C
	twaiRegACR    = 0x40 // 4 bytes, also TX/RX buffer start
	twaiRegAMR    = 0x50 // 4 bytes
	twaiRegBuf    = 0x40 // 13 byte-wide frame registers, stride 4
	twaiRegRMC    = 0x74
	twaiBufWords  = 13
)

// Mode register bits.
const (
	twaiModeRM  = 1 << 0 // reset mode
	twaiModeLOM = 1 << 1 // listen-only mode
	twaiModeSTM = 1 << 2 // self-test mode
	twaiModeAFM = 1 << 3 // acceptance filter mode (single filter)
)

// Command register bits (write-only, self-clearing).
const (
	twaiCmdTR  = 1 << 0
	twaiCmdAT  = 1 << 1
	twaiCmdRRB = 1 << 2
	twaiCmdCDO = 1 << 3
	twaiCmdSRR = 1 << 4
)

// Status register bits.
const (
	twaiStatusRBS = 1 << 0
	twaiStatusDOS = 1 << 1
	twaiStatusTBS = 1 << 2
	twaiStatusTCS = 1 << 3
	twaiStatusES  = 1 << 6
	twaiStatusBS  = 1 << 7
	twaiStatusMS  = 1 << 8
)

func classicBswap32(v uint32) uint32 {
	return (v>>24)&0xff | (v>>8)&0xff00 | (v<<8)&0xff0000 | (v<<24)&0xff000000
}

// classicWriteFilter programs the single acceptance filter. ACR/AMR are
// byte-swapped into the 4 byte-wide registers, and AMR bit 1 means "don't
// care", so the semantic match mask is inverted into the register value.
func classicWriteFilter(reg hwReg, filter Filter) {
	var code, amr uint32
	if filter.active() {
		if filter.Extended {
			code = (filter.ID & 0x1fffffff) << 3
			amr = ^((filter.Mask & 0x1fffffff) << 3)
		} else {
			code = (filter.ID & 0x7ff) << 21
			amr = ^((filter.Mask & 0x7ff) << 21)
		}
	} else {
		code = 0
		amr = 0xFFFFFFFF
	}
	cs := classicBswap32(code)
	ms := classicBswap32(amr)
	for i := uintptr(0); i < 4; i++ {
		reg.write(twaiBase+twaiRegACR+i*4, (cs>>(8*i))&0xff)
		reg.write(twaiBase+twaiRegAMR+i*4, (ms>>(8*i))&0xff)
	}
	reg.set(twaiBase+twaiRegMode, twaiModeAFM)
}

func classicEnterReset(reg hwReg) bool {
	reg.set(twaiBase+twaiRegMode, twaiModeRM)
	for i := 0; i < 1000; i++ {
		if reg.read(twaiBase+twaiRegMode)&twaiModeRM != 0 {
			return true
		}
		reg.delayUS(1)
	}
	return false
}

func classicExitReset(reg hwReg) bool {
	reg.clear(twaiBase+twaiRegMode, twaiModeRM)
	for i := 0; i < 1000; i++ {
		if reg.read(twaiBase+twaiRegMode)&twaiModeRM == 0 {
			return true
		}
		reg.delayUS(1)
	}
	return false
}

func classicPinValid(pin int32) bool {
	if pin < 0 || int(pin) >= twaiPinCount {
		return false
	}
	return twaiPinGapMask&(uint64(1)<<uint(pin)) == 0
}

func classicRoutePins(reg hwReg, txPin, rxPin int32, mode Mode) int32 {
	if txPin == -1 {
		if mode != ModeListenOnly {
			return errBadPin
		}
	} else {
		if !classicPinValid(txPin) {
			return errBadPin
		}
		mux := twaiIomuxBase + twaiIomuxFirstOff + uintptr(txPin)*twaiIomuxStride
		reg.clear(mux, twaiIomuxMcuSel)
		reg.set(mux, twaiIomuxFuncGPIO<<12|twaiIomuxFunIE)
		reg.write(twaiGpioBase+twaiGpioOutSel+uintptr(txPin)*4, twaiOutSig&twaiOutMask)
		if txPin < 32 {
			reg.write(twaiGpioBase+twaiGpioEnW1TS, 1<<uint(txPin))
		} else {
			reg.write(twaiGpioBase+twaiGpioEnW1TS1, 1<<uint(txPin-32))
		}
	}
	inReg := twaiGpioBase + twaiGpioInSel + uintptr(twaiInSig)*4
	if rxPin == -1 {
		reg.write(inReg, twaiConstHigh|twaiInMatrix)
		return 0
	}
	if !classicPinValid(rxPin) {
		return errBadPin
	}
	mux := twaiIomuxBase + twaiIomuxFirstOff + uintptr(rxPin)*twaiIomuxStride
	reg.clear(mux, twaiIomuxMcuSel)
	reg.set(mux, twaiIomuxFuncGPIO<<12|twaiIomuxFunIE|twaiIomuxFunPU)
	reg.write(inReg, (uint32(rxPin)&twaiInMask)|twaiInMatrix)
	return 0
}

func classicWriteTiming(reg hwReg, rt resolvedTiming) {
	btr0 := ((rt.brp / 2) - 1) | ((rt.sjw - 1) << 14)
	btr1 := (rt.tseg1 - 1) | ((rt.tseg2 - 1) << 4)
	if rt.tripleSample {
		btr1 |= 0x80
	}
	reg.write(twaiBase+twaiRegBTR0, btr0)
	reg.write(twaiBase+twaiRegBTR1, btr1)
}

func classicInit(reg hwReg, cfg *hwConfig) int32 {
	if cfg.controller != 0 {
		return errBadController
	}
	rt, ok := resolveTiming(twaiClockHz, cfg.bitrate, cfg.timing, classicTimingLimits)
	if !ok {
		if cfg.timing != nil {
			return errBadTiming
		}
		return errBadBitrate
	}
	reg.set(twaiSystemBase+twaiSysClkEnOff, twaiSysBit)
	reg.set(twaiSystemBase+twaiSysRstOff, twaiSysBit)
	reg.delayUS(2)
	reg.clear(twaiSystemBase+twaiSysRstOff, twaiSysBit)
	reg.delayUS(2)

	if !classicEnterReset(reg) {
		return errTxFailed
	}
	mode := uint32(twaiModeRM | twaiModeAFM)
	switch cfg.mode {
	case ModeListenOnly:
		mode |= twaiModeLOM
	case ModeSelfTest:
		mode |= twaiModeSTM
	}
	reg.write(twaiBase+twaiRegMode, mode)
	classicWriteTiming(reg, rt)
	reg.write(twaiBase+twaiRegEWL, 96)
	reg.write(twaiBase+twaiRegTEC, 0)
	if cfg.mode == ModeListenOnly {
		// C3 errata: hold REC at 128 before leaving reset so listen-only mode
		// stays error-passive and never drives dominant error frames.
		reg.write(twaiBase+twaiRegREC, 128)
	} else {
		reg.write(twaiBase+twaiRegREC, 0)
	}
	classicWriteFilter(reg, cfg.filter)
	reg.write(twaiBase+twaiRegIntEn, 0)
	_ = reg.read(twaiBase + twaiRegInt)
	if code := classicRoutePins(reg, cfg.txPin, cfg.rxPin, cfg.mode); code != 0 {
		return code
	}
	if !classicExitReset(reg) {
		return errTxFailed
	}
	return 0
}

func classicSend(reg hwReg, f *Frame, self bool, timeoutUS uint32) int32 {
	// Wait for the TX buffer to become free (TBS set), bounded by timeout.
	wait := newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
	for {
		st := reg.read(twaiBase + twaiRegStatus)
		if st&twaiStatusBS != 0 {
			return errBusOff
		}
		if st&twaiStatusTBS != 0 {
			break
		}
		if !wait.more() {
			return errTimeout
		}
		reg.delayUS(1)
	}
	var b [twaiBufWords]byte
	dlc := len(f.Data)
	if dlc > 8 {
		dlc = 8
	}
	info := byte(dlc & 0x0f)
	if self {
		info |= 1 << 4
	}
	if f.RTR {
		info |= 1 << 6
	}
	if f.Extended {
		info |= 1 << 7
	}
	b[0] = info
	if f.Extended {
		id := (f.ID & 0x1fffffff) << 3
		b[1], b[2], b[3], b[4] = byte(id>>24), byte(id>>16), byte(id>>8), byte(id)
		for i := 0; i < dlc; i++ {
			b[5+i] = f.Data[i]
		}
	} else {
		id := (f.ID & 0x7ff) << 5
		b[1], b[2] = byte(id>>8), byte(id)
		for i := 0; i < dlc; i++ {
			b[3+i] = f.Data[i]
		}
	}
	for i := 0; i < twaiBufWords; i++ {
		reg.write(twaiBase+twaiRegBuf+uintptr(i)*4, uint32(b[i]))
	}
	if self {
		reg.write(twaiBase+twaiRegCmd, twaiCmdSRR)
	} else {
		reg.write(twaiBase+twaiRegCmd, twaiCmdTR)
	}
	// Give the command a moment to clear TBS, then wait for the controller to
	// release the buffer and report TCS (success) or an error.
	reg.delayUS(1)
	wait = newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
	for {
		st := reg.read(twaiBase + twaiRegStatus)
		if st&twaiStatusBS != 0 {
			return errBusOff
		}
		if st&twaiStatusTBS != 0 {
			if st&twaiStatusTCS != 0 {
				return 0
			}
			return errTxFailed
		}
		if !wait.more() {
			reg.write(twaiBase+twaiRegCmd, twaiCmdAT)
			return errTimeout
		}
		reg.delayUS(1)
	}
}

func classicReadFrame(reg hwReg) Frame {
	var b [twaiBufWords]byte
	for i := 0; i < twaiBufWords; i++ {
		b[i] = byte(reg.read(twaiBase+twaiRegBuf+uintptr(i)*4) & 0xff)
	}
	ext := b[0]&0x80 != 0
	rtr := b[0]&0x40 != 0
	dlc := int(b[0] & 0x0f)
	if dlc > 8 {
		dlc = 8
	}
	f := Frame{Extended: ext, RTR: rtr}
	if ext {
		id := uint32(b[1])<<24 | uint32(b[2])<<16 | uint32(b[3])<<8 | uint32(b[4])
		f.ID = (id >> 3) & 0x1fffffff
		if !rtr && dlc > 0 {
			f.Data = make([]byte, dlc)
			copy(f.Data, b[5:5+dlc])
		}
	} else {
		id := uint32(b[1])<<8 | uint32(b[2])
		f.ID = (id >> 5) & 0x7ff
		if !rtr && dlc > 0 {
			f.Data = make([]byte, dlc)
			copy(f.Data, b[3:3+dlc])
		}
	}
	return f
}

func classicRecv(reg hwReg, f *Frame, timeoutUS uint32, filter Filter) int32 {
	poll := newPollBudget(reg, timeoutUS, 1, reg.cyclesPerUS())
	for {
		st := reg.read(twaiBase + twaiRegStatus)
		if st&twaiStatusBS != 0 {
			return errBusOff
		}
		if st&twaiStatusDOS != 0 {
			reg.write(twaiBase+twaiRegCmd, twaiCmdCDO)
		}
		if st&twaiStatusMS != 0 {
			reg.write(twaiBase+twaiRegCmd, twaiCmdRRB)
			if timeoutUS == 0 {
				return errNoMessage
			}
		} else if st&twaiStatusRBS != 0 {
			fr := classicReadFrame(reg)
			reg.write(twaiBase+twaiRegCmd, twaiCmdRRB)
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

func classicStatus(reg hwReg, st *Status) int32 {
	status := reg.read(twaiBase + twaiRegStatus)
	tec := uint32(reg.read(twaiBase+twaiRegTEC) & 0xff)
	rec := uint32(reg.read(twaiBase+twaiRegREC) & 0xff)
	st.TEC = uint16(tec)
	st.REC = uint16(rec)
	st.BusOff = status&twaiStatusBS != 0
	st.ErrorPassive = !st.BusOff && (tec >= 128 || rec >= 128)
	st.ErrorWarning = tec >= 96 || rec >= 96
	st.RXOverrun = status&twaiStatusDOS != 0
	st.RXMissed = status&twaiStatusMS != 0
	st.RXCount = int(reg.read(twaiBase+twaiRegRMC) & 0x7f)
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

func classicSetFilter(reg hwReg, filter Filter) int32 {
	if !classicEnterReset(reg) {
		return errTxFailed
	}
	classicWriteFilter(reg, filter)
	if !classicExitReset(reg) {
		return errTxFailed
	}
	return 0
}

func classicRecover(reg hwReg, timeoutUS uint32) int32 {
	if reg.read(twaiBase+twaiRegStatus)&twaiStatusBS == 0 {
		return errNotBusOff
	}
	// Bus-off recovery is initated by entering and leaving reset mode; the
	// controller becomes error-active after 128x11 recessive bits.
	if !classicEnterReset(reg) {
		return errTxFailed
	}
	reg.write(twaiBase+twaiRegTEC, 0)
	reg.write(twaiBase+twaiRegREC, 0)
	if !classicExitReset(reg) {
		return errTxFailed
	}
	p := newPollBudget(reg, timeoutUS, 2, reg.cyclesPerUS())
	for {
		if reg.read(twaiBase+twaiRegStatus)&twaiStatusBS == 0 {
			return 0
		}
		if !p.more() {
			return errTimeout
		}
		reg.delayUS(1)
	}
}

func classicClose(reg hwReg) int32 {
	_ = classicEnterReset(reg)
	reg.write(twaiBase+twaiRegIntEn, 0)
	reg.write(twaiBase+twaiRegBTR0, 0)
	reg.clear(twaiSystemBase+twaiSysClkEnOff, twaiSysBit)
	return 0
}
