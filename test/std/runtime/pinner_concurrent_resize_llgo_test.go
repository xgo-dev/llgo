//go:build llgo

package runtime_test

import (
	"runtime"
	"sync"
	"testing"
	_ "unsafe"
)

//go:linkname rtReadPinnerStats runtime.rtReadPinnerStats
func rtReadPinnerStats(live, tableCap, liveCap *uintptr)

func TestPinnerSharedRefCountExactLiveStats(t *testing.T) {
	readLive := func() (uintptr, uintptr, uintptr) {
		var live, tableCap, liveCap uintptr
		rtReadPinnerStats(&live, &tableCap, &liveCap)
		return live, tableCap, liveCap
	}

	base, _, _ := readLive()
	obj := &pinnerTrackedObj{tag: 0xCAFE}

	var p1, p2, p3 runtime.Pinner
	p1.Pin(obj)
	if live, _, _ := readLive(); live != base+1 {
		p1.Unpin()
		t.Fatalf("after 1st Pin: live=%d, want %d", live, base+1)
	}

	// Second Pinner pinning the same object must share the single live entry
	// and increment its refcount (fails immediately if e.count++ is missing).
	p2.Pin(obj)
	if live, _, _ := readLive(); live != base+1 {
		p1.Unpin()
		p2.Unpin()
		t.Fatalf("after 2nd overlapping Pin: live=%d, want %d", live, base+1)
	}

	// Partial Unpin must keep the object pinned until p2 also unpins.
	p1.Unpin()
	if live, _, _ := readLive(); live != base+1 {
		p2.Unpin()
		t.Fatalf("after p1.Unpin() with p2 still pinned: live=%d, want %d (refcount lost!)", live, base+1)
	}

	// Overlapping 3rd pin + p2.Unpin must still retain live == base+1.
	p3.Pin(obj)
	p2.Unpin()
	if live, _, _ := readLive(); live != base+1 {
		p3.Unpin()
		t.Fatalf("after p3.Pin + p2.Unpin: live=%d, want %d", live, base+1)
	}

	// Final Unpin must drop live back to exact baseline.
	p3.Unpin()
	if live, _, _ := readLive(); live != base {
		t.Fatalf("after final p3.Unpin(): live=%d, want %d", live, base)
	}

	// Concurrent overlapping pins across workers must return cleanly to base.
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				var p runtime.Pinner
				p.Pin(obj)
				p.Unpin()
			}
		}()
	}
	wg.Wait()
	if live, _, _ := readLive(); live != base {
		t.Fatalf("after concurrent shared pin waves: live=%d, want %d", live, base)
	}
	runtime.KeepAlive(obj)
}
