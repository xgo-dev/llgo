// esp-lpcore-s31: ESP32-S31 LP core program load + LP core wakeup of the
// HP core from deep sleep, using the register-level pkg/esp/lpcore and
// pkg/esp/sleep backends (no ESP-IDF, no FreeRTOS, no C glue).
//
// The LP core is the small RISC-V core in the LP domain that keeps running
// while the HP core sleeps. The program in lp_wake.S (assembled into the
// image below) bumps a counter in LP RAM, lets the HP core enter deep
// sleep, wakes it through PMU_HP_LP_CPU_COMM.lp_trigger_hp, saves the HP
// wakeup cause in LP_STORE9 (the PMU clears its own cause word when the LP
// core requests sleep) and puts the LP core to sleep.
//
// Each boot prints the reset cause, the wake cause and the LP counter,
// starts the LP core and enters deep sleep again. The LP core wakes the HP
// core, so the wake cause reads CauseLPCore and the counter grows by one
// per boot. A 5 s timer is armed as a safety net: the lp_trigger_hp pulse
// is lost if the HP core is still awake when it fires, and in that case
// the timer wakes the HP core and the cause reads CauseTimer.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/lpcore"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

const (
	// LP RAM offsets (sleep.Retention() is the LP RAM).
	lpCounterOff = 0x1000     // the LP core program's counter word
	lpMagicOff   = 0x1004     // "loaded" marker
	lpMagic      = 0x4c504331 // "LPC1"
	lpTicksOff   = 0x1008     // LP timer count at the last sleep entry

	// timerSafetyNet wakes the HP core if the LP core trigger pulse is
	// missed.
	timerSafetyNet = 5 * time.Second
)

// lpWakeImage is the assembled lp_wake.S image: 32 vector-table entries
// (0x80 bytes, each a jump to the hang loop) followed by the reset vector
// the LP core starts from (LP RAM + 0x80).
func lpWakeImage() []byte {
	return []byte{
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00,
		0x6f, 0x00, 0x00, 0x00, 0x6f, 0x00, 0x00, 0x00, 0x37, 0x4e, 0x70, 0x20,
		0xb7, 0x0e, 0x00, 0x80, 0x23, 0x24, 0xde, 0x1b, 0xb7, 0x12, 0x00, 0x2e,
		0x03, 0xa3, 0x02, 0x00, 0x13, 0x03, 0x13, 0x00, 0x23, 0xa0, 0x62, 0x00,
		0xb7, 0x03, 0x20, 0x00, 0x93, 0x83, 0xf3, 0xff, 0xe3, 0x9e, 0x03, 0xfe,
		0xb7, 0x0e, 0x00, 0x40, 0x23, 0x2c, 0xde, 0x1b, 0x03, 0x2f, 0x0e, 0x17,
		0xb7, 0x0f, 0x70, 0x20, 0x23, 0xa8, 0xef, 0x05, 0xb7, 0x0e, 0x00, 0x80,
		0x23, 0x28, 0xde, 0x1b, 0x6f, 0x00, 0x00, 0x00,
	}
}

func main() {
	println("esp-lpcore-s31: LP core program + deep-sleep LP core wakeup, no esp-idf")

	cause := sleep.WakeCause()
	println("boot: reset_cause=" + hex(sleep.ResetCause()) +
		" wake_cause=" + hex(uint32(cause)) + " (" + causeName(cause) + ")")

	ram := sleep.Retention()
	if len(ram) == 0 {
		println("FAIL Retention() is nil")
		return
	}
	if get32(ram, lpMagicOff) != lpMagic {
		img := lpWakeImage()
		if err := lpcore.Load(img); err != nil {
			println("FAIL lpcore.Load:", err.Error())
			return
		}
		put32(ram, lpCounterOff, 0)
		put32(ram, lpMagicOff, lpMagic)
		println("lp: loaded " + dec(len(img)) + " byte image into LP RAM")
	}
	println("lp: counter=" + dec(int(get32(ram, lpCounterOff))) +
		" lp_ram=" + dec(len(ram)) + " bytes")
	hz := sleep.SlowClockHz()
	now := sleep.Ticks()
	if prev := get64(ram, lpTicksOff); prev != 0 && cause != sleep.CauseNone && now > prev {
		println("lp: slept_ms~=" + dec64((now-prev)*1000/uint64(hz)))
	}

	if cause.Has(sleep.CauseLPCore) {
		println("CHECK lp core wake ok (the LP core woke the HP core from deep sleep)")
	}
	if cause.Has(sleep.CauseTimer) {
		println("WARN timer wake: the LP trigger pulse was missed (HP was still awake)")
	}

	if err := lpcore.Run(lpcore.WakeupHPTrigger); err != nil {
		println("FAIL lpcore.Run:", err.Error())
		return
	}
	sleep.EnableLPCore()
	if err := sleep.EnableTimer(timerSafetyNet); err != nil {
		println("FAIL EnableTimer:", err.Error())
		return
	}
	put64(ram, lpTicksOff, sleep.Ticks())
	println("entering deep sleep: lp core wakes HP (timer safety net " +
		dec(int(timerSafetyNet/time.Second)) + "s)")
	// The HP domain powers the console down, so give the UART time to
	// drain the lines above before the PMU gates every HP clock.
	time.Sleep(30 * time.Millisecond)
	if err := sleep.DeepSleep(); err != nil {
		println("FAIL DeepSleep:", err.Error())
		return
	}
	println("FAIL DeepSleep returned without resetting")
}

func causeName(c sleep.Cause) string {
	switch {
	case c == sleep.CauseNone:
		return "none"
	case c.Has(sleep.CauseLPCore):
		return "lp core"
	case c.Has(sleep.CauseTimer):
		return "timer"
	case c.Has(sleep.CauseGPIO):
		return "gpio"
	}
	return "other"
}

func get32(s []byte, off int) uint32 {
	return uint32(s[off]) | uint32(s[off+1])<<8 | uint32(s[off+2])<<16 | uint32(s[off+3])<<24
}

func get64(s []byte, off int) uint64 {
	return uint64(get32(s, off)) | uint64(get32(s, off+4))<<32
}

func put64(s []byte, off int, v uint64) {
	put32(s, off, uint32(v))
	put32(s, off+4, uint32(v>>32))
}

func put32(s []byte, off int, v uint32) {
	s[off] = byte(v)
	s[off+1] = byte(v >> 8)
	s[off+2] = byte(v >> 16)
	s[off+3] = byte(v >> 24)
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
