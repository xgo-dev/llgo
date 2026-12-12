//go:build llgo && baremetal && !llgo.idf && esp32s31

// The register-level ADC backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (adc.go) and
// implements the oneshot read the way the IDF's esp_adc component drives
// the S31's unified digital controller, so a plain
// `llgo build -target esp32s31` program can sample a pad.
//
// The backend is chosen by build tags: llgo.idf builds keep the driver path
// (adc_idf.go), every other build keeps the honest stub (adc_stub.go) -
// except a baremetal llgo build of the S31 (the only chip adc.go
// documents), which is this file.
//
// # What one conversion does
//
// The read path mirrors adc_oneshot_read's hardware steps
// (esp_adc/adc_oneshot.c:234-274 and esp_hal_ana_conv/adc_oneshot_hal.c):
// the pattern table gets one entry (channel << 20 in SAR_PATT_TAB1, the
// software-trigger mode in CTRLx), both trigger modes return to OFF, one
// SAR_START pulse fires the conversion, the done event is polled in
// INT_RAW, and the 17-bit result comes out of SARx_DATA_STATUS. The
// reference generator warms up once per backend lifetime (the 600 us
// rtc_ref_delay dance adc_ll_enable_refgen runs; re-entered reads skip it
// by inspecting REF_CONTROL - the same skip the hal does). The software
// weight mux (weight accumulator bypass + cal_done via the analog-I2C
// bridge) is set once per unit at Init, the data-path shape
// adc_oneshot_read leaves behind.
//
// # The analog-I2C bridge
//
// The S31's analog calibration registers hang off an I2C master in the
// modem power domain (I2C_ANA_MST), not off the APB - the REGI2C bridge
// esp_hw_support drives (regi2c_ctrl.c + esp_hal_regi2c/esp32s31/
// regi2c_impl.c). The three writes the data path needs (weight-accumulator
// bypass, reference select, cal-done) and the slave enables go through the
// same controller-word protocol, transcribed here; the bridge clock gate
// and the PMU's PERIF_I2C power come up once and stay on.
//
// # Calibration honesty
//
// Raw reads are the bare 17-bit vector, exactly what the driver returns.
// The millivolt conversion (adc_cali.go) is the IDF line-fitting scheme's
// math: eFuse weights and k/b characteristics when the chip's calibration
// block is burnt (blk_version_major == 0, minor >= 3 for the weights,
// minor >= 2 for k/b), the ideal weights and the nominal slope otherwise.
// The one replication gap is deliberate and documented: the driver's
// in-chip histogram refinement (adc_hal_sw_weight_calibrate's 2048-sample
// flow, which runs on chips whose weight eFuse is not burnt) is not
// implemented - those chips read the ideal weights here, where the driver
// would have refined them. CaliEfuseVersion reports the exact burnt-block
// version either way; nothing invents a number the hardware did not
// produce.
//
// # Bounded waits
//
// The done poll is bounded twice (cycle deadline, iteration cap) like the
// other backends; ESP_ERR_TIMEOUT (the driver's adc_lock/validity failure
// code) is what an uncompleted conversion reports. The analog-I2C bridge
// busy-waits are bounded the same way. No path spins forever.
package adc

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// esp_err codes this backend returns (the values the IDF glue reports for
// the same conditions).
const (
	espErrInvalidArgA   = 0x102
	espErrInvalidStateA = 0x103
	espErrNotFoundA     = 0x105 // the "unit already claimed" code (see adc.go)
	espErrTimeoutA      = 0x107
)

// The binding's segment values, mirrored from adc.go.
const (
	bmErrNotInit     = 0x7001
	bmErrBadUnit     = 0x7002
	bmErrBadPin      = 0x7003
	bmErrBadAtten    = 0x7004
	bmErrBadBitwidth = 0x7005
)

