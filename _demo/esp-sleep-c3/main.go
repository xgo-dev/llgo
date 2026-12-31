// esp-sleep-c3: ESP32-C3 deep sleep + RTC timer wakeup, using the
// register-level pkg/esp/sleep backend (no ESP-IDF, no FreeRTOS, no C
// glue).
//
// Deep sleep powers the HP core down, so waking resets the chip and the
// program boots from main again. Each boot prints the core reset cause,
// the RTC wakeup cause and how many boots the RTC slow memory has seen
// (the 8 KiB retention memory at 0x50000000 survives the sleep), then
// arms a 5 s timer wakeup and enters deep sleep again.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

const deepSleepTime = 5 * time.Second

func main() {
	println("esp-sleep-c3: rtc sleep + timer wakeup, no esp-idf")

	cause := sleep.WakeCause()
	println("boot: reset_cause=" + hex(sleep.ResetCause()) +
		" wake_cause=" + hex(uint32(cause)) + " (" + causeName(cause) + ")")
	boots := bumpRetentionCount()
	println("retention: boots=" + dec(int(boots)) + " of " + dec(len(sleep.Retention())) + " bytes")
	hz := sleep.SlowClockHz()
	println("rtc: slow_hz=" + dec(int(hz)) + " ticks=" + dec64(sleep.Ticks()))

	if cause.Has(sleep.CauseTimer) {
		println("CHECK timer wake ok (RTC timer elapsed during deep sleep)")
	}
	if cause.Has(sleep.CauseGPIO) {
		println("CHECK gpio wake ok (a wakeup pad changed level)")
	}

	if err := sleep.EnableTimer(deepSleepTime); err != nil {
		println("FAIL EnableTimer:", err.Error())
		return
	}
	println("entering deep sleep: timer=" + dec(int(deepSleepTime/time.Second)) + "s")
	// The HP domain powers the console down, so give the UART time to
	// drain the line above before the RTC domain gates the HP clocks.
	time.Sleep(30 * time.Millisecond)
	if err := sleep.DeepSleep(); err != nil {
		// Deep sleep only returns when the RTC domain refused the request.
		println("FAIL DeepSleep:", err.Error())
		return
	}
	println("FAIL DeepSleep returned without resetting")
}

// The RTC slow memory is kept powered through deep sleep, so the boot
// counter written before DeepSleep survives the wake reset. A cold boot
// leaves it undefined: the magic word decides whether the counter is
// valid or has to start again.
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
