//go:build llgo && baremetal && esp32c3

// The register-level C3 ADC backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (adc.go) and
// implements the oneshot read the way the IDF's esp_adc component drives
// the C3's APB_SARADC digital controller (SOC_ADC_DIG_CTRL_SUPPORTED,
// no RTC controller).
//
// # What one conversion does
//
// The C3's oneshot path runs through the APB_SARADC digital controller
// (adc_oneshot_hal_setup / adc_oneshot_hal_convert in
// esp_hal_ana_conv/adc_oneshot_hal.c + esp32c3/include/hal/adc_ll.h):
//
//   - setup: the controller clock source to APB (clk_sel=2, sar_clk_gated=1)
//     with the LL's divider defaults (div_num 15, div_b 1, div_a 0) and the
//     SAR clock divider 1, the attenuation in ONETIME_SAMPLE.onetime_atten,
//     the (unit<<3)|channel selector in ONETIME_SAMPLE.onetime_channel and
//     the default fixed-priority arbiter config (rtc 1, dig 0, pwdet 2: the
//     WiFi/PWDET controller wins);
//   - calibration: the SAR analog front end's DREF field (1) and the
//     per-attenuation initial code (from the calibration eFuse) through the
//     analog-I2C slave 0x69;
//   - convert: clear the unit's done event, enable ONETIME_SAMPLE for the
//     unit, pulse onetime_start for the hardware's minimum capture time
//     (3 us), poll INT_RAW for the done bit, read the data status register
//     (12 bits). On ADC2 the arbiter marks a stolen conversion in the
//     result's channel field bits [16:13]; that and an uncompleted
//     conversion both report ESP_ERR_TIMEOUT.
//
// # Power
//
// Init takes the SAR power domain: on the first acquisition it gates the
// APB_SARADC bus clock, pulses the block reset (saving and restoring the
// two APB_TSENS registers, which live in the same block), enables the
// analog-I2C SAR slave (I2C_SAR_M cleared, ANA_SAR_CFG2_M set in
// ANA_CONFIG/ANA_CONFIG2) and switches the SAR power domain ON
// (sar_clk_gated=1, xpd_sar_force=3). Deinit returns the domain to its FSM
// state and closes the analog-I2C slave when the last unit goes.
//
// # Calibration honesty
//
// Raw reads are the bare 12-bit codes the controller produces. The
// millivolt conversion (adc_cali_c3.go) is the IDF's curve-fitting scheme:
// the per-attenuation eFuse reference point for the linear first step, then
// the shared error polynomial. When the calibration eFuse block is not
// burnt at version 1 the scheme does not exist and ReadMillivolts reports
// ESP_ERR_NOT_SUPPORTED (0x106), exactly like the IDF scheme's creation
// step; CaliEfuseVersion reports the version either way. An unburnt block
// also leaves the hardware initial code at 0 (the IDF would run its
// self-calibration routine there; this backend does not).
//
// # Bounded waits
//
// The done poll, the analog-I2C busy-wait and the start-pulse delay are all
// bounded; an exhausted wait reports ESP_ERR_TIMEOUT (the driver's code for
// an unvalidated conversion). No path spins forever.
package adc

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// esp_err codes this backend returns (the values the IDF driver reports
// for the same conditions).
const (
	espErrInvalidState = 0x103
	espErrNotFound     = 0x105 // the "unit already claimed" code
	espErrNotSupported = 0x106 // calibration eFuse block not burnt
	espErrTimeout      = 0x107
)

// The binding's segment values, mirrored from adc.go.
const (
	bmErrNotInit     = 0x7001
	bmErrBadUnit     = 0x7002
	bmErrBadPin      = 0x7003
	bmErrBadAtten    = 0x7004
	bmErrBadBitwidth = 0x7005
)

// Wait bounds: a oneshot conversion takes microseconds; these leave
// several orders of magnitude and terminate on a frozen counter too.
const (
	c3DoneIterCap   = 1 << 20
	c3Regi2cIterCap = 100_000
	c3StartDelayUs  = 3 // adc_oneshot_hal.c: sample_delay_us at APB 80 MHz
)

// Static state: two unit slots and the SAR power reference count.
var (
	c3Up     [2]bool
	c3Cfg    [2]uint16 // bitmask of channels Config'd on the unit
	c3Atten  [2][5]uint8
	c3PowCnt int32
)