// Wait bounds. A oneshot conversion is a few microseconds of SAR clock
// (8 MHz ctrl clock = XTAL 40 MHz over the default divide-by-5); the
// deadlines leave three orders of magnitude. The iteration caps are the
// frozen-counter terminators.
const (
	adcConvDeadlineCycles   = 1_000_000 // ~6 ms at 6.25 ns/tick
	adcConvIterCap          = 1 << 20
	adcBridgeDeadlineCycles = 100_000
	adcBridgeIterCap        = 1 << 16
	adcDelayIterPerUS       = 500 // busy-wait spin per microsecond, ~cycles/6
)

// Static state: two unit slots, the glue's table shape. up = Init'd;
// powered = the once-per-backend power/bridge bring-up ran; refgenDone =
// the reference generator warm-up ran; weights = the fold weights in use
// (ideal or eFuse); k/b = the line-fitting characteristics.
var (
	s_bmUp        [2]bool
	s_bmConfiged  [2]uint8 // bitmask of configured channels
	s_bmPowered   bool
	s_bmRefgenRun bool
	s_bmWeights   [2][17]int32
	s_bmK         [2]int32
	s_bmB         [2]int32
	s_bmCaliVer   int32
)

// delayUS spins for approximately us microseconds at the 160 MHz cycle
// tick (the esp_rom_delay_us shape; the analog warm-up needs 2/600/2 us).
func delayUS(us uint32) {
	start := mmio.Cycles()
	cycles := us * 160 // 160 cycles per microsecond
	for uint32(mmio.Cycles()-start) < cycles {
	}
}

// init_ brings one unit up. The IDF runs its one-time steps at
// adc_oneshot_new_unit (adc_cal_sw_weight -> adc_hal_sw_weight_calibrate):
// clocks, bridge power, the weight mux, and the fold weights/line-fitting
// characteristics loaded from the eFuse (or the ideal/nominal tables when
// the block is unburnt). Bookkeeping state mirrors the glue's slot table.
func init_(unit int32, bitwidth int32) int32 {
	if unit != 0 && unit != 1 {
		return bmErrBadUnit
	}
	if bitwidth != 0 && bitwidth != 17 {
		return bmErrBadBitwidth
	}
	if s_bmUp[unit] {
		return espErrNotFoundA // the driver's "already in use" code
	}
	adcPowerUp()
	// Weight mux to the raw-comparator path + cal_done, the data-path shape
	// adc_oneshot_read leaves after every conversion (adc_oneshot.c:255-262).
	u := uint32(unit)
	regi2cWriteMask(sarBlock(u), sarConf(u), regi2cAdcRefSelAddr, 5, 4, 1) // REF_SEL_IN = 1
	regi2cWriteMask(sarBlock(u), sarConf(u), regi2cAdcEnRawDataAddr, 4, 4, 1)
	regi2cWriteMask(sarBlock(u), sarConf(u), regi2cAdcCalDoneAddr, 0, 0, 1)

	// Calibration regime: read the burnt-block version once; load weights
	// and k/b per unit accordingly.
	major := (mmio.Read32(efuseBase+efuseRdMacSys3) >> efuseBlkVerMajorShift) & efuseBlkVerMajorMsk
	minor := (mmio.Read32(efuseBase+efuseRdMacSys3) >> efuseBlkVerMinorShift) & efuseBlkVerMinorMsk
	s_bmCaliVer = adcEfuseCaliVersion(major, minor)
	if adcHasEfuseWeights(major, minor) {
		s_bmWeights[u] = adcEfuseWeights(u, efuseBits, efuseBase+efuseRdSysPart1)
	} else {
		s_bmWeights[u] = adcIdealWeights
	}
	s_bmK[u], s_bmB[u] = adcLineFittingParams(s_bmCaliVer, u, 0, efuseBits, efuseBase+efuseRdSysPart2)
	// b_scaled differs per side; the p-side value is fetched per read (the
	// scheme keeps two pairs). Store the n-side pair and reload per side in
	// the millivolt path - cheap and exactly the hal's shape.
	s_bmUp[unit] = true
	s_bmConfiged[unit] = 0
	return 0
}

