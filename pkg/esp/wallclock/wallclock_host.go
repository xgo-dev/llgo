//go:build !(llgo && baremetal)

package wallclock

// setRuntime is a no-op on hosted builds: time.Now already reads the OS
// wall clock, and the virtual anchor this package keeps exists so tests and
// portable code can drive the same monotonic-offset logic.
func setRuntime(unixNs int64) {
	_ = unixNs
}
