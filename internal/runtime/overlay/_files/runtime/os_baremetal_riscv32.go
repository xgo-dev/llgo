//go:build llgo && embedded && riscv32

package runtime

// Keep the monotonic-clock read out of the hot scheduler functions on RV32.
// Inlining the clock-offset add into rtStepSingleM/Slow bloats their code and
// shifts the channel/scheduler hot path; the out-of-line call is cheap on the
// idle/timer-poll paths and keeps the scheduler footprint stable.
//
//go:nosplit
//go:noinline
func osNanotime() int64 { return bmNanotimeHook() + bmClockOffsetNs }

// Keep the optional light-sleep hook out of the scheduler's idle wait path so
// it does not inflate rtStepSingleMSlow on RV32.
//
//go:nosplit
//go:noinline
func osIdleWaitNs(ns int64) {
	if ns <= 0 {
		return
	}
	bmIdleWaitNsHook(ns)
}