// c3EfuseBits reads one bit field from an eFuse block: blk is
// efuseBlk2Base, bit the field's offset inside the block. Two aligned word
// reads cover fields that cross a word boundary.
func c3EfuseBits(blk uintptr, bit, width uint32) uint32 {
	base := efuseBase + blk
	word := bit / 32
	shift := bit % 32
	v := uint64(mmio.Read32(base + uintptr(word)*4))
	if shift+width > 32 {
		v |= uint64(mmio.Read32(base+uintptr(word+1)*4)) << 32
	}
	return uint32((v >> shift) & ((uint64(1) << width) - 1))
}

// c3Regi2cWaitIdle bounds the analog-I2C busy-wait.
func c3Regi2cWaitIdle() bool {
	for i := 0; i < c3Regi2cIterCap; i++ {
		if mmio.Read32(anaMstCtrl)&regi2cBusyB == 0 {
			return true
		}
	}
	return false
}

// c3Regi2cRead reads one byte register from the I2C_SAR_ADC slave (the
// ROM-era transaction shape: wait idle, issue slave|addr, wait, take data).
func c3Regi2cRead(regAddr uint8) (uint32, bool) {
	if !c3Regi2cWaitIdle() {
		return 0, false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock|uint32(regAddr)<<regi2cAddrShift)
	if !c3Regi2cWaitIdle() {
		return 0, false
	}
	return (mmio.Read32(anaMstCtrl) >> regi2cDataShift) & 0xFF, true
}

// c3Regi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on the I2C_SAR_ADC slave.
func c3Regi2cWriteMask(regAddr, msb, lsb, data uint8) bool {
	cur, ok := c3Regi2cRead(regAddr)
	if !ok {
		return false
	}
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	if !c3Regi2cWaitIdle() {
		return false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock|
		uint32(regAddr)<<regi2cAddrShift|
		regi2cWrCtlB|
		((v&0xFF)<<regi2cDataShift))
	return c3Regi2cWaitIdle()
}

// c3SetField replaces one bit field of a register (mask is unshifted).
func c3SetField(addr uintptr, shift uint, mask, v uint32) {
	cur := mmio.Read32(addr)
	mmio.Write32(addr, (cur&^(mask<<shift))|((v&mask)<<shift))
}

// c3DelayUS spins approximately us microseconds at the linked target's
// counter rate (16 MHz XIP SYSTIMER or 160 MHz SRAM cycle CSR).
func c3DelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*mmio.TicksPerUs() {
	}
}

// c3PowerAcquire mirrors adc_oneshot_new_unit's power path: the APB_SARADC
// bus clock and reset (adc_apb_periph_claim), the analog-I2C SAR slave
// (regi2c_saradc_enable) and, on the first acquisition, the SAR power
// domain ON (sar_clk_gated=1, xpd_sar_force=3).
func c3PowerAcquire() {
	if c3PowCnt == 0 {
		mmio.Set32(sysBase+sysPeripClkEn0, sysSaradcClkEn)
		// The block reset also clears the temperature sensor registers
		// that live in APB_SARADC; keep them across the pulse.
		tsensCtrl := mmio.Read32(apbSaradcBase + sarRegTsensCtrl)
		tsensCtrl2 := mmio.Read32(apbSaradcBase + sarRegTsensCtrl2)
		mmio.Set32(sysBase+sysPeripRstEn0, sysSaradcRst)
		mmio.Clear32(sysBase+sysPeripRstEn0, sysSaradcRst)
		mmio.Write32(apbSaradcBase+sarRegTsensCtrl, tsensCtrl)
		mmio.Write32(apbSaradcBase+sarRegTsensCtrl2, tsensCtrl2)
	}
	mmio.Clear32(anaConfigReg, anaI2cSarForcePD)
	mmio.Set32(anaConfig2Reg, anaI2cSarForcePu)
	c3PowCnt++
	if c3PowCnt == 1 {
		mmio.Set32(apbSaradcBase+sarRegCtrl, sarCtrlSarClkGated)
		c3SetField(apbSaradcBase+sarRegCtrl, sarCtrlXpdSarForceSh, sarCtrlXpdSarForceMsk, sarCtrlXpdSarForceOn)
	}
}

// c3PowerRelease drops the SAR power reference count; the last release
// returns the domain to its FSM state and closes the analog-I2C SAR slave
// and the bus clock.
func c3PowerRelease() {
	c3PowCnt--
	if c3PowCnt > 0 {
		return
	}
	c3PowCnt = 0
	c3SetField(apbSaradcBase+sarRegCtrl, sarCtrlXpdSarForceSh, sarCtrlXpdSarForceMsk, 0)
	mmio.Clear32(anaConfig2Reg, anaI2cSarForcePu)
	mmio.Set32(anaConfigReg, anaI2cSarForcePD)
	mmio.Clear32(sysBase+sysPeripClkEn0, sysSaradcClkEn)
}

