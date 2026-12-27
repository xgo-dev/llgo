//go:build llgo && baremetal && esp32s31

// The register-level PCNT backend: no ESP-IDF, no FreeRTOS, no C glue. It
// keeps the package's public API byte for byte (pcnt.go) and drives the
// S31's two PCNT instances the way the IDF's esp_hal_pcnt/esp_driver_pcnt
// pair does, so a plain `llgo build -target esp32s31` program can count pulses
// on any input pin.
//
// Per group the backend follows pcnt_acquire_group_handle: APB clock gate on,
// module reset pulse, then the unit's clk_en bit, comparator events disabled,
// limits in CONF2, pause+clear via the shared CTRL register. Channel routing
// follows pcnt_new_channel: each channel's pulse (SIG) and control (CTRL)
// signals are connected through the GPIO matrix (or a virtual constant when
// the pin is -1), with optional inversion, and the edge/level actions go into
// the unit's CONF0.
//
// # No interrupts
//
// The baremetal runtime owns mtvec for its exit trap and has no user ISR
// surface, so this backend never enables interrupts. Counting runs in
// hardware; Count reads the unit's 16-bit signed counter, and Clear drives the
// shared CTRL reset pulse.
package pcnt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

var s_groupClocked [2]bool

func bmBase(group int32) uintptr {
	if group == 0 {
		return pcntBase0
	}
	return pcntBase1
}

// bmEnableGroup turns on one PCNT instance's APB clock and pulses its reset.
func bmEnableGroup(group int32) {
	if s_groupClocked[group] {
		return
	}
	ctrl := hpClkrstBase + hpClkrstPcntCtrl
	shift := uint(group) * 3
	mmio.Set32(ctrl, hpPcntApbClkEn<<shift)
	mmio.Set32(ctrl, hpPcntRstEn<<shift)
	mmio.Clear32(ctrl, hpPcntRstEn<<shift)
	s_groupClocked[group] = true
}

func bmValidPin(pin int32) bool {
	if pin < 0 || pin >= pcntPinCount {
		return false
	}
	return pcntPinGapMask&(uint64(1)<<uint(pin)) == 0
}

// bmRouteIn connects a GPIO (or constant level) to one peripheral input
// signal through the GPIO matrix, mirroring gpio_ll_input_enable plus
// gpio_ll_set_input_signal_matrix_source.
func bmRouteIn(pin int32, sig uint32, invert bool, virtHigh bool) {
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
	if invert {
		v |= gpioFuncInInv
	}
	mmio.Write32(reg, v)
}

// init_ is the unit-init backend.
func init_(unit int32, highLimit int32, lowLimit int32, filter uint32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	group := unit / 4
	local := unit % 4
	bmEnableGroup(group)
	base := bmBase(group)
	ctrlReg := base + pcntRegCtrl
	// Enable the module's register clock gate before touching other regs.
	mmio.Set32(ctrlReg, pcntCtrlClkEn)
	u := base + uintptr(local)*pcntUnitStride
	// Disable every comparator event and the glitch filter first.
	v := mmio.Read32(u + pcntRegConf0)
	v &^= pcntConf0EventMsk | pcntConf0FilterEn | pcntConf0FilterThresMsk
	if filter > 0 {
		v |= pcntConf0FilterEn | (filter & pcntConf0FilterThresMsk)
	}
	mmio.Write32(u+pcntRegConf0, v)
	// Limits: high [15:0], low [31:16], both 16-bit signed.
	mmio.Write32(u+pcntRegConf2,
		uint32(uint16(int16(highLimit)))|
			uint32(uint16(int16(lowLimit)))<<16)
	// Pause and clear the counter (the reset bit is a level the driver
	// pulses: set then clear).
	mmio.Set32(ctrlReg, 1<<uint(2*local+1))
	resetBit := uint32(1) << uint(2*local)
	mmio.Set32(ctrlReg, resetBit)
	mmio.Clear32(ctrlReg, resetBit)
	return 0
}