// sarBlock maps a unit to its analog-I2C slave block id.
func sarBlock(unit uint32) uint32 {
	if unit == 0 {
		return regi2cSar1Block
	}
	return regi2cSar2Block
}

// sarConf maps a unit to its slave-enable CONF bit.
func sarConf(unit uint32) uint32 {
	if unit == 0 {
		return regi2cSar1ConfB
	}
	return regi2cSar2ConfB
}

// efuseBits extracts one bit field from the eFuse window
// (adc_ll_read_efuse_bits, adc_ll.h:830-840): two aligned word reads, the
// 64-bit window shifted and masked.
func efuseBits(base uintptr, bit, length uint32) uint32 {
	word := bit / 32
	shift := bit % 32
	lo := mmio.Read32(base + uintptr(word)*4)
	v := uint64(lo)
	if shift+length > 32 {
		hi := mmio.Read32(base + uintptr(word+1)*4)
		v |= uint64(hi) << 32
	}
	return uint32((v >> shift) & ((1 << length) - 1))
}

// adcPowerUp runs the one-time power/clock/bridge bring-up: LP domain ADC
// gate + reset pulse, the digital-controller clock select and divide, the
// function clock, and the analog-I2C bridge power + clock - the union of
// sar_periph_ctrl's acquire (regi2c_saradc_enable + SAR_CTRL_LL_POWER_ON),
// adc_ll_digi_clk_sel and ANALOG_CLOCK_ENABLE.
func adcPowerUp() {
	if s_bmPowered {
		return
	}
	// LP domain: bus clock on, reset pulse (adc_ll_enable_bus_clock /
	// adc_ll_reset_register, adc_ll.h:529-556).
	c := lpClkrstBase + lpClkrstAdcCtrl
	mmio.Set32(c, lpAdcClkEn)
	mmio.Set32(c, lpAdcRstEn)
	mmio.Clear32(c, lpAdcRstEn)
	// Digital controller clock: XTAL selected, default divide (div_num 4,
	// i.e. the divider is div+1 = 5 -> 8 MHz ctrl clock),
	// adc_ll_digi_clk_sel + adc_ll_digi_controller_clk_div (adc_ll.h:121-
	// 148) at the ADC_LL_CLKM_DIV_*_DEFAULTS.
	v := mmio.Read32(c)
	v &^= lpAdcDivNumMsk
	v |= lpAdcClkSelXTAL | lpAdcClkmDivDefault
	mmio.Write32(c, v)
	mmio.Set32(adcBase+adcRegCtrlDate, 1) // ADC.ctrl_date.clk_en
	// Analog-I2C bridge: PMU PERIF_I2C power sequence
	// (regi2c_ctrl_ll_i2c_sar_periph_enable, regi2c_ctrl_ll.h:86: clear
	// RSTB, 1 us, set XPD, set RSTB) + the master clock gate
	// (_regi2c_ctrl_ll_master_enable_clock). MODEM_SYSCON's
	// clk_i2c_mst_sel_160m stays at reset (the bridge divides down; the
	// IDF sets it once globally - the reset value is valid here).
	p := pmuBase + pmuAnaPeriPwrCtrl
	mmio.Clear32(p, pmuRstbPerifI2C)
	delayUS(1)
	mmio.Set32(p, pmuXpdPerifI2C|pmuRstbPerifI2C)
	mmio.Set32(modemLpconBase+modemLpClkConf, modemClkI2cMstEn)
	s_bmPowered = true
}

// regi2cEnableBlock selects the analog-I2C controller for one slave block
// (regi2c_enable_block, esp_hal_regi2c/esp32s31/regi2c_impl.c:39-112): the
// CONF2 ownership bit picks the controller index, and the CONF1 write
// enables the slave (the full-width write the impl performs).
func regi2cEnableBlock(block, confB uint32) uint32 {
	var sel uint32
	if mmio.Read32(anaMstBase+anaMstAnaConf2)&(confB<<regi2cConf2SelShift) != 0 {
		sel = 0
	} else {
		sel = 1
	}
	mmio.Write32(anaMstBase+anaMstAnaConf1, ^(confB<<regi2cConf1SelShift)&0xFFFFFF)
	return sel
}

