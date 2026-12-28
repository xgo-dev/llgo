//go:build cgo && !wasm

package c11

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

var cgoBenchSink int

// TestCGoConcurrentLeafCallsWithSTW hammers non-allowlisted C.add_one calls
// concurrently with runtime.GC() STW cycles under GOMAXPROCS=4.
func TestCGoConcurrentLeafCallsWithSTW(t *testing.T) {
	orig := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(orig)

	var done atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		base := w * 10000
		go func() {
			defer wg.Done()
			sentinel := make([]int, 16)
			for i := range sentinel {
				sentinel[i] = base + i
			}
			for iter := 0; iter < 5000; iter++ {
				if got := addOne(base + iter); got != base+iter+1 {
					t.Errorf("addOne(%d) = %d, want %d", base+iter, got, base+iter+1)
					return
				}
				if (iter & 127) == 0 {
					for i, v := range sentinel {
						if v != base+i {
							t.Errorf("sentinel[%d] corrupted: got %d want %d", i, v, base+i)
							return
						}
					}
				}
			}
		}()
	}

	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for i := 0; i < 20 && !done.Load(); i++ {
			_ = make([]byte, 4096)
			runtime.GC()
		}
	}()

	wg.Wait()
	done.Store(true)
	gcWG.Wait()
}

func BenchmarkCGoLeafAddOne(b *testing.B) {
	acc := 0
	for i := 0; i < b.N; i++ {
		acc += addOne(i)
	}
	cgoBenchSink = acc
}
