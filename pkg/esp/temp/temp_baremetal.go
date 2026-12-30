//go:build llgo && baremetal && esp32s31

// The register-level temperature backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (temp.go) and
// drives the S31's tsens block the way the IDF's esp_driver_tsens
// component does, so a plain `llgo build -target esp32s31` program can
// read the die temperature.
//
// The backend is chosen by build tags: llgo.idf builds keep the driver
// path (temp_idf.go), every other build keeps the honest stub (temp_stub.
// go) - except a baremetal llgo build of the S31 (the only chip temp.go
// documents), which is this file.
//
// # What one reading does
//
// Install walks the driver's selection: the attribute table sorted by
// error bound, the first row whose range covers the requested window
// wins, and its REGI2C DAC value programs the analog range through the
// modem-domain analog-I2C bridge (the PERIF slave 0x69's TSENS_DAC
// register, the same controller-word protocol the adc backend drives;
// replicated here per the pkg/esp dependency-free rule, with the bridge
// clock gate and the PMU PERIF_I2C power coming up once). The eFuse
// carries the per-chip trim: a 10-bit signed-magnitude deltaT in
// tenths of a degree, folded in at read time.
//
// Read follows temperature_sensor_hal_get_degree + parse_temp_sensor_
// raw_value: the 8-bit measurement out of TSENS.ctrl, the integer
// conversion (4386*out - 278800*offset - 205200) / 10000 for the current
// range row, then the recorded-range check - out of record the branch
// chain picks another row, reprograms the DAC, waits the 300 us the
// analog settles in and re-reads; finally the eFuse trim applies as
// celsius = degree - deltaT/10, and anything outside -40..125 reports
// ESP_FAIL like the driver.
//
// The division arithmetic is pure integer (C truncation semantics, which
// Go shares) and the table walk is pure data, so both are host-tested in
// temp_regs_test.go.
package temp

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// esp_err codes this backend returns (the values the IDF glue reports
// for the same conditions); the package's own 0x72xx segment lives in
// temp.go.
const (
	erInvalidArg   = 0x102 // ESP_ERR_INVALID_ARG: a window no row covers
	erInvalidState = 0x103 // ESP_ERR_INVALID_STATE: wrong fsm state
	erFail         = -1    // ESP_FAIL: reading outside -40..125
)

var (
	bmInstalled bool
	bmStarted   bool
	bmIdx       = 2            // s_hal_tsens_idx: the middle row by default
	bmRecMin    = tsensNotUsed // s_hal_record_min
	bmRecMax    = tsensNotUsed // s_hal_record_max
	bmDeltaT    int32          // the eFuse trim, tenths of a degree
	bmHasDeltaT bool
)

// bmDelayUS spins approximately us microseconds (the family's tick).
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*160 {
	}
}

// bmBridgeUp brings the analog-I2C bridge up once: PMU PERIF_I2C power
// (clear RSTB, 1 us, set XPD + RSTB - regi2c_ctrl_ll.h:86's sequence),
// the master's register clock and the MODEM_LPCON gate (the
// _regi2c_ctrl_ll_master_enable_clock shape the adc backend mirrors).
var bmBridgeUp bool

func bmBridgeUp1() {
	if bmBridgeUp {
		return
	}
	p := pmuBase + pmuAnaPwrCtrl
	mmio.Clear32(p, pmuRstbPerifI2C)
	bmDelayUS(1)
	mmio.Set32(p, pmuXpdPerifI2C|pmuRstbPerifI2C)
	mmio.Set32(modemLpconBase+lpconClkConfOff, lpconI2cMstEn)
	bmBridgeUp = true
}

// bmRegi2cSelect picks the controller instance serving the PERIF slave
// and clears its stale CONF selection (regi2c_enable_block,
// regi2c_impl.c:39-112, the same dance the adc backend transcribes).
func bmRegi2cSelect() uint32 {
	var sel uint32
	if mmio.Read32(anaMstBase+anaMstAnaConf2)&(regi2cPerifConfB<<regi2cConf2SelShift) != 0 {
		sel = 0
	} else {
		sel = 1
	}
	mmio.Write32(anaMstBase+anaMstAnaConf1, ^(regi2cPerifConfB<<regi2cConf1SelShift)&0xFFFFFF)
	return sel
}