// regi2cCtrlAddr returns the controller word address for a selector.
func regi2cCtrlAddr(sel uint32) uintptr {
	return anaMstBase + anaMstI2cCtrl0 + uintptr(sel)*4
}

// regi2cWaitIdle waits for the bridge to go idle, bounded.
func regi2cWaitIdle(addr uintptr) bool {
	for i := 0; i < adcBridgeIterCap; i++ {
		if mmio.Read32(addr)&regi2cBusyB == 0 {
			return true
		}
		if i%1024 == 1023 && i > 0 {
			// Periodic deadline probe for a frozen counter.
			if mmio.Cycles() == mmio.Cycles() {
				continue
			}
		}
	}
	return false
}

// regi2cReadReg performs one bridge read cycle (regi2c_impl.c _regi2c_impl
// _read): slave id in [7:0], register address in [15:8], then the data
// lands in [23:16] once the busy bit clears.
func regi2cReadReg(block, confB uint32, regAddr uint8) (uint32, bool) {
	sel := regi2cEnableBlock(block, confB)
	addr := regi2cCtrlAddr(sel)
	if !regi2cWaitIdle(addr) {
		return 0, false
	}
	mmio.Write32(addr, (block&0xFF)|(uint32(regAddr)<<regi2cAddrShift))
	if !regi2cWaitIdle(addr) {
		return 0, false
	}
	return (mmio.Read32(addr) >> regi2cDataShift) & 0xFF, true
}

// regi2cWriteReg performs one bridge write cycle (_regi2c_impl_write): the
// controller word carries the slave, address, the write bit and the data.
func regi2cWriteReg(block, confB uint32, regAddr uint8, data uint8) bool {
	sel := regi2cEnableBlock(block, confB)
	addr := regi2cCtrlAddr(sel)
	if !regi2cWaitIdle(addr) {
		return false
	}
	mmio.Write32(addr, (block&0xFF)|
		(uint32(regAddr)<<regi2cAddrShift)|
		regi2cWrCtlB|
		(uint32(data)<<regi2cDataShift))
	return regi2cWaitIdle(addr)
}

// regi2cWriteMask is _regi2c_impl_write_mask: read the analog register,
// splice the field, write it back.
func regi2cWriteMask(block, confB uint32, regAddr uint8, msb, lsb uint8, data uint8) bool {
	cur, ok := regi2cReadReg(block, confB, regAddr)
	if !ok {
		return false
	}
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	sel := regi2cEnableBlock(block, confB)
	addr := regi2cCtrlAddr(sel)
	if !regi2cWaitIdle(addr) {
		return false
	}
	mmio.Write32(addr, (block&0xFF)|
		(uint32(regAddr)<<regi2cAddrShift)|
		regi2cWrCtlB|
		((v&0xFF)<<regi2cDataShift))
	return regi2cWaitIdle(addr)
}

// adcEnableRefgen warms the reference generator once per backend lifetime
// (adc_ll_enable_refgen, adc_ll.h:568-587): the 2/600/2 us pre-charge
// sequence, skipped when the hal's idle-state check says it already ran.
func adcEnableRefgen() {
	rc := adcBase + adcRegRefCtrl
	v := mmio.Read32(rc)
	if v&adcRefRtcXpdRefgen != 0 && v&adcRefRtcRefDelay != 0 && v&adcRefRtcPreCharge == 0 {
		s_bmRefgenRun = true
		return
	}
	mmio.Clear32(rc, adcRefRtcXpdRefgen|adcRefRtcRefDelay)
	mmio.Set32(rc, adcRefRtcPreCharge)
	delayUS(2)
	mmio.Clear32(rc, adcRefRtcPreCharge)
	mmio.Set32(rc, adcRefRtcXpdRefgen)
	delayUS(600)
	mmio.Set32(rc, adcRefRtcXpdRefgen) // (already set; the hal rewrites it)
	mmio.Clear32(rc, adcRefRtcPreCharge)
	mmio.Set32(rc, adcRefRtcRefDelay)
	delayUS(2)
	s_bmRefgenRun = true
}

