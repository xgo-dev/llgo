//go:build llgo && !wasm && !baremetal && !nogc

package noescape_alloc_test

import (
	"runtime"
	"sync"
	"testing"
)

func TestSyncMapLoadZeroAllocExact(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	var m sync.Map
	var key any = "alpha"
	m.Store(key, 42)

	// Warmup.
	if v, ok := m.Load(key); !ok || v.(int) != 42 {
		t.Fatalf("warmup Load = (%v, %v), want (42, true)", v, ok)
	}
	runtime.GC()

	const iters = 2000
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	sum := 0
	for range iters {
		v, ok := m.Load(key)
		if !ok {
			panic("missing key")
		}
		sum += v.(int)
	}
	runtime.ReadMemStats(&after)
	if sum != iters*42 {
		t.Fatalf("sum = %d, want %d", sum, iters*42)
	}
	if delta := after.Mallocs - before.Mallocs; delta != 0 {
		t.Fatalf("sync.Map.Load allocated %d objects over %d calls, want 0", delta, iters)
	}
}
