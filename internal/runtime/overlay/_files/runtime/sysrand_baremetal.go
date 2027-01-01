//go:build llgo && baremetal

package runtime

import "unsafe"

// llgo_baremetal_rand_fill is the board/provider entropy hook. A board or
// radio package that owns a trusted source defines the strong C symbol; the
// weak Go fallback below fails closed, so crypto/rand never invents bytes.
//
//go:linkname bmRandFillHook C.llgo_baremetal_rand_fill
//llgointernal:weak
//go:noinline
//go:nosplit
func bmRandFillHook(buf unsafe.Pointer, n uint32) int32 {
	_, _ = buf, n
	return -1
}

// rtBaremetalRandFill is the runtime-side bridge used by
// crypto/internal/sysrand on bare metal. It returns 0 only when the active
// provider filled the request; any unavailable/untrusted state returns -1.
//
//go:noinline
//go:nosplit
func rtBaremetalRandFill(buf unsafe.Pointer, n uint32) int32 {
	if n == 0 {
		return 0
	}
	if buf == nil {
		return -1
	}
	if bmRandFillHook(buf, n) != 0 {
		return -1
	}
	return 0
}
