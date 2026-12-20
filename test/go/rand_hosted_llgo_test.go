//go:build llgo && !baremetal

package gotest

import (
	"sync/atomic"
	"testing"
	"unsafe"
)

//go:linkname randNoM github.com/xgo-dev/llgo/runtime/internal/runtime.fastrand64G
func randNoM(g unsafe.Pointer) uint64

//go:linkname randFallbackCounter github.com/xgo-dev/llgo/runtime/internal/runtime.fallbackRandState
var randFallbackCounter uint64

func TestHostedRandNoM(t *testing.T) {
	// Pass the scheduler-stack input explicitly. The two draws straddle the
	// old 32-bit wrap boundary without paying for 2^32 calls.
	old := atomic.SwapUint64(&randFallbackCounter, 1<<32-1)
	defer atomic.StoreUint64(&randFallbackCounter, old)
	first, second := randNoM(nil), randNoM(nil)
	if got := atomic.LoadUint64(&randFallbackCounter); got != 1<<32+1 {
		t.Fatalf("fallback counter = %d, want %d", got, uint64(1<<32+1))
	}
	if first == second {
		t.Fatal("consecutive fallback draws repeated across the 32-bit boundary")
	}
}
