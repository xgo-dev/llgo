//go:build llgo && !freestanding && !darwin && !linux

package runtime

// Non-Unix CPU profiler timer stubs (Windows).

func rtProfStartTimer(hz int) { _ = hz }
func rtProfStopTimer()        {}
