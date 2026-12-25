//go:build llgo && !darwin && !linux && !(windows && amd64) && !(embedded && sched_none)

package runtime

import "unsafe"

// Fallback external-thread cleanup hook for Wasm, bare-metal embedded, and
// non-amd64 Windows targets. Returns true only on single-threaded substrates
// where foreign OS threads cannot exist, and fails closed on multi-threaded
// targets lacking an OS thread-exit destructor hook.

//go:nosplit
func rtRegisterExtThreadExitHook(mpRaw unsafe.Pointer) bool {
	_ = mpRaw
	return !osSupportsThreads()
}
