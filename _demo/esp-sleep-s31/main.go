// esp-sleep-s31: ESP32-S31 PMU deep/light sleep + wakeup sources, using
// the register-level pkg/esp/sleep backend (no ESP-IDF, no FreeRTOS, no C
// glue).
//
// The program runs two checks:
//
//   - On a cold boot it measures light sleep: three 200 ms LP-timer sleeps
//     where the CPU stalls and gates its clock while RAM stays powered.
//     For each sleep it prints the LP timer tick delta (real sleep time)
//     next to the Go runtime clock delta (the HP SYSTIMER is frozen while
//     the CPU sleeps, so time.Now does not advance).
//   - Then it loops in deep sleep: the LP timer is armed for 5 s and the
//     EXT1 wakeup is armed on GPIO4 (wake on low, the pad is pulled up).
//     Deep sleep powers the HP core down, so waking resets the chip and
//     the program boots from main again. Each boot prints the reset cause
//     and the PMU wake cause: a timer wake shows CauseTimer, grounding
//     GPIO4 during sleep shows CauseGPIO, and both are reported together.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

const (
	deepSleepTime  = 5 * time.Second
	lightSleepTime = 200 * time.Millisecond
	lightSleepRuns = 4
	wakePin        = 4 // LP GPIO4, wake on low
)

func main() {
	println("esp-sleep-s31: pmu sleep + wake sources, no esp-idf")

	cause := sleep.WakeCause()
	println("boot: reset_cause=" + hex(sleep.ResetCause()) +
		" wake_cause=" + hex(uint32(cause)) + " (" + causeName(cause) + ")")
	boots := bumpRetentionCount()
	println("retention: boots=" + dec(int(boots)) + " of " + dec(len(sleep.Retention())) + " bytes")
	hz := sleep.SlowClockHz()
	println("lp: slow_hz=" + dec(int(hz)) + " ticks=" + dec64(sleep.Ticks()))

	if cause == sleep.CauseNone {
		// Cold boot: exercise light sleep before the deep-sleep loop.
		checkLightSleep(hz)
	} else {
		if cause.Has(sleep.CauseTimer) {
			println("CHECK timer wake ok (LP timer elapsed during deep sleep)")
		}
		if cause.Has(sleep.CauseGPIO) {
			println("CHECK gpio wake ok (GPIO" + dec(wakePin) + " was pulled low)")
		}
	}

	// Deep-sleep loop: one sleep per boot. Timer wakes after 5 s unless
	// GPIO4 is grounded during the sleep, in which case the GPIO wake
	// fires first and the cause reports GPIO (or both, if they coincide).
	if err := sleep.EnableTimer(deepSleepTime); err != nil {
		println("FAIL EnableTimer:", err.Error())
		return
	}
	if err := sleep.EnableGPIO(wakePin, sleep.LevelLow); err != nil {
		println("FAIL EnableGPIO:", err.Error())
		return
	}
	println("entering deep sleep: timer=" + dec(int(deepSleepTime/time.Second)) +
		"s gpio=GPIO" + dec(wakePin) + " low")
	// The HP domain powers the console down, so give the UART time to
	// drain the line above before the PMU gates every HP clock.
	time.Sleep(30 * time.Millisecond)
	if err := sleep.DeepSleep(); err != nil {
		// Deep sleep only returns when the PMU refused the request.
		println("FAIL DeepSleep:", err.Error())
		return
	}
	println("FAIL DeepSleep returned without resetting")
}

func checkLightSleep(hz uint32) {
	println("light sleep test: timer=" + dec(int(lightSleepTime/time.Millisecond)) + "ms x " + dec(lightSleepRuns))
	for i := 0; i < lightSleepRuns; i++ {
		if err := sleep.EnableTimer(lightSleepTime); err != nil {
			println("FAIL EnableTimer:", err.Error())
			return
		}
		t0 := sleep.Ticks()
		now0 := time.Now()
		if err := sleep.LightSleep(); err != nil {
			println("FAIL LightSleep:", err.Error())
			return
		}
		t1 := sleep.Ticks()
		now1 := time.Now()
		lpTicks := t1 - t0
		lpUS := lpTicks * 1_000_000 / uint64(hz)
		goMS := int64(now1.Sub(now0) / time.Millisecond)
		println("light[" + dec(i) + "] lp_ticks=" + dec64(lpTicks) +
			" sleep_ms~=" + dec64(lpUS/1000) +
			" go_clock_ms=" + dec64(uint64(goMS)))
		if goMS > 50 {
			println("CHECK go clock advanced " + dec(int(goMS)) + "ms - expected frozen")
		}
	}
	println("CHECK light sleep ok")
	time.Sleep(30 * time.Millisecond)
}

// The retention memory (LP RAM on the S31) is kept powered through deep
// sleep, so the boot counter written before DeepSleep survives the wake
// reset. A cold boot leaves it undefined: the magic word decides whether
// the counter is valid or has to start again.
const retentionMagic = uint32(0x534c5031) // "SLP1"

func bumpRetentionCount() uint32 {
	s := sleep.Retention()
	if len(s) < 8 {
		return 0
	}
	n := uint32(0)
	if get32(s, 0) == retentionMagic {
		n = get32(s, 4)
	}
	n++
	put32(s, 0, retentionMagic)
	put32(s, 4, n)
	return n
}

func get32(s []byte, off int) uint32 {
	return uint32(s[off]) | uint32(s[off+1])<<8 | uint32(s[off+2])<<16 | uint32(s[off+3])<<24
}

func put32(s []byte, off int, v uint32) {
	s[off] = byte(v)
	s[off+1] = byte(v >> 8)
	s[off+2] = byte(v >> 16)
	s[off+3] = byte(v >> 24)
}

func causeName(c sleep.Cause) string {
	switch {
	case c == sleep.CauseNone:
		return "none"
	case c.Has(sleep.CauseTimer) && c.Has(sleep.CauseGPIO):
		return "timer+gpio"
	case c.Has(sleep.CauseTimer):
		return "timer"
	case c.Has(sleep.CauseGPIO):
		return "gpio"
	}
	return "other"
}

func hex(v uint32) string {
	const digits = "0123456789abcdef"
	var buf [10]byte
	buf[0] = '0'
	buf[1] = 'x'
	for i := 0; i < 8; i++ {
		buf[9-i] = digits[v&0xf]
		v >>= 4
	}
	return string(buf[:])
}

func dec(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var buf [20]byte
	i := len(buf)
	u := uint64(v)
	if neg {
		u = uint64(-int64(v))
	}
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func dec64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
