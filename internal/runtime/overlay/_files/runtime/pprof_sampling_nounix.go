//go:build llgo && !freestanding && !darwin && !linux && !(windows && amd64)

package runtime

// Fallback CPU profiler timer stubs for targets without OS sampling support.

func rtProfStartTimer(hz int) { _ = hz }
func rtProfStopTimer()        {}
