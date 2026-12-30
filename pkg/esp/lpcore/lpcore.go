// Package lpcore loads a program into the chip's LP core and starts it.
// The LP core is a small RISC-V core in the LP domain that keeps running
// while the HP core is in deep sleep.
//
// # Targets
//
// On the ESP32-S31 the LP core runs from the 32 KiB LP RAM at 0x2E000000:
// the first 0x80 bytes are the interrupt vector table and the reset vector
// the core starts from is the word at offset 0x80. Run resets the core,
// opens its clock, programs the wakeup sources and (with WakeupHPTrigger)
// starts it with an HP trigger.
//
// On the ESP32-S3 the LP core is the ULP-RISC-V, which executes from the
// 8 KiB RTC slow memory at 0x50000000 (also the memory sleep.Retention
// exposes). Its image starts at the RAM base with the reset vector at
// offset 0. Run configures the coprocessor and its wakeup source (the ULP
// timer, or a ULP GPIO edge) and the core then runs as soon as its wakeup
// source fires. SetTimerPeriod programs the ULP timer period.
//
// # Waking the HP core
//
// The S31 LP core wakes the HP core by writing PMU_HP_LP_CPU_COMM.lp_trigger_hp
// (a write-trigger pulse, lost if the HP core is not asleep yet). Pair it
// with sleep.EnableLPCore, which arms PMU_LP_CORE_WAKEUP_HP_EN and keeps
// the LP peripheral domain and its fast clock powered during the deep
// sleep. With the LP core wakeup armed, sleep.WakeCause reports
// sleep.CauseLPCore after the wake. The PMU clears its wakeup cause word
// when the LP core requests sleep, so an LP program that wakes the HP core
// saves PMU_SLP_WAKEUP_STATUS0 to LP_SYS LP_STORE9 first; sleep.WakeCause
// falls back to that register when the PMU word reads zero.
//
// The S3 ULP-RISC-V wakes the HP core through the RTC_CNTL SW_CPU_INT
// trigger.
//
// # The LP program's side
//
// The PMU latches the HP software trigger in PMU_LP_INT_RAW.hp_sw_trigger.
// A program that puts the core to sleep through PMU_LP_CPU_PWR1.sleep_req
// clears that status (PMU_LP_INT_CLR) at entry; a latched trigger wakes the
// core again right after the sleep request. Waking the HP core is the
// same kind of write-trigger pulse: PMU_HP_LP_CPU_COMM.lp_trigger_hp is
// lost when the HP core is not asleep yet.
//
// # Example
//
//	lpcore.Load(image)                       // a program placed at the RAM base
//	lpcore.Run(lpcore.WakeupTimer)           // arm the wakeup source
//	sleep.DeepSleep()                        // the LP core wakes the HP core
//	cause := sleep.WakeCause()
package lpcore

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// The package's internal error segment: 0x7601..0x760F.
const (
	errInvalidImage  = 0x7601
	errInvalidWakeup = 0x7602
	errInvalidPeriod = 0x7603

	// errUnsupported is the honest-stub answer on builds without a
	// register backend (see lpcore_stub.go).
	errUnsupported = 0x7F00
)

// The refusals this package makes itself. They are built lazily from a
// package entry point: llgo never runs package init, and a var initializer
// cannot make the cross-package esperr call.
var (
	// ErrInvalidImage reports an image shorter than minImageSize or larger
	// than RamSize.
	ErrInvalidImage error
	// ErrInvalidWakeup reports an empty or unknown wakeup source set.
	ErrInvalidWakeup error
	// ErrInvalidPeriod reports a zero or out-of-range timer period.
	ErrInvalidPeriod error
)

func initSentinels() {
	if ErrInvalidImage != nil {
		return
	}
	ErrInvalidImage = esperr.NewSentinel("esp/lpcore: invalid image", errInvalidImage, "")
	ErrInvalidWakeup = esperr.NewSentinel("esp/lpcore: invalid wakeup source", errInvalidWakeup, "")
	ErrInvalidPeriod = esperr.NewSentinel("esp/lpcore: invalid timer period", errInvalidPeriod, "")
}

func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	switch code {
	case errInvalidImage:
		return ErrInvalidImage
	case errInvalidWakeup:
		return ErrInvalidWakeup
	case errInvalidPeriod:
		return ErrInvalidPeriod
	}
	return esperr.Coded(code, "")
}

// Load zeroes the LP RAM and copies image to its base, where the LP core
// starts executing (on the S31 after the 0x80-byte vector table; on the S3
// the reset vector is the first word). The image must be at least
// minImageSize bytes and fit in RamSize bytes.
func Load(image []byte) error {
	initSentinels()
	if len(image) < minImageSize || len(image) > RamSize {
		return errOf(errInvalidImage)
	}
	return errOf(hwLoad(image))
}

// Run resets the LP core, opens its clock and programs its wakeup sources;
// on the S31 a wakeup set including WakeupHPTrigger also starts the core
// with an HP trigger. wakeup must name at least one known source.
func Run(wakeup Wakeup) error {
	initSentinels()
	if wakeup == 0 || wakeup&^Wakeup(validWakeupMask) != 0 {
		return errOf(errInvalidWakeup)
	}
	return errOf(hwRun(uint32(wakeup)))
}

// Stop disarms the LP core's wakeup sources and requests sleep, so the
// core stays stopped until Run triggers it again.
func Stop() {
	hwStop()
}

// maxTimerPeriod is the ULP timer's 24-bit SLP_CYCLE field width.
const maxTimerPeriod = 0xFFFFFF

// SetTimerPeriod programs the ULP timer's sleep period in RTC slow clock
// cycles (RTC_CNTL_ULP_CP_TIMER_1_REG.SLP_CYCLE on the ESP32-S3): while
// WakeupTimer is armed, the timer starts the ULP core again every period
// cycles. Zero and periods wider than the 24-bit field report
// ErrInvalidPeriod; targets whose LP core has no ULP timer report
// errUnsupported.
func SetTimerPeriod(cycles uint32) error {
	initSentinels()
	if cycles == 0 || cycles > maxTimerPeriod {
		return errOf(errInvalidPeriod)
	}
	return errOf(hwSetTimerPeriod(cycles))
}
