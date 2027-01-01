//go:build llgo && (!llgo_dsim || embedded || wasm) && !(embedded && sched_none)

package runtime

// Zero-cost scheduler/GC simulator hook stubs for non-dsim builds that
// include the M:N scheduler. All helpers inline and fold away completely.

//go:nosplit
//go:nowritebarrierrec
func dsimPreSpawnWorker(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func dsimCancelSpawnWorker(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func dsimWaitWorkerSpawned(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func dsimOnWorkerStarted(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func dsimOnWorkerExit(mp *mState) { _ = mp }

//go:nosplit
func dsimWorkerTurn(mp *mState, point uint32) { _, _ = mp, point }

//go:nosplit
func dsimOnGReady(gp *g) { _ = gp }

//go:nosplit
func dsimOnGStep(mp *mState, gp *g, entering bool) { _, _, _ = mp, gp, entering }

//go:nosplit
//go:nowritebarrierrec
func dsimOnSteal(dst, victim *pState, gp *g) { _, _, _ = dst, victim, gp }

//go:nosplit
//go:nowritebarrierrec
func dsimOnPAttach(mp *mState, pp *pState) { _, _ = mp, pp }

//go:nosplit
//go:nowritebarrierrec
func dsimOnPRelease(mp *mState, pp *pState) { _, _ = mp, pp }

//go:nosplit
func dsimOnProcsResize(prev, next int) { _, _ = prev, next }

//go:nosplit
//go:nowritebarrierrec
func dsimOnSTW(kind uint32, entering bool) { _, _ = kind, entering }

//go:nosplit
func dsimIsYieldParked(mp *mState) bool { _ = mp; return false }

//go:nosplit
//go:nowritebarrierrec
func dsimConcScanBudget(defaultMax uint32) uint32 { return defaultMax }

//go:nosplit
func dsimAfterConcMarkSlice(mp *mState, scanned uintptr, wantTerm bool) {
	_, _, _ = mp, scanned, wantTerm
}

//go:nosplit
func dsimOnFinalizerDrain(queued, done uint64) { _, _ = queued, done }

//go:nosplit
func dsimSysmonShouldPark() bool { return false }