func bmRegi2cAddr(sel uint32) uintptr {
	return anaMstBase + anaMstI2cCtrl0 + uintptr(sel)*4
}

// bmRegi2cWaitIdle bounds the busy-wait with an iteration cap (the
// frozen-counter terminator the adc backend uses).
func bmRegi2cWaitIdle(addr uintptr) bool {
	for i := 0; i < 100_000; i++ {
		if mmio.Read32(addr)&regi2cBusyB == 0 {
			return true
		}
	}
	return false
}

// bmRegi2cReadReg reads one byte register from the PERIF slave.
func bmRegi2cReadReg(regAddr uint8) (uint32, bool) {
	addr := bmRegi2cAddr(bmRegi2cSelect())
	if !bmRegi2cWaitIdle(addr) {
		return 0, false
	}
	mmio.Write32(addr, regi2cPerifBlock&0xFF|(uint32(regAddr)<<regi2cAddrShift))
	if !bmRegi2cWaitIdle(addr) {
		return 0, false
	}
	return (mmio.Read32(addr) >> regi2cDataShift) & 0xFF, true
}

// bmRegi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on the PERIF slave (regi2c_impl.c's write_mask).
func bmRegi2cWriteMask(regAddr uint8, msb, lsb uint8, data uint8) bool {
	cur, ok := bmRegi2cReadReg(regAddr)
	if !ok {
		return false
	}
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	addr := bmRegi2cAddr(bmRegi2cSelect())
	if !bmRegi2cWaitIdle(addr) {
		return false
	}
	mmio.Write32(addr, regi2cPerifBlock&0xFF|
		(uint32(regAddr)<<regi2cAddrShift)|
		regi2cWrCtlB|
		((v&0xFF)<<regi2cDataShift))
	return bmRegi2cWaitIdle(addr)
}

// bmSetRange programs the range row's DAC through the bridge
// (temperature_sensor_ll_set_range = REGI2C_WRITE_MASK(I2C_SARADC,
// TSENS_DAC, range), the I2C_SARADC slave being the PERIF block here).
func bmSetRange(regVal uint32) bool {
	bmBridgeUp1()
	return bmRegi2cWriteMask(tsensDacAddr, tsensDacMsb, tsensDacLsb, uint8(regVal))
}

// install is the C.llgo_temp_install replacement
// (temperature_sensor_install + temperature_sensor_choose_best_range):
// error-sorted table, first covering row, the hal idx sync, the REGI2C
// range programming, the eFuse trim load, the LP clock gate.
func install(rangeMinC, rangeMaxC, allowPD int32) int32 {
	_ = allowPD // no sleep-retention machinery in a baremetal link
	if bmInstalled {
		return erInvalidState
	}
	if rangeMinC > rangeMaxC {
		return erInvalidArg
	}
	order := sortRangeOrder()
	for _, i := range order {
		a := tsensAttributes[i]
		if rangeMinC >= a.rMin && rangeMaxC <= a.rMax {
			bmIdx = i
			break
		}
		if i == 4 {
			return erInvalidArg // "Out of testing range"
		}
	}
	bmRecMin = tsensNotUsed
	bmRecMax = tsensNotUsed
	if !bmSetRange(tsensAttributes[bmIdx].regVal) {
		return erFail // the bridge never went idle
	}
	// The S31 eFuse map has no temperature trim field, so IDF's S31
	// temperature_sensor_ll_load_calib_param compiles to `return 0`
	// (temperature_sensor_ll.h:267-277): the reading carries no trim.
	bmDeltaT = 0
	bmHasDeltaT = true
	// LP domain clock gate + reset pulse (the bus-clock shape the adc
	// backend uses for its block).
	c := lpClkrstBase + lpClkrstTsensOff
	mmio.Set32(c, lpTsensClkEn)
	mmio.Set32(c, lpTsensRstEn)
	mmio.Clear32(c, lpTsensRstEn)
	bmInstalled = true
	bmStarted = false
	return 0
}

