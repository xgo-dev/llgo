//go:build llgo && baremetal && (esp32c3 || esp32s3)

// The register-level temperature backend for the ESP32-C3 and ESP32-S3: no
// ESP-IDF, no FreeRTOS, no glue template. It keeps the package's public API
// byte for byte (temp.go) and drives the chip's tsens block the way the
// IDF's esp_driver_tsens + esp_hw_support power path does, so a plain
// `llgo build -target esp32c3-flash|esp32s3` program can read the die
// temperature. Both chips share the tsens v1 analog front end and conversion
// table; the per-chip hooks in the register tables own the power-up and
// raw-read sequences.
//
// The backend is chosen by build tags: every non-baremetal build keeps the
// honest stub (temp_stub.go); the baremetal S31 build keeps its own
// backend (temp_baremetal.go); a baremetal llgo build of the C3 is this
// file.
//
// # What one reading does
//
// Install mirrors temperature_sensor_power_acquire +
// temperature_sensor_install (sar_tsens_ctrl.c:39-67,
// temperature_sensor.c:128-183): the REGI2C sar slave's power gates come
// up once (regi2c_ctrl_ll_i2c_sar_periph_enable - the C3 has no master
// root clock gate and no CONF1/CONF2 slave selection, a single analog-I2C
// master at 0x6000E040 serves the I2C_SAR_ADC slave), the SYSTEM-domain
// bus clock opens and the block pulses through its reset, then the sensor
// powers up (TSENS_PU) and selects its XTAL clock (the driver's
// TEMPERATURE_SENSOR_CLK_SRC_DEFAULT, clk_tree_defs.h:201-205). The
// driver's selection runs next: the attribute table sorted by error
// bound, the first row whose range covers the requested window wins, and
// its REGI2C DAC value programs the analog range through the bridge
// (temperature_sensor_ll_set_range, temperature_sensor_ll.h:108-111).
// The eFuse carries the per-chip trim: a 9-bit signed-magnitude deltaT in
// tenths of a degree, present only when the system block's
// blk_version_major is non-zero, folded in at read time.
//
// Read follows temperature_sensor_hal_get_degree + parse_temp_sensor_
// raw_value (temperature_sensor_hal.c:47-100): the 8-bit measurement out
// of APB_TSENS_CTRL, the integer conversion (4386*out - 278800*offset -
// 205200) / 10000 for the current range row, then the recorded-range
// check - out of record the branch chain picks another row, reprograms
// the DAC, waits the 300 us the analog settles in and re-reads; finally
// the eFuse trim applies as celsius = degree - deltaT/10, and anything
// outside -40..125 reports ESP_FAIL like the driver
// (temperature_sensor.c:300-303). Start/Stop carry no sensor bits on this
// chip - the C3 lacks SOC_TEMPERATURE_SENSOR_INTR_SUPPORT, so the
// driver's wakeup/sample enables compile out (temperature_sensor.c:242-245)
// and the conversions run while the sensor is powered; the 300 us settle
// happens at Start, and Disable is an FSM flip only.
//
// The division arithmetic is pure integer (C truncation semantics, which
// Go shares) and the table walk is pure data, so both are host-tested in
// temp_regs_c3_test.go.
package temp

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// hwRegs binds the register window to the volatile mmio accessors: the
// chip helpers in temp_regs_esp32s3.go / temp_regs_esp32c3.go take the
// window as an argument so host tests can drive them with a word map.
type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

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

// bmDelayUS spins approximately us microseconds at the linked target's
// counter rate (C3 XIP SYSTIMER 16 MHz, C3 SRAM cycle CSR 160 MHz, S3
// CCOUNT 240/160/80 MHz).
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*mmio.TicksPerUs() {
	}
}

// bmRegi2cSarUp brings the REGI2C sar slave up once
// (regi2c_ctrl_ll_i2c_sar_periph_enable, regi2c_ctrl_ll.h:49-52): clear
// the FORCE_PD bit and set the FORCE_PU bit. Idempotent - a second call
// writes the same state.
var bmRegi2cSarUpDone bool

func bmRegi2cSarUp1() {
	if bmRegi2cSarUpDone {
		return
	}
	mmio.Clear32(anaConfigReg, anaI2cSarForcePD)
	mmio.Set32(anaConfig2Reg, anaI2cSarForcePu)
	bmRegi2cSarUpDone = true
}

// bmRegi2cWaitIdle bounds the busy-wait with an iteration cap (the
// frozen-counter terminator the adc backend uses).
func bmRegi2cWaitIdle() bool {
	for i := 0; i < 100_000; i++ {
		if mmio.Read32(anaMstCtrl)&regi2cBusyB == 0 {
			return true
		}
	}
	return false
}

