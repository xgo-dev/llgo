//go:build llgo && (freestanding || (!darwin && !linux && !windows)) && !(embedded && sched_none)

package runtime

// Zero-overhead stubs for freestanding, Wasm, and non-desktop targets.

//go:nosplit
//go:nowritebarrierrec
func rtCaptureCreatorPC() uintptr { return 0 }

//go:nosplit
//go:nowritebarrierrec
func rtSaveSTWFrame(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func rtClearSTWFrame(mp *mState) { _ = mp }

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapPrepare() {}

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapRelease() {}

//go:nosplit
//go:nowritebarrierrec
func rtWalkSTWMStack(mp *mState, dst *uintptr, maxN int) int {
	_, _, _ = mp, dst, maxN
	return 0
}
