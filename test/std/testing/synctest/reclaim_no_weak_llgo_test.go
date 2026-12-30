//go:build go1.27

package synctest_test

import (
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Regression tests verifying that STW GC sweeps dead synctest channel, timer,
// and WaitGroup weak associations even when package weak is never used.

//go:noinline
func allocBubbledChannels(t *testing.T, count int) {
	synctest.Test(t, func(t *testing.T) {
		for range count {
			ch := make(chan int, 1)
			ch <- 1
			<-ch
			close(ch)

			unbuf := make(chan struct{})
			go func() {
				unbuf <- struct{}{}
			}()
			<-unbuf
			close(unbuf)
		}
	})
}

//go:noinline
func allocBubbledTimers(t *testing.T, count int) {
	synctest.Test(t, func(t *testing.T) {
		for range count {
			tm := time.NewTimer(time.Hour)
			tm.Stop()
		}
	})
}

//go:noinline
func allocBubbledWaitGroups(t *testing.T, count int) {
	synctest.Test(t, func(t *testing.T) {
		wgs := make([]*sync.WaitGroup, count)
		for i := range wgs {
			wg := new(sync.WaitGroup)
			wgs[i] = wg
			wg.Add(1)
		}
		runtime.KeepAlive(wgs)
	})
}

func runIsolated(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
	for range 3 {
		runtime.GC()
	}
}

func TestSynctestReclaimChannelsNoWeak(t *testing.T) {
	const count = 256
	runIsolated(func() {
		allocBubbledChannels(t, count)
	})
	for range count * 2 {
		ch := make(chan int, 1)
		ch <- 42
		if got := <-ch; got != 42 {
			t.Fatalf("got %d, want 42", got)
		}
		close(ch)

		unbuf := make(chan struct{})
		go func() {
			unbuf <- struct{}{}
		}()
		<-unbuf
		close(unbuf)
	}
}

func TestSynctestReclaimTimersNoWeak(t *testing.T) {
	const count = 256
	runIsolated(func() {
		allocBubbledTimers(t, count)
	})
	for range count * 2 {
		tm := time.NewTimer(time.Hour)
		tm.Reset(2 * time.Hour)
		tm.Stop()
	}
}

func TestSynctestReclaimWaitGroupsNoWeak(t *testing.T) {
	const count = 1024
	runIsolated(func() {
		allocBubbledWaitGroups(t, count)
	})
	synctest.Test(t, func(t *testing.T) {
		wgs := make([]*sync.WaitGroup, count*2)
		for i := range wgs {
			wg := new(sync.WaitGroup)
			wgs[i] = wg
			wg.Add(1)
			wg.Done()
			wg.Wait()
		}
		runtime.KeepAlive(wgs)
	})
}

func TestSynctestSurvivingObjectMetadataDrain(t *testing.T) {
	var liveCh chan int
	var liveTm *time.Timer
	var liveWG *sync.WaitGroup
	runIsolated(func() {
		synctest.Test(t, func(t *testing.T) {
			liveCh = make(chan int, 1)
			liveTm = time.NewTimer(time.Hour)
			liveWG = new(sync.WaitGroup)
			liveWG.Add(1)
			_ = time.AfterFunc(2*time.Hour, func() {})
		})
	})
	for range 5 {
		sink := make([][]byte, 256)
		for i := range sink {
			sink[i] = make([]byte, 256)
		}
		runtime.GC()
		runtime.KeepAlive(sink)
	}
	if cap(liveCh) != 1 {
		t.Fatalf("cap(liveCh) = %d, want 1", cap(liveCh))
	}
	runtime.KeepAlive(liveCh)
	runtime.KeepAlive(liveTm)
	runtime.KeepAlive(liveWG)
}
