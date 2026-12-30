//go:build !esp32s3

// Target constants for the ESP32-S31 LP core (the default, which host tests
// also exercise). The values are the PMU LP-core wakeup-enable bits
// (LP_CORE_LL_WAKEUP_SOURCE_* in hal/lp_core_ll.h).
package lpcore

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
