//go:build llgo && !wasm && !windows

package multicore

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	multicoreSubprocessModes["mcache_scavenge_stress"] = runMCacheScavengeSubprocess
}

type mcacheSmallScan struct {
	next  *mcacheSmallScan
	magic uint64
	id    uint64
	seq   uint64
}

type mcacheMedScan struct {
	child *mcacheSmallScan
	buf   []byte
	tag   uint64
	pad   [12]uint64
}

func checkMCacheZeroBytes(b []byte) {
	for i := 0; i < len(b); i++ {
		if b[i] != 0 {
			panic(fmt.Sprintf("non-zero byte at %d (got %d) in fresh len=%d alloc", i, b[i], len(b)))
		}
	}
}

func mcacheCurrentRSSKiB() int64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return -1
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return -1
	}
	return v
}

func runMCacheConcurrentAllocAndWorkerChurn() uint64 {
	const workers = 8
	const rounds = 2500

	var stopGC atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(2)
	go func() {
		defer gcWG.Done()
		procsCycle := [4]int{4, 1, 4, 2}
		for step := 0; !stopGC.Load(); step++ {
			runtime.GC()
			if step%3 == 0 {
				runtime.GOMAXPROCS(procsCycle[(step/3)%len(procsCycle)])
			}
			runtime.Gosched()
		}
		runtime.GOMAXPROCS(4)
	}()
	go func() {
		defer gcWG.Done()
		var prev runtime.MemStats
		runtime.ReadMemStats(&prev)
		for !stopGC.Load() {
			var cur runtime.MemStats
			runtime.ReadMemStats(&cur)
			if cur.Mallocs < prev.Mallocs {
				panic(fmt.Sprintf("ReadMemStats Mallocs regressed: %d -> %d", prev.Mallocs, cur.Mallocs))
			}
			if cur.TotalAlloc < prev.TotalAlloc {
				panic(fmt.Sprintf("ReadMemStats TotalAlloc regressed: %d -> %d", prev.TotalAlloc, cur.TotalAlloc))
			}
			if cur.TotalAlloc < cur.Alloc {
				panic(fmt.Sprintf("ReadMemStats TotalAlloc %d < Alloc %d", cur.TotalAlloc, cur.Alloc))
			}
			prev = cur
			runtime.Gosched()
		}
	}()

	var wg sync.WaitGroup
	results := make([]uint64, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		id := uint64(w + 1)
		go func() {
			defer wg.Done()
			const win = 32
			liveSmall := make([]*mcacheSmallScan, win)
			liveMed := make([]*mcacheMedScan, win)
			liveNoScan := make([][]byte, win)
			sizes := [8]int{16, 32, 48, 64, 128, 256, 512, 2048}

			var acc uint64
			for i := 0; i < rounds; i++ {
				slot := i % win
				seq := uint64(i + 1)
				magic := (id << 40) ^ (seq * 0x9e3779b97f4a7c15)

				s := new(mcacheSmallScan)
				if s.next != nil || s.magic != 0 || s.id != 0 || s.seq != 0 {
					panic("smallScan not zero-initialized")
				}
				s.next = liveSmall[slot]
				s.magic = magic
				s.id = id
				s.seq = seq
				liveSmall[slot] = s

				sz := sizes[i&7]
				buf := make([]byte, sz)
				if i%17 == 0 {
					checkMCacheZeroBytes(buf)
				}
				buf[0] = byte(id)
				buf[sz-1] = byte(seq)
				liveNoScan[slot] = buf

				m := new(mcacheMedScan)
				if m.child != nil || m.tag != 0 || m.pad[11] != 0 {
					panic("medScan not zero-initialized")
				}
				m.child = s
				m.buf = buf
				m.tag = magic ^ 0x55aa55aa
				liveMed[slot] = m

				if i%128 == 0 {
					big := make([]byte, 65536)
					if big[0] != 0 || big[65535] != 0 {
						panic("large alloc not zeroed")
					}
					big[0] = byte(id)
					big[65535] = byte(seq)
					acc += uint64(big[0]) + uint64(big[65535])
				}

				if i%64 == 63 {
					for k := 0; k < win; k++ {
						ms := liveMed[k]
						if ms == nil {
							continue
						}
						ss := ms.child
						if ss == nil || ss.id != id || ms.tag != (ss.magic^0x55aa55aa) {
							panic("live object graph corrupted under concurrent mcache/STW")
						}
						if len(ms.buf) == 0 || ms.buf[0] != byte(id) || ms.buf[len(ms.buf)-1] != byte(ss.seq) {
							panic("live noscan buffer corrupted under concurrent mcache/STW")
						}
						if ss.next != nil && ss.next.next != nil {
							ss.next.next = nil
						}
						acc += ss.seq
					}
				}
			}
			results[id-1] = acc
		}()
	}
	wg.Wait()
	stopGC.Store(true)
	gcWG.Wait()

	var total uint64
	for _, v := range results {
		total += v
	}
	return total
}