// c3PadAnalog mirrors gpio_config_as_analog: leave the pad floating for
// the analog function - input and output disabled, pulls off, MCU_SEL
// back to GPIO.
func c3PadAnalog(pin Pin) {
	pad := ioMuxBase + ioMuxFirstOffset + uintptr(pin)*ioMuxStride
	mmio.Clear32(pad, ioMuxFunIE|ioMuxFunPU|ioMuxFunPD)
	c3SetField(pad, ioMuxMcuSelShift, ioMuxMcuSelMsk>>ioMuxMcuSelShift, ioMuxFuncGpio)
	mmio.Write32(gpioBase+gpioRegEnableW1TC, 1<<pin)
}

// c3ArbiterConfig mirrors adc_hal_arbiter_config(ADC_ARBITER_CONFIG_DEFAULT()):
// mode FIX (fix_priority=1, grant_force=0) and priorities rtc=1, dig=0,
// pwdet=2. With pwdet(2) the highest, the forced winner is the WiFi/PWDET
// controller (wifi_force=1, rtc_force=0, apb_force=0).
func c3ArbiterConfig() {
	addr := apbSaradcBase + sarRegArbCtrl
	mmio.Clear32(addr, arbGrantForce)
	mmio.Set32(addr, arbFixPriority)
	c3SetField(addr, arbRtcPrioShift, arbPrioMsk, 1)
	c3SetField(addr, arbApbPrioShift, arbPrioMsk, 0)
	c3SetField(addr, arbWifiPrioShift, arbPrioMsk, 2)
	mmio.Clear32(addr, arbApbForce|arbRtcForce)
	mmio.Set32(addr, arbWifiForce)
}

// c3Setup mirrors adc_oneshot_hal_setup for the C3's digital controller:
// clock source APB, the controller and SAR clock dividers, attenuation,
// channel selector and the arbiter config.
func c3Setup(unit, ch, atten uint32) {
	clkm := apbSaradcBase + sarRegClkmConf
	c3SetField(clkm, sarClkmClkSelSh, sarClkmClkSelMsk, sarClkSrcAPB)
	mmio.Set32(apbSaradcBase+sarRegCtrl, sarCtrlSarClkGated)
	c3SetField(clkm, 0, sarClkmDivNumMsk, sarClkmDivNumDefault)
	c3SetField(clkm, sarClkmDivBSh, sarClkmDivBMsk, sarClkmDivBDefault)
	c3SetField(clkm, sarClkmDivASh, sarClkmDivAMsk, sarClkmDivADefault)
	c3SetField(apbSaradcBase+sarRegCtrl, sarCtrlSarClkDivSh, sarCtrlSarClkDivMsk, sarClkDivDefault)
	one := apbSaradcBase + sarRegOnetime
	c3SetField(one, sarOneAttenSh, sarOneAttenMsk, atten)
	c3SetField(one, sarOneChanSh, sarOneChanMsk, (unit<<3)|ch)
	c3ArbiterConfig()
}

// c3SetHwCaliCode loads the analog front end's calibration: the DREF field
// (1) and the per-attenuation initial code from the calibration eFuse
// (adc_hal_calibration_init + adc_set_hw_calibration_code).
func c3SetHwCaliCode(unit, atten uint32) {
	if unit == 0 {
		c3Regi2cWriteMask(regi2cSar1DrefAddr, regi2cDrefMsb, regi2cDrefLsb, sarDrefVal)
	} else {
		c3Regi2cWriteMask(regi2cSar2DrefAddr, regi2cDrefMsb, regi2cDrefLsb, sarDrefVal)
	}
	code := c3InitCode(c3CaliVersion(c3EfuseBits), unit, atten, c3EfuseBits)
	msb := uint8(code >> 8)
	lsb := uint8(code & 0xFF)
	if unit == 0 {
		c3Regi2cWriteMask(regi2cSar1InitHighAddr, regi2cInitHighMsb, regi2cInitHighLsb, msb)
		c3Regi2cWriteMask(regi2cSar1InitLowAddr, regi2cInitLowMsb, regi2cInitLowLsb, lsb)
	} else {
		c3Regi2cWriteMask(regi2cSar2InitHighAddr, regi2cInitHighMsb, regi2cInitHighLsb, msb)
		c3Regi2cWriteMask(regi2cSar2InitLowAddr, regi2cInitLowMsb, regi2cInitLowLsb, lsb)
	}
}

