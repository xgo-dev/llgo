//go:build !wasm && !baremetal && !nogc

package runtimehooks

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"
)

func readUint64Metric(t *testing.T, name string) uint64 {
	t.Helper()
	samples := []metrics.Sample{{Name: name}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		t.Fatalf("metric %s kind = %v, want Uint64", name, samples[0].Value.Kind())
	}
	return samples[0].Value.Uint64()
}

func filteredEnv(drop ...string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		skip := false
		for _, k := range drop {
			if strings.HasPrefix(kv, k+"=") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

var (
	memLimitTransientSink []byte
	memLimitSmallSink     *[1024]byte
)

//go:noinline
func allocTransientByteChunk(sz int) {
	b := make([]byte, sz)
	b[0] = 1
	b[len(b)-1] = 2
	memLimitTransientSink = b
}

//go:noinline
func allocTransientSmall1K() {
	p := new([1024]byte)
	p[0] = 3
	p[1023] = 4
	memLimitSmallSink = p
}

func TestMemoryLimitQueryAndRoundTrip(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	if got := debug.SetMemoryLimit(-1); got != orig {
		t.Fatalf("query SetMemoryLimit(-1) = %d, want %d", got, orig)
	}
	if got := debug.SetMemoryLimit(-99999); got != orig {
		t.Fatalf("query SetMemoryLimit(-99999) = %d, want %d", got, orig)
	}

	const first int64 = 128 << 20
	const second int64 = 64 << 20
	if prev := debug.SetMemoryLimit(first); prev != orig {
		t.Fatalf("SetMemoryLimit(%d) returned %d, want %d", first, prev, orig)
	}
	if cur := debug.SetMemoryLimit(-1); cur != first {
		t.Fatalf("query after set = %d, want %d", cur, first)
	}
	if prev := debug.SetMemoryLimit(second); prev != first {
		t.Fatalf("SetMemoryLimit(%d) returned %d, want %d", second, prev, first)
	}
	if prev := debug.SetMemoryLimit(math.MaxInt64); prev != second {
		t.Fatalf("SetMemoryLimit(MaxInt64) returned %d, want %d", prev, second)
	}

	// Concurrent linearizable exchange: every written value must be observed
	// exactly once across all returned previous values plus the final value.
	const n = 16
	base := int64(256 << 20)
	debug.SetMemoryLimit(base)
	prevCh := make(chan int64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(v int64) {
			defer wg.Done()
			prevCh <- debug.SetMemoryLimit(v)
		}(base + int64(i+1)*(1<<20))
	}
	wg.Wait()
	close(prevCh)

	counts := map[int64]int{base: 1}
	for i := 0; i < n; i++ {
		counts[base+int64(i+1)*(1<<20)]++
	}
	for v := range prevCh {
		counts[v]--
	}
	counts[debug.SetMemoryLimit(orig)]--
	for v, c := range counts {
		if c != 0 {
			t.Fatalf("concurrent SetMemoryLimit lost value %d (balance %d)", v, c)
		}
	}
}

func TestMemoryLimitMetricsParity(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	for _, lim := range []int64{96 << 20, 48 << 20, math.MaxInt64, orig} {
		debug.SetMemoryLimit(lim)
		if got := debug.SetMemoryLimit(-1); got != lim {
			t.Fatalf("SetMemoryLimit(-1) = %d, want %d", got, lim)
		}
		if metric := readUint64Metric(t, "/gc/gomemlimit:bytes"); metric != uint64(lim) {
			t.Fatalf("/gc/gomemlimit:bytes = %d, want %d", metric, uint64(lim))
		}
	}
}

func TestMemoryLimitEnforcedWithGOGCOff(t *testing.T) {
	origGC := debug.SetGCPercent(-1)
	origLim := debug.SetMemoryLimit(math.MaxInt64)
	defer func() {
		memLimitTransientSink = nil
		memLimitSmallSink = nil
		debug.SetMemoryLimit(origLim)
		debug.SetGCPercent(origGC)
	}()

	runtime.GC()
	const lowLimit int64 = 16 << 20
	debug.SetMemoryLimit(lowLimit)

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	// Allocate 96 MiB (6x lowLimit) of transient garbage while GOGC=off.
	var peakAlloc uint64
	for i := 0; i < 768; i++ {
		allocTransientByteChunk(128 << 10) // 128 KiB * 768 = 96 MiB
		if i&15 == 15 {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peakAlloc {
				peakAlloc = ms.HeapAlloc
			}
		}
	}
	memLimitTransientSink = nil

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if after.NumGC <= before.NumGC+2 {
		t.Fatalf("expected multiple automatic GCs with GOGC=off + SetMemoryLimit(16MiB): NumGC %d -> %d",
			before.NumGC, after.NumGC)
	}
	if peakAlloc > uint64(lowLimit)*2 {
		t.Fatalf("peak HeapAlloc = %d MiB exceeded 2x soft limit (%d MiB) with GOGC=off",
			peakAlloc>>20, (lowLimit*2)>>20)
	}
	t.Logf("GOGC=off + 16MiB limit over 96MiB allocs: NumGC %d->%d, peakHeapAlloc=%dMiB, finalHeapSys=%dMiB",
		before.NumGC, after.NumGC, peakAlloc>>20, after.HeapSys>>20)
}

//go:noinline
func allocBurstInGoroutine(count, chunkBytes int) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		burst := make([][]byte, count)
		for i := range burst {
			b := make([]byte, chunkBytes)
			b[0] = byte(i)
			burst[i] = b
		}
		runtime.KeepAlive(burst)
	}()
	<-done
}

