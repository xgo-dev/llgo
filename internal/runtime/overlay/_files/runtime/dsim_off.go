//go:build llgo && (!llgo_dsim || embedded || wasm)

package runtime

// Zero-cost deterministic simulator stubs for default builds (without
// -tags=llgo_dsim) and bare-metal/wasm targets. rtDSimOn is an untyped false
// constant so all guarded hooks fold away completely before codegen with
// zero globals, zero RTTI, and zero instructions emitted on hot paths.

const rtDSimOn = false

const (
	dsimPtLoopTop   uint32 = 1
	dsimPtPostSTW1  uint32 = 2
	dsimPtAfterMark uint32 = 3

	dsimSTW1     uint32 = 1
	dsimSTW2     uint32 = 2
	dsimSTWFull  uint32 = 3
	dsimSTWProcs uint32 = 4
)

//go:nosplit
func rtDSimEnabled() bool { return false }

//go:nosplit
func dsimActive() bool { return false }

//go:nosplit
func dsimInitFromEnv(envs []string) { _ = envs }

//go:nosplit
func dsimNanotime() (int64, bool) { return 0, false }

//go:nosplit
func dsimWalltimeNs() (int64, bool) { return 0, false }

//go:nosplit
func dsimSleepNs(ns int64) bool { _ = ns; return false }

//go:nosplit
func dsimYield() bool { return false }

//go:nosplit
func dsimGetRandom(dst *byte, n uintptr) bool { _, _ = dst, n; return false }

//go:nosplit
//go:nowritebarrierrec
func dsimFutexWait(addr *uint32, val uint32, timeoutNs int64) bool {
	_, _, _ = addr, val, timeoutNs
	return false
}

//go:nosplit
//go:nowritebarrierrec
func dsimFutexWake(addr *uint32, count int32) bool {
	_, _ = addr, count
	return false
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnGCAllocSlow(mp *mState, bytes uintptr) { _, _ = mp, bytes }

//go:nosplit
func dsimBeforeExit(code int) { _ = code }

//go:nosplit
//go:nowritebarrierrec
func dsimFail(reason string, argA, argB uint64) { _, _, _ = reason, argA, argB }

// Control/telemetry entrypoints pulled by internal/dsim via //go:linkname.
// In default builds they emit zero simulator globals and fold to constants.

//go:nosplit
func rtDSimIsEnabled() bool { return false }

//go:nosplit
func rtDSimStart(seed uint64, gcEvery, preemptEvery uint32, maxSteps uint64) bool {
	_, _, _, _ = seed, gcEvery, preemptEvery, maxSteps
	return false
}

//go:nosplit
func rtDSimStop() {}

//go:nosplit
func rtDSimReadStats(out *[12]uint64) {
	if out != nil {
		for i := range out {
			out[i] = 0
		}
	}
}

//go:nosplit
func rtDSimCheckNow(checkQuiescent bool) uint32 {
	_ = checkQuiescent
	return 0
}

//go:nosplit
func rtDSimSetFailNoExit(enable bool) { _ = enable }

//go:nosplit
func rtDSimTriggerOracleSelfTest(reasonCode uint32) uint32 {
	_ = reasonCode
	return 0
}