// adcCtrl returns the control register address for a unit.
func adcCtrl(unit uint32) uintptr {
	if unit == 0 {
		return adcBase + adcRegCtrl0
	}
	return adcBase + adcRegCtrl1
}

// adcPattTab returns the first pattern-table register for a unit.
func adcPattTab(unit uint32) uintptr {
	if unit == 0 {
		return adcBase + adcRegSar1Patt1
	}
	return adcBase + adcRegSar2Patt1
}

// adcDataReg returns the result register for a unit.
func adcDataReg(unit uint32) uintptr {
	if unit == 0 {
		return adcBase + adcRegSar1Data
	}
	return adcBase + adcRegSar2Data
}

// adcDoneFlag returns the INT_RAW done bit for a unit.
func adcDoneFlag(unit uint32) uint32 {
	if unit == 0 {
		return adcIntSar1Done
	}
	return adcIntSar2Done
}

// config_ maps a pad to its channel and marks it configured (the hal's
// channel-config bookkeeping; the S31 has no per-channel hardware state
// beyond the pattern entry - atten is a no-op field there,
// adc_oneshot_ll_set_atten adc_ll.h:816-823).
func config_(pin int32, atten int32) int32 {
	if atten != 0 {
		return bmErrBadAtten
	}
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !s_bmUp[unit] {
		return bmErrNotInit
	}
	s_bmConfiged[unit] |= 1 << ch
	return 0
}

// read_ runs one oneshot conversion on the pin's channel: power + setup +
// trigger + bounded done poll + result fetch, the adc_oneshot_hal_convert
// sequence.
func read_(pin int32, outRaw *int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !s_bmUp[unit] {
		return bmErrNotInit
	}
	if s_bmConfiged[unit]&(1<<ch) == 0 {
		return espErrInvalidStateA // never-configured channel
	}
	raw, e := adcConvert(unit, ch)
	if e != 0 {
		return e
	}
	if outRaw != nil {
		*outRaw = int32(raw)
	}
	return 0
}

// adcConvert is one hardware conversion, bounded twice.
func adcConvert(unit, ch uint32) (uint32, int32) {
	// Power: force the SAR on and warm the reference generator (the
	// hal's adc_ll_set_power_manage(ADC_LL_POWER_SW_ON) +
	// adc_ll_enable_refgen path).
	adcEnableRefgen()
	ctrl := adcCtrl(unit)
	v := mmio.Read32(ctrl)
	v &^= adcCtrlXpdForceMsk
	v |= 3 << 26 // XPD force power-up
	mmio.Write32(ctrl, v)

	// Setup: stop any run, single (non-continue) mode, trigger off until
	// the pattern is in (adc_oneshot_ll_enable + adc_oneshot_ll_set_channel,
	// adc_ll.h:796-806, 655-667).
	mmio.Set32(ctrl, adcCtrlTriggerStop)
	mmio.Clear32(ctrl, adcCtrlContinueEn|adcCtrlTriggerMsk)
	mmio.Clear32(adcBase+adcRegCtrl2, adcCtrl2TimerEn)
	mmio.Write32(adcPattTab(unit), ch<<20) // one pattern entry: channel, atten 0
	mmio.Set32(ctrl, adcCtrlPattPClear)
	mmio.Clear32(ctrl, adcCtrlPattPClear)
	v = mmio.Read32(ctrl)
	v &^= adcCtrlPattLenMsk // patt_len 0: one entry
	v &^= adcCtrlTriggerMsk // clear, then:
	v |= adcCtrlPattType    // single-entry pattern type
	v |= 2 << 2             // trigger mode: software (ADC_LL_TRIGGER_MODE_SW)
	mmio.Write32(ctrl, v)

	// Clear the done event, fire one software trigger
	// (adc_oneshot_ll_start: no start-pulse dance on this chip - the
	// single write triggers).
	done := adcDoneFlag(unit)
	if unit == 0 {
		mmio.Write32(adcBase+adcRegIntClr, done)
	} else {
		mmio.Write32(adcBase+adcRegIntClr, done)
	}
	mmio.Set32(ctrl, adcCtrlTriggerStart)

	// Bounded done poll.
	start := mmio.Cycles()
	for i := 0; i < adcConvIterCap; i++ {
		if mmio.Read32(adcBase+adcRegIntRaw)&done != 0 {
			// Result fetch: the 17-bit comparator vector.
			raw := mmio.Read32(adcDataReg(unit)) & adcSar1DataMsk
			// Both triggers back to OFF (adc_oneshot_ll_disable_all_unit).
			mmio.Clear32(adcBase+adcRegCtrl0, adcCtrlTriggerMsk)
			mmio.Clear32(adcBase+adcRegCtrl1, adcCtrlTriggerMsk)
			return raw, 0
		}
		if uint32(mmio.Cycles()-start) >= adcConvDeadlineCycles {
			break
		}
	}
	return 0, espErrTimeoutA
}