func TestMemoryLimitLoweringReleasesIdleSpans(t *testing.T) {
	origGC := debug.SetGCPercent(1000)
	origLim := debug.SetMemoryLimit(math.MaxInt64)
	defer func() {
		memLimitTransientSink = nil
		debug.SetMemoryLimit(origLim)
		debug.SetGCPercent(origGC)
	}()

	// Retain a small 4 MiB anchor with GOGC=1000 so gcIdleWarmBudget keeps
	// up to ~40 MiB of idle spans warm after a 32 MiB burst is reclaimed.
	anchor := make([]byte, 4<<20)
	anchor[0] = 42

	allocBurstInGoroutine(256, 128<<10) // 32 MiB transient burst
	runtime.GC()

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	// Lowering the limit below mapped heap must immediately release idle spans.
	debug.SetMemoryLimit(8 << 20)

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(anchor)

	if before.HeapSys < 20<<20 {
		t.Fatalf("expected warm idle spans before lowering limit: HeapSys=%dMiB HeapAlloc=%dMiB",
			before.HeapSys>>20, before.HeapAlloc>>20)
	}
	if after.HeapSys > before.HeapSys/2 {
		t.Fatalf("expected HeapSys to drop sharply after SetMemoryLimit(8MiB): before=%dMiB after=%dMiB (HeapAlloc=%dMiB)",
			before.HeapSys>>20, after.HeapSys>>20, after.HeapAlloc>>20)
	}
	t.Logf("Lowering limit to 8MiB: HeapSys %dMiB -> %dMiB (HeapAlloc %dMiB -> %dMiB)",
		before.HeapSys>>20, after.HeapSys>>20, before.HeapAlloc>>20, after.HeapAlloc>>20)
}

func TestMemoryLimitMulticoreEnforcement(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	origGC := debug.SetGCPercent(-1)
	origLim := debug.SetMemoryLimit(math.MaxInt64)
	defer func() {
		debug.SetMemoryLimit(origLim)
		debug.SetGCPercent(origGC)
		runtime.GOMAXPROCS(origProcs)
	}()

	runtime.GC()
	const limit int64 = 24 << 20
	debug.SetMemoryLimit(limit)

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var local []byte
			for i := 0; i < 256; i++ {
				b := make([]byte, 128<<10) // 4 * 32 MiB = 128 MiB total
				b[0] = byte(id ^ i)
				local = b
			}
			runtime.KeepAlive(local)
		}(g)
	}
	wg.Wait()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.NumGC <= before.NumGC+2 {
		t.Fatalf("expected multicore automatic GCs with GOGC=off + SetMemoryLimit(24MiB): NumGC %d->%d",
			before.NumGC, after.NumGC)
	}
	t.Logf("Multicore GOGC=off + 24MiB limit over 128MiB allocs: NumGC %d->%d, HeapAlloc=%dMiB, HeapSys=%dMiB",
		before.NumGC, after.NumGC, after.HeapAlloc>>20, after.HeapSys>>20)
}

