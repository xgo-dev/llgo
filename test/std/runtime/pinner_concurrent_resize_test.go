package runtime_test

import (
	"runtime"
	"sync"
	"testing"
)

// TestPinnerConcurrentBootBoundaryAndResizeStress stresses concurrent
// runtime.Pinner.Pin/Unpin across the 64-pin boot/OS-page transition boundary
// (matching Windows IOCP internal/poll.FD.execIO pinning overlapped structs and
// 4 KiB I/O buffers under multi-worker HTTP load) together with concurrent GC
// cycles and burst-grow/shrink waves.
func TestPinnerConcurrentBootBoundaryAndResizeStress(t *testing.T) {
	t.Run("Oscillate64BoundaryWithNonZeroBuffersAndGC", func(t *testing.T) {
		var baseline runtime.Pinner
		hold := make([][]byte, 62)
		for i := range hold {
			buf := make([]byte, 4096)
			buf[0] = byte(i + 1)
			buf[512] = 'H'
			hold[i] = buf
			baseline.Pin(&buf[0])
		}
		defer baseline.Unpin()

		var wg sync.WaitGroup
		const workers = 4
		const iters = 3000
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					var p runtime.Pinner
					a := make([]byte, 4096)
					b := make([]byte, 4096)
					a[512] = byte('A' + wid)
					b[512] = byte('a' + wid)
					p.Pin(&a[0])
					p.Pin(&b[0])
					if i%500 == 0 && wid == 0 {
						runtime.GC()
					}
					p.Unpin()
				}
			}(w)
		}
		wg.Wait()

		for i, buf := range hold {
			if buf[0] != byte(i+1) || buf[512] != 'H' {
				t.Fatalf("baseline pinned buffer %d corrupted: got (%d, %d)", i, buf[0], buf[512])
			}
		}
	})

	t.Run("BurstGrowShrinkToZeroAndSharedRefCount", func(t *testing.T) {
		shared := make([]byte, 1024)
		shared[0] = 0x5A
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				for round := 0; round < 12; round++ {
					var p runtime.Pinner
					p.Pin(&shared[0])
					n := 80 + (wid+round)%40
					objs := make([][]byte, n)
					for i := 0; i < n; i++ {
						b := make([]byte, 128)
						b[0] = byte(i ^ wid)
						objs[i] = b
						p.Pin(&b[0])
					}
					if round%4 == 0 && wid == 0 {
						runtime.GC()
					}
					for i, b := range objs {
						if b[0] != byte(i^wid) {
							t.Errorf("burst pinned obj %d corrupted", i)
							return
						}
					}
					p.Unpin()
				}
			}(w)
		}
		wg.Wait()
		if shared[0] != 0x5A {
			t.Fatalf("shared pinned buffer corrupted: got %#x, want 0x5a", shared[0])
		}
	})
}
