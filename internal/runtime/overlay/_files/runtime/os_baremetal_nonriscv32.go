//go:build llgo && embedded && !riscv32

package runtime

//go:nosplit
func osNanotime() int64 { return bmNanotimeHook() + bmClockOffsetNs }

// osIdleWaitNs waits for the scheduler's idle park. On bare metal it first
// lets a light-sleep hook park the CPU (and compensate the clock) when the
// wait is long enough; otherwise it keeps the existing busy-wait path.
//
//go:nosplit
func osIdleWaitNs(ns int64) {
	if ns <= 0 {
		return
	}
	bmIdleWaitNsHook(ns)
}