type liveGraphNode struct {
	next    *liveGraphNode
	payload [56]byte
}

func TestMemoryLimitAntiThrashingLiveAboveLimit(t *testing.T) {
	origGC := debug.SetGCPercent(100)
	origLim := debug.SetMemoryLimit(math.MaxInt64)
	defer func() {
		memLimitSmallSink = nil
		debug.SetMemoryLimit(origLim)
		debug.SetGCPercent(origGC)
	}()

	// Retain ~16 MiB of scannable pointer-rich live objects so every GC cycle
	// performs substantial mark work that cannot reclaim this live set.
	const numNodes = 262144 // 262144 * 64 B = 16 MiB
	nodes := make([]*liveGraphNode, numNodes)
	var prev *liveGraphNode
	for i := 0; i < numNodes; i++ {
		n := &liveGraphNode{next: prev}
		n.payload[0] = byte(i)
		nodes[i] = n
		prev = n
	}

	// Set GOGC=off and a soft limit well below the 16 MiB live heap.
	debug.SetGCPercent(-1)
	debug.SetMemoryLimit(2 << 20)

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	// Allocate 24 MiB of small 1 KiB objects; the anti-thrashing GC CPU limiter
	// must allow forward progress without spinning in a 100% GC livelock.
	start := time.Now()
	const allocCount = 24576 // 24 MiB
	for i := 0; i < allocCount; i++ {
		allocTransientSmall1K()
	}
	elapsed := time.Since(start)
	memLimitSmallSink = nil

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	lastLimCycle := readUint64Metric(t, "/gc/limiter/last-enabled:gc-cycle")

	// Confirm the live graph remained intact and reachable.
	if nodes[numNodes-1] == nil || nodes[numNodes-1].next != nodes[numNodes-2] {
		t.Fatal("retained live graph corrupted")
	}
	runtime.KeepAlive(nodes)

	if elapsed > 10*time.Second {
		t.Fatalf("allocation loop stalled for %v under live-above-limit pressure (NumGC %d->%d)",
			elapsed, before.NumGC, after.NumGC)
	}
	if after.NumGC <= before.NumGC {
		t.Fatalf("expected GC cycles to run under memory limit pressure: NumGC %d->%d",
			before.NumGC, after.NumGC)
	}
	t.Logf("Anti-thrashing live(16MiB) > limit(2MiB): 24MiB allocs completed in %v, NumGC %d->%d, limiterLastCycle=%d",
		elapsed, before.NumGC, after.NumGC, lastLimCycle)
}

func TestGOMEMLIMITEnvHelper(t *testing.T) {
	mode := os.Getenv("LLGO_TEST_GOMEMLIMIT_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "query":
		got := debug.SetMemoryLimit(-1)
		metric := readUint64Metric(t, "/gc/gomemlimit:bytes")
		gogc := readUint64Metric(t, "/gc/gogc:percent")
		fmt.Printf("GOMEMLIMIT_HELPER limit=%d metric=%d gogc=%d\n", got, metric, gogc)
	case "enforce_gogc_off":
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < 640; i++ {
			allocTransientByteChunk(128 << 10) // 80 MiB total
		}
		memLimitTransientSink = nil
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		got := debug.SetMemoryLimit(-1)
		gogc := readUint64Metric(t, "/gc/gogc:percent")
		fmt.Printf("GOMEMLIMIT_ENFORCE limit=%d gogc=%d before=%d after=%d alloc=%d\n",
			got, gogc, before.NumGC, after.NumGC, after.HeapAlloc)
	}
}