// configChannel_ is the channel-configuration backend.
func configChannel_(unit int32, ch int32,
	edgePin int32, levelPin int32,
	pos, neg, high, low int32,
	invEdge, invLevel int32,
	virtEdge, virtLevel int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	if ch < 0 || ch > 1 {
		return errBadChannel
	}
	if (edgePin < -1 || (edgePin >= 0 && !bmValidPin(edgePin))) ||
		(levelPin < -1 || (levelPin >= 0 && !bmValidPin(levelPin))) {
		return errBadPin
	}
	group := unit / 4
	local := uint32(unit % 4)
	var pulseBase, ctrlBase uint32
	if group == 0 {
		pulseBase, ctrlBase = pcntSigPulseBase0, pcntSigCtrlBase0
	} else {
		pulseBase, ctrlBase = pcntSigPulseBase1, pcntSigCtrlBase1
	}
	off := uint32(ch)*4 + local
	bmRouteIn(edgePin, pulseBase+off, invEdge != 0, virtEdge != 0)
	bmRouteIn(levelPin, ctrlBase+off, invLevel != 0, virtLevel != 0)

	u := bmBase(group) + uintptr(local)*pcntUnitStride
	reg := u + pcntRegConf0
	v := mmio.Read32(reg)
	if ch == 0 {
		v &^= 0x3 << pcntConf0Ch0NegSh
		v &^= 0x3 << pcntConf0Ch0PosSh
		v &^= 0x3 << pcntConf0Ch0HCtrlSh
		v &^= 0x3 << pcntConf0Ch0LCtrlSh
		v |= uint32(neg&0x3) << pcntConf0Ch0NegSh
		v |= uint32(pos&0x3) << pcntConf0Ch0PosSh
		v |= uint32(high&0x3) << pcntConf0Ch0HCtrlSh
		v |= uint32(low&0x3) << pcntConf0Ch0LCtrlSh
	} else {
		v &^= 0x3 << pcntConf0Ch1NegSh
		v &^= 0x3 << pcntConf0Ch1PosSh
		v &^= 0x3 << pcntConf0Ch1HCtrlSh
		v &^= 0x3 << pcntConf0Ch1LCtrlSh
		v |= uint32(neg&0x3) << pcntConf0Ch1NegSh
		v |= uint32(pos&0x3) << pcntConf0Ch1PosSh
		v |= uint32(high&0x3) << pcntConf0Ch1HCtrlSh
		v |= uint32(low&0x3) << pcntConf0Ch1LCtrlSh
	}
	mmio.Write32(reg, v)
	return 0
}

func bmCtrl(unit int32) (uintptr, int32) {
	group := unit / 4
	return bmBase(group) + pcntRegCtrl, unit % 4
}

// start_ resumes counting: clear the unit's pause bit.
func start_(unit int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	reg, local := bmCtrl(unit)
	mmio.Clear32(reg, 1<<uint(2*local+1))
	return 0
}

// stop_ pauses counting: set the unit's pause bit.
func stop_(unit int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	reg, local := bmCtrl(unit)
	mmio.Set32(reg, 1<<uint(2*local+1))
	return 0
}

// clear_ pulses the unit's counter reset bit.
func clear_(unit int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	reg, local := bmCtrl(unit)
	bit := uint32(1) << uint(2*local)
	mmio.Set32(reg, bit)
	mmio.Clear32(reg, bit)
	return 0
}

// count_ reads the unit's signed 16-bit counter.
func count_(unit int32, out *int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	if out == nil {
		return errBadUnit
	}
	group := unit / 4
	local := unit % 4
	reg := bmBase(group) + pcntRegCntBase + uintptr(local)*4
	*out = int32(int16(uint16(mmio.Read32(reg) & 0xFFFF)))
	return 0
}

// deinit_ stops and clears the unit; the group clock stays on so other units
// of the same instance keep working.
func deinit_(unit int32) int32 {
	if unit < 0 || unit >= MaxUnits {
		return errBadUnit
	}
	if e := stop_(unit); e != 0 {
		return e
	}
	return clear_(unit)
}