// c3ReadRaw runs one conversion on (unit, channel): setup, calibration
// load, start pulse, bounded done poll, result read and the ADC2 arbiter
// flag check.
func c3ReadRaw(unit, ch uint32) (int32, int32) {
	atten := uint32(c3Atten[unit][ch])
	c3Setup(unit, ch, atten)
	c3SetHwCaliCode(unit, atten)

	one := apbSaradcBase + sarRegOnetime
	var event, enable uint32
	if unit == 0 {
		event, enable = sarIntAdc1Done, sarOneAdc1
	} else {
		event, enable = sarIntAdc2Done, sarOneAdc2
	}
	mmio.Write32(apbSaradcBase+sarRegIntClr, event)
	mmio.Set32(one, enable)
	// The onetime_start pulse must stay high for at least three ADC
	// digital controller clock cycles (adc_oneshot_hal.c:110-125).
	mmio.Set32(one, sarOneStart)
	c3DelayUS(c3StartDelayUs)
	mmio.Clear32(one, sarOneStart)
	c3DelayUS(c3StartDelayUs)

	done := false
	for i := 0; i < c3DoneIterCap; i++ {
		if mmio.Read32(apbSaradcBase+sarRegIntRaw)&event != 0 {
			done = true
			break
		}
	}
	if !done {
		mmio.Clear32(one, sarOneAdc1|sarOneAdc2)
		return 0, espErrTimeout
	}
	var rawWord uint32
	if unit == 0 {
		rawWord = mmio.Read32(apbSaradcBase + sarRegData1)
	} else {
		rawWord = mmio.Read32(apbSaradcBase + sarRegData2)
	}
	mmio.Clear32(one, sarOneAdc1|sarOneAdc2)
	if unit == 1 && (rawWord>>13)&0xF > 9 {
		// the arbiter's channel field says a higher-priority controller
		// stole the conversion: the data is invalid
		return 0, espErrTimeout
	}
	return int32(rawWord & 0xFFF), 0
}

// init_ claims one unit and takes the SAR power domain.
func init_(unit, bitwidth int32) int32 {
	if unit < 0 || unit > 1 {
		return bmErrBadUnit
	}
	if bitwidth != int32(BitwidthDefault) && bitwidth != int32(Bitwidth12) {
		return bmErrBadBitwidth
	}
	if c3Up[unit] {
		// the unit is already claimed (s_adc_unit_claim fails)
		return espErrNotFound
	}
	if !mmio.SARAcquire(mmio.SAROwnerADC) {
		// the exclusive pre-RF entropy window owns the SAR block
		return espErrInvalidState
	}
	c3PowerAcquire()
	c3Up[unit] = true
	c3Cfg[unit] = 0
	return 0
}

// config_ maps the pad to its channel, configures the pad for analog use
// and records the channel's attenuation.
func config_(pin, atten int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if atten < int32(Atten0dB) || atten > int32(Atten11dB) {
		return bmErrBadAtten
	}
	if !c3Up[unit] {
		return bmErrNotInit
	}
	c3PadAnalog(Pin(pin))
	c3Atten[unit][ch] = uint8(atten)
	c3Cfg[unit] |= 1 << ch
	return 0
}

// read_ runs one conversion and returns the raw 12-bit code.
func read_(pin int32, outRaw *int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !c3Up[unit] {
		return bmErrNotInit
	}
	if c3Cfg[unit]&(1<<ch) == 0 {
		return espErrInvalidState
	}
	raw, code := c3ReadRaw(unit, ch)
	if code != 0 {
		return code
	}
	*outRaw = raw
	return 0
}

// readMillivolts_ runs one conversion and converts it through the
// curve-fitting scheme.
func readMillivolts_(pin int32, outMV *int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !c3Up[unit] {
		return bmErrNotInit
	}
	if c3Cfg[unit]&(1<<ch) == 0 {
		return espErrInvalidState
	}
	raw, code := c3ReadRaw(unit, ch)
	if code != 0 {
		return code
	}
	ver := c3CaliVersion(c3EfuseBits)
	mv, ok := c3RawToMillivolts(ver, unit, uint32(c3Atten[unit][ch]), raw, c3EfuseBits)
	if !ok {
		return espErrNotSupported
	}
	*outMV = mv
	return 0
}

// deinit_ releases the unit and drops its SAR power reference.
func deinit_(unit int32) int32 {
	if unit < 0 || unit > 1 {
		return bmErrBadUnit
	}
	if !c3Up[unit] {
		return bmErrNotInit
	}
	c3Up[unit] = false
	c3Cfg[unit] = 0
	c3PowerRelease()
	mmio.SARRelease(mmio.SAROwnerADC)
	return 0
}

// efuseVersion reports the calibration eFuse block version
// (esp_efuse_rtc_calib_get_ver).
func efuseVersion(outVer *int32) int32 {
	*outVer = c3CaliVersion(c3EfuseBits)
	return 0
}
