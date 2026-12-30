//go:build llgo && baremetal && esp32s3

// The register-level S3 ADC backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (adc.go) and
// implements the oneshot read the way the IDF's esp_adc component drives
// the S3's RTC SAR controller, so a plain `llgo build -target esp32s3`
// program can sample a pad.
//
// # What one conversion does
//
// The S3's oneshot path runs through the RTC SAR controller in SENS, not
// the APB digital controller (adc_oneshot_hal_setup / adc_oneshot_ll_* in
// esp_hal_ana_conv/esp32s3/include/hal/adc_ll.h):
//
//   - setup: the unit's SAR clock divider to 1, data inversion off (and
//     for ADC2 the PWDET cct to 4), the channel's 2-bit attenuation in
//     SAR_ATTENn, the pad bitmap to 1<<channel in SAR_MEASn_CTRL2, and the
//     controller: ADC1 to RTC (sar1_dig_force=0, start_force=1,
//     en_pad_force=1), ADC2 to the arbiter (start_force=1, en_pad_force=1)
//     with the default fixed-priority arbiter config (rtc 1, dig 0, pwdet
//     2: the WiFi/PWDET controller wins);
//   - calibration: the SAR analog front end's DREF field to 4 and the
//     per-attenuation initial code (from the calibration eFuse) through
//     the analog-I2C slave 0x69;
//   - convert: pulse measN_start_sar 0 -> 1 (after ADC1's meas_status is
//     idle), poll measN_done_sar, read measN_data_sar. On ADC2 the arbiter
//     marks a stolen conversion in the result's flag bits [15:14]; that
//     and an uncompleted conversion both report ESP_ERR_TIMEOUT.
//
// # Power
//
// Init takes the SAR power domain (sar_periph_ctrl_adc_oneshot_power_acquire):
// the analog-I2C SAR slave's power gates (I2C_SAR_M cleared, ANA_SAR_CFG2_M
// set in ANA_CONFIG/ANA_CONFIG2) and, on the first acquisition, the SENS
// saradc_clk_en gate plus force_xpd_sar = 3. Deinit releases the reference
// count and returns the domain to the FSM state when the last unit goes.
// The APB_SARADC bus clock (SYSTEM.perip_clk_en0.apb_saradc_clk_en) is on
// out of reset and the S3's oneshot path does not claim it
// (ADC_LL_NEED_APB_PERIPH_CLAIM = 0).
//
// # Calibration honesty
//
// Raw reads are the bare 12-bit codes the controller produces. The
// millivolt conversion (adc_cali_s3.go) is the IDF's curve-fitting scheme:
// the eFuse reference point (850 mV at the recorded digi code) for the
// linear first step, then the per-unit/attenuation error polynomial. When
// the calibration eFuse block is not burnt at version 1 the scheme does
// not exist and ReadMillivolts reports ESP_ERR_NOT_SUPPORTED (0x106),
// exactly like the IDF scheme's creation step; CaliEfuseVersion reports
// the version either way.
//
// # Bounded waits
//
// The done poll, the ADC1 idle wait and the analog-I2C busy-wait are all
// bounded; an exhausted wait reports ESP_ERR_TIMEOUT (the driver's code
// for an unvalidated conversion). No path spins forever.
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
	s3DoneIterCap   = 1 << 20
	s3IdleIterCap   = 1 << 16
	s3Regi2cIterCap = 100_000
)

// Static state: two unit slots and the SAR power reference count.
var (
	s3Up     [2]bool
	s3Cfg    [2]uint16 // bitmask of channels Config'd on the unit
	s3Atten  [2][10]uint8
	s3PowCnt int32
)

// s3EfuseBits reads one bit field from an eFuse block: blk is efuseBlk1Base
// or efuseBlk2Base (relative to efuseBase), bit the field's offset inside
// the block. Two aligned word reads cover fields that cross a word
// boundary.
func s3EfuseBits(blk uintptr, bit, width uint32) uint32 {
	base := efuseBase + blk
	word := bit / 32
	shift := bit % 32
	v := uint64(mmio.Read32(base + uintptr(word)*4))
	if shift+width > 32 {
		v |= uint64(mmio.Read32(base+uintptr(word+1)*4)) << 32
	}
	return uint32((v >> shift) & ((uint64(1) << width) - 1))
}