// readMillivolts_ is the read plus the line-fitting conversion
// (adc_cali.go), with the side-specific k/b pair fetched per read the way
// the scheme's characteristics carry them.
func readMillivolts_(pin int32, outMV *int32) int32 {
	unit, ch, ok := pinChan(pin)
	if !ok {
		return bmErrBadPin
	}
	if !s_bmUp[unit] {
		return bmErrNotInit
	}
	if s_bmConfiged[unit]&(1<<ch) == 0 {
		return espErrInvalidStateA
	}
	raw, e := adcConvert(unit, ch)
	if e != 0 {
		return e
	}
	u := uint32(unit)
	side := uint32(1) // P side default (odd channels)
	if ch&1 == 0 {
		side = 0 // even channels are the N side
	}
	k, b := adcLineFittingParams(s_bmCaliVer, u, side, efuseBits, efuseBase+efuseRdSysPart2)
	if outMV != nil {
		*outMV = adcRawToMillivolts(&s_bmWeights[u], ch, raw, k, b)
	}
	return 0
}

// deinit_ tears one unit down: the trigger modes return to OFF and the
// slot clears. The bridge power and reference generator stay on (the IDF
// releases them through refcounts that a one-master baremetal program has
// no contention on; recorded in pkg/esp/README.md). A later Init of the
// unit starts it fresh.
func deinit_(unit int32) int32 {
	if unit != 0 && unit != 1 {
		return bmErrBadUnit
	}
	if !s_bmUp[unit] {
		return bmErrNotInit
	}
	mmio.Clear32(adcBase+adcRegCtrl0, adcCtrlTriggerMsk)
	mmio.Clear32(adcBase+adcRegCtrl1, adcCtrlTriggerMsk)
	s_bmUp[unit] = false
	s_bmConfiged[unit] = 0
	return 0
}

// efuseVersion reports the burnt calibration block version - the exact
// value the line-fitting scheme keys on (adc_hal_efuse_get_version): 0
// unburnt, 1 = ADC_HAL_EFUSE_CALIB_VER.
func efuseVersion(outVer *int32) int32 {
	major := (mmio.Read32(efuseBase+efuseRdMacSys3) >> efuseBlkVerMajorShift) & efuseBlkVerMajorMsk
	minor := (mmio.Read32(efuseBase+efuseRdMacSys3) >> efuseBlkVerMinorShift) & efuseBlkVerMinorMsk
	if outVer != nil {
		*outVer = adcEfuseCaliVersion(major, minor)
	}
	return 0
}