// start is the C.llgo_temp_start replacement
// (temperature_sensor_enable): wakeup + sample enables, then the 300 us
// settle the driver's comment recommends.
func start() int32 {
	if !bmInstalled {
		return 0x7201 // the glue's ErrNotInstalled
	}
	if bmStarted {
		return erInvalidState
	}
	v := mmio.Read32(tsensBase + tsensRegWakeup)
	v |= tsensWakeupEn
	mmio.Write32(tsensBase+tsensRegWakeup, v)
	mmio.Set32(tsensBase+tsensRegCtrl, tsensPowerUp|tsensSampleEn)
	bmDelayUS(300)
	bmStarted = true
	return 0
}

// readMilli is the C.llgo_temp_read_milli replacement
// (temperature_sensor_get_celsius + parse_temp_sensor_raw_value): the
// hal degree with the range tracking, the eFuse trim in tenths, the
// measure-range verdict, one rounding to milli-degrees.
func readMilli(outMilliC *int32) int32 {
	if outMilliC == nil {
		return erInvalidArg
	}
	if !bmInstalled {
		return 0x7201
	}
	if !bmStarted {
		return erInvalidState
	}
	degree := bmHalDegreeTracked()
	// parse_temp_sensor_raw_value: celsius = degree - deltaT/10.0, in
	// milli-degree integer math (the glue rounds the float once; this
	// keeps the same rounding without crossing into float).
	c10 := degree*10 - bmDeltaT // celsius * 10
	rangeC10 := c10             // compare in tenths
	if rangeC10 < tsensMeasureMin*10 || rangeC10 > tsensMeasureMax*10 {
		return erFail
	}
	*outMilliC = c10 * 100
	return 0
}

// bmHalDegreeTracked is temperature_sensor_hal_get_degree: read the 8-bit
// out, convert with the current row, and when the value falls outside the
// recorded range walk the branch chain to a new row, reprogram the DAC,
// wait the 300 us and re-read (temperature_sensor_hal.c:47-100).
func bmHalDegreeTracked() int32 {
	out := int32(mmio.Read32(tsensBase+tsensRegCtrl) & tsensOutMsk)
	degree := halDegree(tsensAttributes[bmIdx].offset, out)
	if bmRecMin != tsensNotUsed && degree >= bmRecMin && degree <= bmRecMax {
		return degree
	}
	bmIdx = chooseRange(degree)
	bmRecMin = tsensAttributes[bmIdx].rMin
	bmRecMax = tsensAttributes[bmIdx].rMax
	bmSetRange(tsensAttributes[bmIdx].regVal)
	bmDelayUS(300)
	out = int32(mmio.Read32(tsensBase+tsensRegCtrl) & tsensOutMsk)
	return halDegree(tsensAttributes[bmIdx].offset, out)
}

// stop is the C.llgo_temp_stop replacement
// (temperature_sensor_disable): the two enables off.
func stop() int32 {
	if !bmInstalled {
		return 0x7201
	}
	if !bmStarted {
		return erInvalidState
	}
	v := mmio.Read32(tsensBase + tsensRegWakeup)
	v &^= tsensWakeupEn
	mmio.Write32(tsensBase+tsensRegWakeup, v)
	mmio.Clear32(tsensBase+tsensRegCtrl, tsensSampleEn)
	bmStarted = false
	return 0
}

// uninstall is the C.llgo_temp_uninstall replacement: the FSM must be
// stopped (the driver refuses an enabled uninstall), then the state
// resets and the clock gate drops.
func uninstall() int32 {
	if !bmInstalled {
		return 0x7201
	}
	if bmStarted {
		return erInvalidState
	}
	mmio.Clear32(lpClkrstBase+lpClkrstTsensOff, lpTsensClkEn)
	bmInstalled = false
	bmIdx = 2
	bmRecMin = tsensNotUsed
	bmRecMax = tsensNotUsed
	bmDeltaT = 0
	bmHasDeltaT = false
	return 0
}