func TestGOMEMLIMITEnvVarParsingAndEnforcement(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	validCases := []struct {
		envVal string
		want   int64
	}{
		{"off", math.MaxInt64},
		{"", math.MaxInt64},
		{"8192", 8192},
		{"4096B", 4096},
		{"1024KiB", 1 << 20},
		{"48MiB", 48 << 20},
		{"2GiB", 2 << 30},
		{"1TiB", 1 << 40},
	}
	for _, tc := range validCases {
		t.Run("env_"+tc.envVal, func(t *testing.T) {
			cmd := exec.Command(exe, "-test.v", "-test.run=^TestGOMEMLIMITEnvHelper$")
			env := filteredEnv("GOMEMLIMIT", "GOGC", "LLGO_TEST_GOMEMLIMIT_HELPER")
			env = append(env, "LLGO_TEST_GOMEMLIMIT_HELPER=query", "GOMEMLIMIT="+tc.envVal)
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("subprocess GOMEMLIMIT=%q failed: %v\nout:\n%s", tc.envVal, runErr, string(out))
			}
			wantMarker := fmt.Sprintf("GOMEMLIMIT_HELPER limit=%d metric=%d", tc.want, uint64(tc.want))
			if !strings.Contains(string(out), wantMarker) {
				t.Fatalf("GOMEMLIMIT=%q: missing %q in output:\n%s", tc.envVal, wantMarker, string(out))
			}
		})
	}

	t.Run("env_GOGC_off_and_GOMEMLIMIT_16MiB", func(t *testing.T) {
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestGOMEMLIMITEnvHelper$")
		env := filteredEnv("GOMEMLIMIT", "GOGC", "LLGO_TEST_GOMEMLIMIT_HELPER")
		env = append(env, "LLGO_TEST_GOMEMLIMIT_HELPER=enforce_gogc_off", "GOGC=off", "GOMEMLIMIT=16MiB")
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("subprocess failed: %v\nout:\n%s", runErr, string(out))
		}
		var lim, gogc, beforeGC, afterGC, alloc uint64
		found := false
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "GOMEMLIMIT_ENFORCE ") {
				if _, serr := fmt.Sscanf(line, "GOMEMLIMIT_ENFORCE limit=%d gogc=%d before=%d after=%d alloc=%d",
					&lim, &gogc, &beforeGC, &afterGC, &alloc); serr == nil {
					found = true
					break
				}
			}
		}
		if !found {
			t.Fatalf("missing GOMEMLIMIT_ENFORCE line in output:\n%s", string(out))
		}
		if lim != 16<<20 {
			t.Fatalf("limit = %d, want %d", lim, uint64(16<<20))
		}
		if gogc != ^uint64(0) {
			t.Fatalf("gogc metric = %d, want ^uint64(0) for GOGC=off", gogc)
		}
		if afterGC <= beforeGC+2 {
			t.Fatalf("expected automatic GCs with GOGC=off + GOMEMLIMIT=16MiB: %d -> %d", beforeGC, afterGC)
		}
		if alloc > 32<<20 {
			t.Fatalf("final HeapAlloc = %d MiB exceeded 32 MiB", alloc>>20)
		}
	})

	t.Run("env_malformed_aborts", func(t *testing.T) {
		for _, bad := range []string{"64MB", "-10MiB", "100Gi", "invalid"} {
			cmd := exec.Command(exe, "-test.run=^TestGOMEMLIMITEnvHelper$")
			env := filteredEnv("GOMEMLIMIT", "GOGC", "LLGO_TEST_GOMEMLIMIT_HELPER")
			env = append(env, "LLGO_TEST_GOMEMLIMIT_HELPER=query", "GOMEMLIMIT="+bad)
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			if runErr == nil {
				t.Fatalf("malformed GOMEMLIMIT=%q unexpectedly succeeded:\n%s", bad, string(out))
			}
			if !strings.Contains(string(out), "malformed GOMEMLIMIT") {
				t.Fatalf("malformed GOMEMLIMIT=%q missing diagnostic in output:\n%s", bad, string(out))
			}
		}
	})
}