// s3Regi2cWaitIdle bounds the analog-I2C busy-wait.
func s3Regi2cWaitIdle() bool {
	for i := 0; i < s3Regi2cIterCap; i++ {
		if mmio.Read32(anaMstCtrl)&regi2cBusyB == 0 {
			return true
		}
	}
	return false
}

// s3Regi2cRead reads one byte register from the I2C_SAR_ADC slave (the
// ROM-era transaction shape: wait idle, issue slave|addr, wait, take data).
func s3Regi2cRead(regAddr uint8) (uint32, bool) {
	if !s3Regi2cWaitIdle() {
		return 0, false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock|uint32(regAddr)<<regi2cAddrShift)
	if !s3Regi2cWaitIdle() {
		return 0, false
	}
	return (mmio.Read32(anaMstCtrl) >> regi2cDataShift) & 0xFF, true
}

// s3Regi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on the I2C_SAR_ADC slave.
func s3Regi2cWriteMask(regAddr, msb, lsb, data uint8) bool {
	cur, ok := s3Regi2cRead(regAddr)
	if !ok {
		return false
	}
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	if !s3Regi2cWaitIdle() {
		return false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock|
		uint32(regAddr)<<regi2cAddrShift|
		regi2cWrCtlB|
		((v&0xFF)<<regi2cDataShift))
	return s3Regi2cWaitIdle()
}

// s3SetField replaces one bit field of a register (the SENS field writes
// the IDF's LL helpers do).
func s3SetField(addr uintptr, shift, mask, v uint32) {
	cur := mmio.Read32(addr)
	mmio.Write32(addr, (cur&^(mask<<shift))|((v&mask)<<shift))
}

// s3PowerAcquire mirrors sar_periph_ctrl_adc_oneshot_power_acquire: enable
// the analog-I2C SAR slave and, on the first acquisition, switch the SAR
// power domain ON (saradc_clk_en gate + force_xpd_sar = 3).
func s3PowerAcquire() {
	mmio.Clear32(anaConfigReg, anaI2cSarForcePD)
	mmio.Set32(anaConfig2Reg, anaI2cSarForcePu)
	s3PowCnt++
	if s3PowCnt == 1 {
		mmio.Set32(sensBase+sensRegPeriClkGate, sensSaradcClkEn)
		mmio.Clear32(sensBase+sensRegPowerXpdSar, sensForceXpdSarMsk)
		mmio.Set32(sensBase+sensRegPowerXpdSar, sensForceXpdSarOn)
	}
}

// s3PowerRelease drops the SAR power reference count; the last release
// returns the domain to its FSM state (force_xpd_sar = 0) and closes the
// analog-I2C SAR slave.
func s3PowerRelease() {
	s3PowCnt--
	if s3PowCnt <= 0 {
		s3PowCnt = 0
		mmio.Clear32(sensBase+sensRegPowerXpdSar, sensForceXpdSarMsk)
		mmio.Clear32(anaConfig2Reg, anaI2cSarForcePu)
	}
}

// s3PadAnalog mirrors gpio_config_as_analog: leave the pad floating for
// the analog function - input and output disabled, pulls off, MCU_SEL
// back to GPIO. GPIO19/20 are the USB-Serial/JTAG pads; selecting the GPIO
// function also turns the USB pad off (gpio_ll_func_sel).
func s3PadAnalog(pin Pin) {
	pad := ioMuxBase + ioMuxFirstOffset + uintptr(pin)*ioMuxStride
	mmio.Clear32(pad, ioMuxFunIE|ioMuxFunPU|ioMuxFunPD)
	s3SetField(pad, ioMuxMcuSelShift, ioMuxMcuSelMsk>>ioMuxMcuSelShift, ioMuxFuncGpio)
	if pin < 32 {
		mmio.Write32(gpioBase+gpioRegEnableW1TC, 1<<pin)
	}
	sel := gpioBase + gpioRegFuncOutSel + uintptr(pin)*4
	mmio.Clear32(sel, gpioFuncOenInvSel)
	mmio.Set32(sel, gpioFuncOenSel)
	if pin == usbPinDM || pin == usbPinDP {
		mmio.Clear32(usbJtagBase+usbJtagConf0, usbJtagUsbPadEnable)
	}
}

