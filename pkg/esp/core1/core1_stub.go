//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host builds and chips without a second HP core (the ESP32-C3 is
// single-core): there is no core-1 hardware behind these entry points, so
// Ensure/Run/Post report failure instead of pretending a job ran. The slot
// state machine itself (slot.go) is shared and exercised by the host tests.
package core1

// Ensure reports false: no second HP core exists on this build.
func Ensure() bool { return false }

// Run reports false: there is no core 1 to run fn.
func Run(fn func()) bool {
	_ = fn
	return false
}

// Post reports false: there is no core 1 to post fn to.
func Post(fn func()) bool {
	_ = fn
	return false
}

// Idle is always true: no job can be in flight.
func Idle() bool { return true }

// Wait returns true immediately: nothing was posted, so the slot is idle.
func Wait() bool { return true }