func runMCachePeakBurstAndScavengeCheck() {
	anchor := make([][]byte, 64)
	for i := range anchor {
		b := make([]byte, 16384)
		for off := 0; off < len(b); off += 4096 {
			b[off] = byte(i + 1)
		}
		anchor[i] = b
	}

	smallBurst := make([][]byte, 98304)
	for i := range smallBurst {
		b := make([]byte, 256)
		b[0] = byte(i)
		b[255] = byte(i >> 8)
		smallBurst[i] = b
	}
	largeBurst := make([][]byte, 384)
	for i := range largeBurst {
		b := make([]byte, 65536)
		for off := 0; off < len(b); off += 4096 {
			b[off] = byte(i + 7)
		}
		largeBurst[i] = b
	}

	var msPeak, msGC1, msGC3, msFree runtime.MemStats
	runtime.ReadMemStats(&msPeak)
	rssPeak := mcacheCurrentRSSKiB()

	peakGuard := uint64(smallBurst[len(smallBurst)-1][255]) + uint64(largeBurst[len(largeBurst)-1][4096])
	runtime.KeepAlive(smallBurst)
	runtime.KeepAlive(largeBurst)
	if peakGuard == 999999 {
		panic("unreachable")
	}

	smallBurst = nil
	largeBurst = nil

	runtime.GC()
	runtime.ReadMemStats(&msGC1)
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&msGC3)
	rssGC3 := mcacheCurrentRSSKiB()

	debug.FreeOSMemory()
	runtime.ReadMemStats(&msFree)
	rssFree := mcacheCurrentRSSKiB()

	for i := range anchor {
		for off := 0; off < len(anchor[i]); off += 4096 {
			if anchor[i][off] != byte(i+1) {
				panic("anchor corrupted after scavenging")
			}
		}
	}

	if msPeak.HeapSys < 32<<20 {
		panic(fmt.Sprintf("expected peak HeapSys >= 32 MiB, got %d", msPeak.HeapSys))
	}
	if msGC1.HeapSys >= msPeak.HeapSys/2 {
		panic(fmt.Sprintf("GC #1 did not scavenge burst HeapSys: peak=%d gc1=%d", msPeak.HeapSys, msGC1.HeapSys))
	}
	if msGC3.HeapSys >= msPeak.HeapSys/4 {
		panic(fmt.Sprintf("GC #3 did not age/scavenge idle spans: peak=%d gc3=%d", msPeak.HeapSys, msGC3.HeapSys))
	}
	if msFree.HeapSys > msGC3.HeapSys {
		panic(fmt.Sprintf("FreeOSMemory increased HeapSys: gc3=%d free=%d", msGC3.HeapSys, msFree.HeapSys))
	}
	if !effIsRaceEnabled() && rssPeak > 0 && rssGC3 > 0 && rssGC3 >= (rssPeak*3)/4 {
		panic(fmt.Sprintf("expected OS RSS drop after burst GC: peak=%dKiB gc3=%dKiB free=%dKiB", rssPeak, rssGC3, rssFree))
	}
	fmt.Printf("PASS mcache_scavenge peak_sys=%d gc1_sys=%d gc3_sys=%d free_sys=%d rss_peak_kib=%d rss_gc3_kib=%d rss_free_kib=%d\n",
		msPeak.HeapSys, msGC1.HeapSys, msGC3.HeapSys, msFree.HeapSys, rssPeak, rssGC3, rssFree)
}

func runMCacheScavengeSubprocess() {
	if runtime.GOMAXPROCS(0) != 4 {
		panic(fmt.Sprintf("expected GOMAXPROCS=4, got %d", runtime.GOMAXPROCS(0)))
	}
	chk := runMCacheConcurrentAllocAndWorkerChurn()
	if chk == 0 {
		panic("zero checksum from concurrent alloc stress")
	}
	runMCachePeakBurstAndScavengeCheck()
}

// TestMulticore_MCacheTLABAndUnlockedScavengeStress executes a GOMAXPROCS=4
// stress workload across 3 isolated subprocess runs covering concurrent
// scan/noscan allocation + GOMAXPROCS worker churn + peak burst scavenging.
func TestMulticore_MCacheTLABAndUnlockedScavengeStress(t *testing.T) {
	for run := 0; run < 3; run++ {
		out, err := runMulticoreSubprocessWithEnv(t, "mcache_scavenge_stress", 30*time.Second, "GOMAXPROCS=4")
		if err != nil {
			t.Fatalf("run %d failed: %v\noutput:\n%s", run, err, out)
		}
		trimmed := strings.TrimSpace(out)
		if !strings.HasPrefix(trimmed, "PASS mcache_scavenge ") {
			t.Fatalf("run %d unexpected output: %q", run, trimmed)
		}
		t.Logf("run %d: %s", run, trimmed)
	}
}