// s3ArbiterConfig mirrors adc_hal_arbiter_config(ADC_ARBITER_CONFIG_DEFAULT()):
// mode FIX (fix_priority=1, grant_force=0) and priorities rtc=1, dig=0,
// pwdet=2. With pwdet(2) the highest, the forced winner is the WiFi/PWDET
// controller (wifi_force=1, rtc_force=0, apb_force=0).
func s3ArbiterConfig() {
	addr := apbSaradcBase + apbRegArbCtrl
	mmio.Clear32(addr, arbGrantForce)
	mmio.Set32(addr, arbFixPriority)
	s3SetField(addr, arbRtcPrioShift, arbPrioMsk, 1)
	s3SetField(addr, arbApbPrioShift, arbPrioMsk, 0)
	s3SetField(addr, arbWifiPrioShift, arbPrioMsk, 2)
	mmio.Clear32(addr, arbApbForce|arbRtcForce)
	mmio.Set32(addr, arbWifiForce)
}

// s3Setup mirrors adc_oneshot_hal_setup for the S3's RTC SAR controller:
// clock divider, data inversion, attenuation, channel bitmap, controller
// selection and the arbiter config.
func s3Setup(unit, ch, atten uint32) {
	if unit == 0 {
		s3SetField(sensBase+sensRegReader1Ctrl, sensClkDivShift, sensClkDivMsk, sarClkDivDefault)
		mmio.Clear32(sensBase+sensRegReader1Ctrl, sensSar1DataInv)
		s3SetField(sensBase+sensRegAtten1, ch*2, 0x3, atten)
		s3SetField(sensBase+sensRegMeas1Ctrl2, sensEnPadShift, sensEnPadMsk, 1<<ch)
		// controller RTC: dig_force=0, start_force=1, en_pad_force=1
		mmio.Clear32(sensBase+sensRegMeas1Mux, sensSar1DigForce)
		mmio.Set32(sensBase+sensRegMeas1Ctrl2, sensStartForce|sensEnPadForce)
	} else {
		s3SetField(sensBase+sensRegReader2Ctrl, sensClkDivShift, sensClkDivMsk, sarClkDivDefault)
		mmio.Clear32(sensBase+sensRegReader2Ctrl, sensSar2DataInv)
		s3SetField(sensBase+sensRegMeas2Mux, sensPwdetCctShift, sensPwdetCctMsk, sensPwdetCctDefault)
		s3SetField(sensBase+sensRegAtten2, ch*2, 0x3, atten)
		s3SetField(sensBase+sensRegMeas2Ctrl2, sensEnPadShift, sensEnPadMsk, 1<<ch)
		// controller arbiter: start_force=1, en_pad_force=1
		mmio.Set32(sensBase+sensRegMeas2Ctrl2, sensStartForce|sensEnPadForce)
	}
	s3ArbiterConfig()
}

// s3SetHwCaliCode loads the analog front end's calibration: the DREF field
// (4) and the per-attenuation initial code from the calibration eFuse
// (adc_hal_calibration_init + adc_set_hw_calibration_code).
func s3SetHwCaliCode(unit, atten uint32) {
	if unit == 0 {
		s3Regi2cWriteMask(regi2cSar1DrefAddr, regi2cDrefMsb, regi2cDrefLsb, 4)
	} else {
		s3Regi2cWriteMask(regi2cSar2DrefAddr, regi2cDrefMsb, regi2cDrefLsb, 4)
	}
	code := s3InitCode(s3CaliVersion(s3EfuseBits), unit, atten, s3EfuseBits)
	msb := uint8(code >> 8)
	lsb := uint8(code & 0xFF)
	if unit == 0 {
		s3Regi2cWriteMask(regi2cSar1InitHighAddr, regi2cInitHighMsb, regi2cInitHighLsb, msb)
		s3Regi2cWriteMask(regi2cSar1InitLowAddr, regi2cInitLowMsb, regi2cInitLowLsb, lsb)
	} else {
		s3Regi2cWriteMask(regi2cSar2InitHighAddr, regi2cInitHighMsb, regi2cInitHighLsb, msb)
		s3Regi2cWriteMask(regi2cSar2InitLowAddr, regi2cInitLowMsb, regi2cInitLowLsb, lsb)
	}
}

