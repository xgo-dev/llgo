//go:build llgo && freestanding && !darwin && !linux && !windows

package runtime

import "unsafe"

// Freestanding stubs for internal/synctest linknames pulled in by stdlib
// sync/time/syscall (wasip1/wasm, js/wasm and bare-metal embedded).

//go:linkname wasmSynctestRun internal/synctest.Run
func wasmSynctestRun(f func()) {
	if f != nil {
		f()
	}
}

//go:linkname wasmSynctestWait internal/synctest.Wait
//go:nosplit
func wasmSynctestWait() { rtSleepNs(0) }

//go:linkname wasmSynctestIsInBubble internal/synctest.IsInBubble
//go:nosplit
func wasmSynctestIsInBubble() bool { return false }

//go:linkname wasmSynctestAssociate internal/synctest.associate
//go:nosplit
func wasmSynctestAssociate(p unsafe.Pointer) int {
	_ = p
	return 0
}

//go:linkname wasmSynctestDisassociate internal/synctest.disassociate
//go:nosplit
func wasmSynctestDisassociate(p unsafe.Pointer) { _ = p }

//go:linkname wasmSynctestIsAssociated internal/synctest.isAssociated
//go:nosplit
func wasmSynctestIsAssociated(p unsafe.Pointer) bool {
	_ = p
	return false
}

//go:linkname wasmSynctestAcquire internal/synctest.acquire
func wasmSynctestAcquire() any { return nil }

//go:linkname wasmSynctestRelease internal/synctest.release
func wasmSynctestRelease(b any) { _ = b }

//go:linkname wasmSynctestInBubble internal/synctest.inBubble
func wasmSynctestInBubble(b any, f func()) {
	_ = b
	if f != nil {
		f()
	}
}
