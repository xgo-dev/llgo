// esp-psram-s31: ESP32-S31 PSRAM bandwidth and stress probe.
//
// The demo allocates a 2 MiB slice on the Go heap (which lives in PSRAM on
// this target) and exercises the PSRAM clock path end to end:
//
//   - baseline write/read bandwidth with a full-buffer verify at 320 MHz;
//   - a CPU frequency walk 80 <-> 160 <-> 320 MHz through pm.SetCPUFreq,
//     verifying the whole buffer after every switch: the MSPI speed-mode
//     sync lowers the PSRAM bus clock before the CPU clock drops below
//     150 MHz and restores 200 MHz once it is back;
//   - automatic light sleep through pm.Configure: the CPU parks on the 40 MHz
//     XTAL, which lowers the PSRAM bus clock too, and the buffer is verified
//     again after the wake;
//   - concurrent goroutines writing and verifying the buffer while another
//     goroutine keeps switching the CPU frequency.
//
// Expected markers: "psram: ..." lines ending with "psram: DONE".
package main

import (
	"runtime"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

const size = 2 << 20 // 2 MiB

func fill(buf []byte, seed byte) {
	for i := range buf {
		buf[i] = byte(i*7) + seed
	}
}

// verify returns the first index whose byte does not match the pattern, or
// -1 when the whole buffer matches.
func verify(buf []byte, seed byte) int {
	for i, b := range buf {
		if b != byte(i*7)+seed {
			return i
		}
	}
	return -1
}

func measure(buf []byte, seed byte, tag string) bool {
	start := time.Now()
	fill(buf, seed)
	writeMs := time.Since(start).Milliseconds()
	start = time.Now()
	bad := verify(buf, seed)
	readMs := time.Since(start).Milliseconds()
	ok := bad < 0
	println("psram:", tag, "write_ms", int(writeMs), "read_ms", int(readMs), "verify", ok)
	if !ok {
		println("psram: VERIFY FAIL at", bad)
	}
	return ok
}

func setFreq(mhz int) bool {
	if err := pm.SetCPUFreq(mhz); err != nil {
		println("psram: SetCPUFreq", mhz, "failed:", err.Error())
		return false
	}
	println("psram: freq", mhz, "switches", int(pm.GetStats().Switches))
	return true
}

// idleWait blocks the caller on a channel while a helper goroutine sleeps, so
// the scheduler has no runnable work and can enter automatic light sleep.
func idleWait(d time.Duration) {
	done := make(chan struct{})
	go func() {
		time.Sleep(d)
		close(done)
	}()
	<-done
}

func main() {
	println("psram: start")
	buf := make([]byte, size)
	if !measure(buf, 0, "base320") {
		return
	}

	// DFS walk: the PSRAM bus clock follows the CPU frequency through the
	// MSPI speed-mode sync; verify the buffer after every switch.
	for round := 0; round < 3; round++ {
		for _, mhz := range []int{80, 160, 320, 160, 80, 320} {
			if !setFreq(mhz) {
				return
			}
			if !measure(buf, byte(round+mhz), "dfs") {
				return
			}
		}
	}
	println("psram: DFS OK")

	// Automatic light sleep: the CPU parks on the XTAL (40 MHz), which also
	// lowers the PSRAM bus clock, and restores it on wake.
	if err := pm.Configure(pm.Config{MaxFreqMHz: 320, MinFreqMHz: 320, LightSleep: true}); err != nil {
		println("psram: Configure failed:", err.Error())
		return
	}
	before := pm.GetStats()
	idleWait(2 * time.Second)
	after := pm.GetStats()
	println("psram: idle sleeps delta", int(after.LightSleeps-before.LightSleeps),
		"ms delta", int(after.LightSleepMs-before.LightSleepMs))
	if after.LightSleeps == before.LightSleeps {
		println("psram: LIGHT SLEEP DID NOT ENTER")
		return
	}
	if !measure(buf, 7, "after-idle") {
		return
	}
	println("psram: LIGHTSLEEP OK")

	// Concurrent read/write while the CPU frequency keeps switching: the
	// MSPI sync freezes the cache around every bus clock rewrite.
	const workers = 4
	chunk := size / workers
	var wg sync.WaitGroup
	stop := make(chan struct{})
	results := make([]bool, workers) // per-worker pass flag, no shared write
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			results[w] = true
			region := buf[w*chunk : (w+1)*chunk]
			for iter := 0; ; iter++ {
				seed := byte(w*31 + iter)
				// Yield between 64 KiB blocks so the frequency switch
				// interleaves with the workers mid-buffer.
				for off := 0; off < len(region); off += 64 << 10 {
					end := off + (64 << 10)
					if end > len(region) {
						end = len(region)
					}
					part := region[off:end]
					fill(part, seed)
					if bad := verify(part, seed); bad >= 0 {
						println("psram: CONCURRENT FAIL worker", w, "iter", iter, "at", off+bad)
						results[w] = false
						return
					}
					select {
					case <-stop:
						return
					default:
					}
					runtime.Gosched()
				}
			}
		}(w)
	}
	switched := true
	deadline := time.Now().Add(4 * time.Second)
	switches := 0
	for time.Now().Before(deadline) && switched {
		for _, mhz := range []int{80, 320, 160, 320} {
			if err := pm.SetCPUFreq(mhz); err != nil {
				println("psram: concurrent SetCPUFreq failed:", err.Error())
				switched = false
				break
			}
			switches++
			runtime.Gosched()
		}
	}
	println("psram: concurrent switches", switches)
	close(stop)
	wg.Wait()
	ok := switched
	for _, r := range results {
		ok = ok && r
	}
	if !ok {
		println("psram: CONCURRENT FAIL")
		return
	}
	println("psram: CONCURRENT OK")

	if !measure(buf, 99, "final") {
		return
	}
	println("psram: DONE")
}