// s3ReadRaw runs one conversion on (unit, channel): setup, calibration
// load, start, bounded done poll, result read and the ADC2 arbiter flag
// check.
func s3ReadRaw(unit, ch uint32) (int32, int32) {
	atten := uint32(s3Atten[unit][ch])
	s3Setup(unit, ch, atten)
	s3SetHwCaliCode(unit, atten)

	ctrl2 := sensBase + sensRegMeas1Ctrl2
	if unit == 1 {
		ctrl2 = sensBase + sensRegMeas2Ctrl2
	} else {
		// ADC1 start waits for the conversion engine to go idle.
		for i := 0; i < s3IdleIterCap; i++ {
			v := mmio.Read32(sensBase+sensRegSlaveAddr1) >> sensMeasStatusShift
			if v&sensMeasStatusMsk == 0 {
				break
			}
		}
	}
	mmio.Clear32(ctrl2, sensStartSar)
	mmio.Set32(ctrl2, sensStartSar)

	done := false
	for i := 0; i < s3DoneIterCap; i++ {
		if mmio.Read32(ctrl2)&sensDoneSar != 0 {
			done = true
			break
		}
	}
	if !done {
		return 0, espErrTimeout
	}
	raw := mmio.Read32(ctrl2) & sensDataSarMsk
	if unit == 1 && raw>>14 != 0 {
		// the arbiter's flag says a higher-priority controller stole the
		// conversion: the data is invalid
		return 0, espErrTimeout
	}
	return int32(raw), 0
}

// init_ claims one unit and takes the SAR power domain.
func init_(unit, bitwidth int32) int32 {
	if unit < 0 || unit > 1 {
		return bmErrBadUnit
	}
	if bitwidth != int32(BitwidthDefault) && bitwidth != int32(Bitwidth12) {
		return bmErrBadBitwidth
	}
	if s3Up[unit] {
		// the unit is already claimed (s_adc_unit_claim fails)
		return espErrNotFound
	}
	s3PowerAcquire()
	s3Up[unit] = true
	s3Cfg[unit] = 0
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
	if !s3Up[unit] {
		return bmErrNotInit
	}
	s3PadAnalog(Pin(pin))
	s3Atten[unit][ch] = uint8(atten)
	s3Cfg[unit] |= 1 << ch
	return 0
}

// read_ runs one conversion and returns the raw 12-bit code.
func read_(pin int32, outRaw *int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !s3Up[unit] {
		return bmErrNotInit
	}
	if s3Cfg[unit]&(1<<ch) == 0 {
		return espErrInvalidState
	}
	raw, code := s3ReadRaw(unit, ch)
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
	if !s3Up[unit] {
		return bmErrNotInit
	}
	if s3Cfg[unit]&(1<<ch) == 0 {
		return espErrInvalidState
	}
	raw, code := s3ReadRaw(unit, ch)
	if code != 0 {
		return code
	}
	ver := s3CaliVersion(s3EfuseBits)
	mv, ok := s3RawToMillivolts(ver, unit, uint32(s3Atten[unit][ch]), raw, s3EfuseBits)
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
	if !s3Up[unit] {
		return bmErrNotInit
	}
	s3Up[unit] = false
	s3Cfg[unit] = 0
	s3PowerRelease()
	return 0
}

// efuseVersion reports the calibration eFuse block version
// (esp_efuse_rtc_calib_get_ver).
func efuseVersion(outVer *int32) int32 {
	*outVer = s3CaliVersion(s3EfuseBits)
	return 0
}
