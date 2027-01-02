package spinlock

import (
	"sync"
	"testing"
	"time"
)

func TestLockMutualExclusion(t *testing.T) {
	var l Lock
	var counter int
	var wg sync.WaitGroup
	const goroutines, iters = 4, 2000
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				l.Lock()
				counter++
				l.Unlock()
			}
		}()
	}
	wg.Wait()
	if counter != goroutines*iters {
		t.Fatalf("counter = %d, want %d", counter, goroutines*iters)
	}
}

func TestUnlockReleases(t *testing.T) {
	var l Lock
	l.Lock()
	l.Unlock()
	l.Lock()
	l.Unlock()
}

func TestLockSpinsUntilReleased(t *testing.T) {
	var l Lock
	l.Lock()
	acquired := make(chan struct{})
	go func() {
		l.Lock()
		close(acquired)
		l.Unlock()
	}()
	// Let the waiter reach the test-and-test-and-set spin loop before releasing.
	time.Sleep(10 * time.Millisecond)
	l.Unlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire lock")
	}
}
