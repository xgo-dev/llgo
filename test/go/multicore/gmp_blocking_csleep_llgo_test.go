//go:build llgo && !windows && !wasm

package multicore

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname gmpCUsleep C.usleep
func gmpCUsleep(usec uint32) int32

func init() {
	multicoreSubprocessModes["gmp_blocking_csleep"] = runGMPBlockingCSleepSubprocess
}

func runGMPBlockingCSleepSubprocess() {
	if runtime.GOMAXPROCS(0) != 2 {
		panic(fmt.Sprintf("expected GOMAXPROCS=2, got %d", runtime.GOMAXPROCS(0)))
	}

	const sleepers = 8
	var sleepersReturned atomic.Int32
	var sleepWG sync.WaitGroup
	start := time.Now()
	for i := 0; i < sleepers; i++ {
		sleepWG.Add(1)
		go func() {
			defer sleepWG.Done()
			gmpCUsleep(1_500_000)
			sleepersReturned.Add(1)
		}()
	}

	time.Sleep(25 * time.Millisecond)

	const fastWorkers = 4
	var fastDone atomic.Int64
	var fastWG sync.WaitGroup
	fastStart := time.Now()
	for w := 0; w < fastWorkers; w++ {
		fastWG.Add(1)
		go func() {
			defer fastWG.Done()
			ch := make(chan int, 1)
			for i := 0; i < 200; i++ {
				ch <- i
				v := <-ch
				if v != i {
					panic("chan mismatch")
				}
				if i%50 == 0 {
					_ = make([]byte, 4096)
				}
			}
			fastDone.Add(1)
		}()
	}
	runtime.GC()
	fastWG.Wait()
	fastElapsed := time.Since(fastStart)
	returnedBeforeFastDone := sleepersReturned.Load()
	sleepWG.Wait()
	totalElapsed := time.Since(start)

	if fastDone.Load() != fastWorkers {
		panic("fast workers did not complete")
	}
	if returnedBeforeFastDone != 0 || fastElapsed >= time.Second {
		panic(fmt.Sprintf("non-blocking goroutines were starved by C sleepers: fast=%v returned=%d total=%v",
			fastElapsed, returnedBeforeFastDone, totalElapsed))
	}
	fmt.Printf("PASS csleep_handoff sleepers=%d fast_ms=%d total_ms=%d\n",
		sleepers, fastElapsed.Milliseconds(), totalElapsed.Milliseconds())
}

// TestGMP_BlockingCSleepNoStarvation verifies that under GOMAXPROCS=2, 8
// concurrent goroutines blocking in C usleep(1.5s) hand off their Ps via
// sysmon so non-blocking Go goroutines finish well before the first sleeper returns.
func TestGMP_BlockingCSleepNoStarvation(t *testing.T) {
	out, err := runMulticoreSubprocessWithEnv(t, "gmp_blocking_csleep", 30*time.Second, "GOMAXPROCS=2")
	if err != nil {
		t.Fatalf("failed: %v\noutput:\n%s", err, out)
	}
	trimmed := strings.TrimSpace(out)
	if !strings.HasPrefix(trimmed, "PASS csleep_handoff ") {
		t.Fatalf("unexpected output: %q", trimmed)
	}
	t.Logf("%s", trimmed)
}