// bmRegi2cReadReg reads one byte register from the I2C_SAR_ADC slave
// (the _regi2c_impl_read transaction shape: wait idle, issue
// slave|addr, wait, take data).
func bmRegi2cReadReg(regAddr uint8) (uint32, bool) {
	if !bmRegi2cWaitIdle() {
		return 0, false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock&0xFF|(uint32(regAddr)<<regi2cAddrShift))
	if !bmRegi2cWaitIdle() {
		return 0, false
	}
	return (mmio.Read32(anaMstCtrl) >> regi2cDataShift) & 0xFF, true
}

// bmRegi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on the I2C_SAR_ADC slave.
func bmRegi2cWriteMask(regAddr uint8, msb, lsb uint8, data uint8) bool {
	cur, ok := bmRegi2cReadReg(regAddr)
	if !ok {
		return false
	}
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	if !bmRegi2cWaitIdle() {
		return false
	}
	mmio.Write32(anaMstCtrl, regi2cSarBlock&0xFF|
		(uint32(regAddr)<<regi2cAddrShift)|
		regi2cWrCtlB|
		((v&0xFF)<<regi2cDataShift))
	return bmRegi2cWaitIdle()
}

// bmSetRange programs the range row's DAC through the bridge
// (temperature_sensor_ll_set_range = REGI2C_WRITE_MASK(I2C_SAR_ADC,
// I2C_SARADC_TSENS_DAC, range), temperature_sensor_ll.h:108-111).
func bmSetRange(regVal uint32) bool {
	bmRegi2cSarUp1()
	return bmRegi2cWriteMask(tsensDacAddr, tsensDacMsb, tsensDacLsb, uint8(regVal))
}

// install is the C.llgo_temp_install replacement
// (temperature_sensor_power_acquire + temperature_sensor_install):
// the REGI2C gates, the SYSTEM clock/reset, the sensor power + XTAL
// clock select, the error-sorted table's first covering row, the REGI2C
// range programming, the eFuse trim load.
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
	if !mmio.SARAcquire(mmio.SAROwnerTSens) {
		return erInvalidState // exclusive entropy window owns the SAR block
	}
	bmRegi2cSarUp1()     // sar_tsens_ctrl.c:45
	bmChipPowerOn(hwReg) // bus clock, reset pulse, sensor power (+ clock select)
	if !bmSetRange(tsensAttributes[bmIdx].regVal) {
		mmio.SARRelease(mmio.SAROwnerTSens)
		return erFail // the bridge never went idle
	}
	bmDeltaT = parseDeltaT(mmio.Read32(efuseBase + efuseRdSysPart1D4))
	bmHasDeltaT = true
	bmInstalled = true
	bmStarted = false
	return 0
}

// start is the C.llgo_temp_start replacement
// (temperature_sensor_enable): no wakeup/sample bits exist on this chip
// (temperature_sensor.c:242-245's SOC_TEMPERATURE_SENSOR_INTR_SUPPORT
// guard), so this is the 300 us settle the driver's comment recommends.
func start() int32 {
	if !bmInstalled {
		return 0x7201 // the glue's ErrNotInstalled
	}
	if bmStarted {
		return erInvalidState
	}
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
	out := bmChipReadRaw(hwReg)
	degree := halDegree(tsensAttributes[bmIdx].offset, out)
	if bmRecMin != tsensNotUsed && degree >= bmRecMin && degree <= bmRecMax {
		return degree
	}
	bmIdx = chooseRange(degree)
	bmRecMin = tsensAttributes[bmIdx].rMin
	bmRecMax = tsensAttributes[bmIdx].rMax
	bmSetRange(tsensAttributes[bmIdx].regVal)
	bmDelayUS(300)
	out = bmChipReadRaw(hwReg)
	return halDegree(tsensAttributes[bmIdx].offset, out)
}

// stop is the C.llgo_temp_stop replacement
// (temperature_sensor_disable): on this chip the driver's disable only
// flips the FSM back - the wakeup/sample enables compile out and the
// clock-source toggle is a no-op for the always-running XTAL.
func stop() int32 {
	if !bmInstalled {
		return 0x7201
	}
	if !bmStarted {
		return erInvalidState
	}
	bmStarted = false
	return 0
}

// uninstall is the C.llgo_temp_uninstall replacement: the FSM must be
// stopped (the driver refuses an enabled uninstall), then the state
// resets and the power path unwinds in temperature_sensor_power_release's
// order (sar_tsens_ctrl.c:71-77): sensor power off, bus clock off, REGI2C
// gates off.
func uninstall() int32 {
	if !bmInstalled {
		return 0x7201
	}
	if bmStarted {
		return erInvalidState
	}
	bmChipPowerOff(hwReg)
	mmio.Set32(anaConfigReg, anaI2cSarForcePD)
	mmio.Clear32(anaConfig2Reg, anaI2cSarForcePu)
	bmRegi2cSarUpDone = false
	bmInstalled = false
	bmIdx = 2
	bmRecMin = tsensNotUsed
	bmRecMax = tsensNotUsed
	bmDeltaT = 0
	bmHasDeltaT = false
	mmio.SARRelease(mmio.SAROwnerTSens)
	return 0
}
