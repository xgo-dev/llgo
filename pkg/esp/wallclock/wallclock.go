// Package wallclock stores the bare-metal wall clock as a monotonic offset:
// a Unix-nanosecond anchor plus the monotonic timestamp it was recorded at.
// Now reports Unix seconds while the clock has been anchored, which is how
// TLS certificate date validation knows the wall clock is trustworthy
// (pkg/esp/sntp anchors it).
//
// On the ESP32-C3/S3/S31 bare-metal targets the runtime cycle clock is the
// monotonic source. Set and SetUnixNano mirror the anchor into the llgo
// runtime wall clock (runtime.SetWallTime), so time.Now and time.Since report
// the same calendar time while time.Since keeps following the untouched
// monotonic domain. Hosted builds have a real OS clock: Set only records the
// virtual anchor, and setRuntime is a no-op.
//
// The state is a single unguarded anchor for the single-hart cooperative
// scheduler; Set overwrites it atomically within one call.
package wallclock

import "time"

var (
	// baseWallNs is the Unix-nanosecond reading SetUnixNano was called with.
	baseWallNs int64
	// baseMono is the monotonic stamp taken at the same instant; Now adds
	// the elapsed monotonic time to baseWallNs so wall reads advance at the
	// cycle clock's rate and never jump.
	baseMono time.Time
	// valid reports whether the clock has been anchored. The zero-value wall
	// starts at the Unix epoch on bare metal, which is indistinguishable from
	// an unknown clock, so the explicit flag is what callers (and TLS date
	// checking) consult.
	valid bool
)

// Set anchors the wall clock at unixSec seconds since the Unix epoch.
func Set(unixSec int64) {
	SetUnixNano(unixSec * int64(time.Second))
}

// SetUnixNano anchors the wall clock at unixNs nanoseconds since the Unix
// epoch. The clock advances from there at the monotonic clock's rate until
// the next Set or SetUnixNano call. Calling it again moves the anchor (time
// may jump forward or backward).
func SetUnixNano(unixNs int64) {
	baseWallNs = unixNs
	baseMono = time.Now()
	valid = true
	setRuntime(unixNs)
}

// Now returns the wall clock in whole Unix seconds and whether the clock has
// been anchored. The boolean is false before the first Set/SetUnixNano call,
// in which case the returned seconds are meaningless (zero).
func Now() (int64, bool) {
	if !valid {
		return 0, false
	}
	now := time.Now()
	return unixAt(baseWallNs, baseMono, now), true
}

// NowUnixNano returns the wall clock in Unix nanoseconds and whether the
// clock has been anchored.
func NowUnixNano() (int64, bool) {
	if !valid {
		return 0, false
	}
	return baseWallNs + int64(time.Since(baseMono)), true
}

// Valid reports whether the clock has been anchored.
func Valid() bool {
	return valid
}

// unixAt projects a base anchor onto a later monotonic reading using the
// monotonic domain carried by both times; the arithmetic is separated so
// tests can pin it without sleeping.
func unixAt(baseUnixNs int64, baseMono, now time.Time) int64 {
	return (baseUnixNs + int64(now.Sub(baseMono))) / int64(time.Second)
}

// reset clears the anchor (tests only).
func reset() {
	baseWallNs = 0
	baseMono = time.Time{}
	valid = false
}
