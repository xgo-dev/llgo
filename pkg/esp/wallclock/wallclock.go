// Package wallclock stores the bare-metal wall clock as a monotonic offset:
// a Unix-seconds anchor plus the monotonic timestamp it was recorded at.
// Now reports Unix seconds only while the clock has been anchored, which is
// how TLS certificate date validation knows the wall clock is trustworthy
// (pkg/esp/sntp anchors it).
//
// On the ESP32-C3/S31 bare-metal targets the runtime cycle clock is the
// monotonic source. Set mirrors the anchor into the llgo runtime wall clock
// (runtime/wallclock), so time.Now and time.Since report the same calendar
// time while time.Since keeps following the untouched monotonic domain.
// Hosted builds have a real OS clock: Set only records the virtual anchor,
// and setRuntime is a no-op.
//
// The state is a single unguarded anchor for the single-hart cooperative
// scheduler; Set overwrites it atomically within one call.
package wallclock

import "time"

var (
	// baseUnix is the Unix-seconds reading Set was called with.
	baseUnix int64
	// baseMono is the monotonic stamp taken at the same instant; Now adds
	// the elapsed monotonic time to baseUnix so wall reads advance at the
	// cycle clock's rate and never jump.
	baseMono time.Time
	// valid reports whether Set has anchored the clock. The zero-value
	// wall starts at the Unix epoch on bare metal, which is
	// indistinguishable from an unknown clock, so the explicit flag is
	// what callers (and TLS date checking) consult.
	valid bool
)

// Set anchors the wall clock at unixSec seconds since the Unix epoch. The
// clock advances from there at the monotonic clock's rate until the next
// Set. Calling Set again moves the anchor (time may jump forward or
// backward).
func Set(unixSec int64) {
	baseUnix = unixSec
	baseMono = time.Now()
	valid = true
	setRuntime(unixSec * int64(time.Second))
}

// Now returns the wall clock in whole Unix seconds and whether the clock
// has been anchored. The boolean is false before the first Set, in which
// case the returned seconds are meaningless (zero).
func Now() (int64, bool) {
	if !valid {
		return 0, false
	}
	return unixAt(baseUnix, baseMono, time.Now()), true
}

// Valid reports whether Set has anchored the wall clock.
func Valid() bool {
	return valid
}

// unixAt projects a base anchor onto a later monotonic reading using the
// monotonic domain carried by both times; the arithmetic is separated so
// tests can pin it without sleeping.
func unixAt(baseUnix int64, baseMono, now time.Time) int64 {
	return baseUnix + int64(now.Sub(baseMono)/time.Second)
}

// reset clears the anchor (tests only).
func reset() {
	baseUnix = 0
	baseMono = time.Time{}
	valid = false
}
