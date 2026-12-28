// Package lpcore loads a program into the ESP32-S31's LP core and starts
// it. The LP core is a small RISC-V core in the LP domain that keeps
// running while the HP core is in deep sleep.
//
// # What the pieces are
//
// The LP core executes from the 32 KiB LP RAM at 0x2E000000 (also the
// retention memory sleep.Retention exposes). A program image is placed at
// the RAM base: the first 0x80 bytes are the interrupt vector table (32
// entries), and the reset vector the core starts from is the word at
// offset 0x80 (LP_SYS.lp_core_boot_addr is set to it). The program is an
// ordinary RV32IMAC image (no ELF loading: the bytes are copied as is).
//
// Load writes the image and zeroes the rest of the LP RAM; Run resets the
// core, opens its clock, programs the wakeup sources and (with
// WakeupHPTrigger) starts it with an HP trigger; Stop disarms the wakeup
// sources and requests sleep.
//
// # Waking the HP core
//
// The LP core wakes the HP core by writing PMU_HP_LP_CPU_COMM.lp_trigger_hp
// (a write-trigger pulse, lost if the HP core is not asleep yet). Pair it
// with sleep.EnableLPCore, which arms PMU_LP_CORE_WAKEUP_HP_EN and keeps
// the LP peripheral domain and its fast clock powered during the deep
// sleep. With the LP core wakeup armed, sleep.WakeCause reports
// sleep.CauseLPCore after the wake. The PMU clears its wakeup cause word
// when the LP core requests sleep, so an LP program that wakes the HP core
// saves PMU_SLP_WAKEUP_STATUS0 to LP_SYS LP_STORE9 first; sleep.WakeCause
// falls back to that register when the PMU word reads zero.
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
//	lpcore.Load(image)                       // a program placed at LP RAM base
//	lpcore.Run(lpcore.WakeupHPTrigger)       // starts the core
//	sleep.EnableLPCore()                     // arm the HP wakeup
//	sleep.DeepSleep()                        // the LP core wakes the HP core
//	cause := sleep.WakeCause()               // CauseLPCore after the wake
package lpcore

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// RamSize is the LP RAM size: 0x2E000000..0x2E008000.
const RamSize = 0x8000

// minImageSize is the vector table size: the reset vector the core starts
// from sits at offset 0x80, so an image shorter than that cannot hold one.
const minImageSize = 0x80

// Wakeup selects the LP core's wakeup sources. The values are the PMU
// LP-core wakeup-enable bits (LP_CORE_LL_WAKEUP_SOURCE_*).
type Wakeup uint32

const (
	// WakeupHPTrigger lets an HP write to PMU_HP_LP_CPU_COMM.hp_trigger_lp
	// start the core; Run issues that trigger.
	WakeupHPTrigger Wakeup = 1 << 1
	WakeupGPIO      Wakeup = 1 << 9  // LP GPIO
	WakeupUART      Wakeup = 1 << 10 // LP UART
	WakeupTimer0    Wakeup = 1 << 13 // LP timer comparator 0
	WakeupETM       Wakeup = 1 << 17 // ETM event
	WakeupTimer1    Wakeup = 1 << 18 // LP timer comparator 1
)

// validWakeupMask is the set of wakeup sources this package accepts.
const validWakeupMask = uint32(WakeupHPTrigger | WakeupGPIO | WakeupUART |
	WakeupTimer0 | WakeupETM | WakeupTimer1)

// The package's internal error segment: 0x7601..0x760F.
const (
	errInvalidImage  = 0x7601
	errInvalidWakeup = 0x7602

	// errUnsupported is the honest-stub answer on builds without an S31
	// register backend (see lpcore_stub.go).
	errUnsupported = 0x7F00
)

// The refusals this package makes itself. They are built lazily from a
// package entry point: llgo never runs package init, and a var initializer
// cannot make the cross-package esperr call.
var (
	// ErrInvalidImage reports an image shorter than the 0x80-byte vector
	// table or larger than RamSize.
	ErrInvalidImage error
	// ErrInvalidWakeup reports an empty or unknown wakeup source set.
	ErrInvalidWakeup error
)

func initSentinels() {
	if ErrInvalidImage != nil {
		return
	}
	ErrInvalidImage = esperr.NewSentinel("esp/lpcore: invalid image", errInvalidImage, "")
	ErrInvalidWakeup = esperr.NewSentinel("esp/lpcore: invalid wakeup source", errInvalidWakeup, "")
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
	}
	return esperr.Coded(code, "")
}

// Load zeroes the LP RAM and copies image to its base, where the LP core
// starts executing: the 0x80-byte vector table first, then the reset
// vector. The image must hold at least the vector table and must fit in
// the 32 KiB LP RAM.
func Load(image []byte) error {
	initSentinels()
	if len(image) < minImageSize || len(image) > RamSize {
		return errOf(errInvalidImage)
	}
	return errOf(hwLoad(image))
}

// Run resets the LP core, opens its clock, programs its wakeup sources
// and, when wakeup includes WakeupHPTrigger, starts it with an HP trigger.
// wakeup must name at least one known source.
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
