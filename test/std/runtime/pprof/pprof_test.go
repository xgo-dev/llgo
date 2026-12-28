package pprof_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

var cpuProfileSink uint64 = 1

// Keep the sampled function entirely computational. Checking the clock here
// can put samples in Windows time helpers instead of this function; recovering
// this caller from a foreign frame is a separate stack-unwinding contract.
// Carry a nonlinear result between batches so optimization cannot discard the
// work or replace a batch with one affine operation.
//
//go:noinline
func cpuProfileHotLoop(x uint64) uint64 {
	for i := 0; i < 100000; i++ {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		x *= 2685821657736338717
	}
	return x
}

func cpuProfileWork(d time.Duration) uint64 {
	start := time.Now()
	x := cpuProfileSink
	// Like Go's pprof CPU hog, require actual work as well as elapsed time.
	// A busy runner must not spend the whole sampling interval descheduled and
	// then finish after only checking the wall clock.
	minimumBatches := 500
	if runtime.GOARCH == "wasm" {
		// The classic WASI interpreter executes 500 batches for minutes, while
		// wasm has no CPU sampler and only needs real work during the interval.
		minimumBatches = 1
	}
	for batches := 0; batches < minimumBatches || time.Since(start) < d; batches++ {
		x = cpuProfileHotLoop(x)
	}
	cpuProfileSink = x
	return x
}

func TestCPUProfileWorkload(t *testing.T) {
	const want uint64 = 0x2a08f1edef4e04ba
	if got := cpuProfileHotLoop(1); got != want {
		t.Fatalf("CPU profile workload = %#x, want %#x", got, want)
	}
}

func readCPUProfile(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("CPU profile is not valid gzip: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read CPU profile: %v", err)
	}
	if err := zr.Close(); err != nil {
		t.Fatalf("close CPU profile reader: %v", err)
	}
	return raw
}

// cpuProfileContains reports a statistical result, not profile validity. A
// false result must be retried by the caller rather than treated as immediate
// evidence that profiling is broken.
func cpuProfileContains(t *testing.T, data []byte, function string) bool {
	t.Helper()
	return bytes.Contains(readCPUProfile(t, data), []byte(function))
}

// collectCPUProfile retries progressively longer runs because CPU profiling is
// statistical. In particular, a loaded Windows host can produce a valid
// profile without sampling the function under test during a short run. This
// follows the retry strategy used by the Go runtime's own pprof tests while
// keeping the common fast path at 500 ms.
//
// Do not replace this with an acknowledgement that the sampler observed the
// current OS thread. Such a sample may interrupt a native helper, and its frame
// walk need not contain the Go function that this test is trying to verify.
// Only the finished profile can establish that the target function was both
// sampled and symbolized.
func collectCPUProfile(t *testing.T, work func(time.Duration)) {
	t.Helper()
	if runtime.GOARCH == "wasm" || (runtime.GOOS == "windows" && runtime.GOARCH != "amd64") {
		// Go's wasm runtime and non-amd64 Windows targets have no OS CPU sampling
		// timer. Start/Stop still produce a valid profile with CPU sample-type
		// metadata, while statistical symbol assertions run on platforms with a
		// native sampler (including windows/amd64).
		var buf bytes.Buffer
		if err := pprof.StartCPUProfile(&buf); err != nil {
			t.Fatal(err)
		}
		work(time.Millisecond)
		pprof.StopCPUProfile()
		raw := readCPUProfile(t, buf.Bytes())
		if !bytes.Contains(raw, []byte("cpu")) || !bytes.Contains(raw, []byte("nanoseconds")) {
			t.Fatal("CPU profile is missing its sample-type metadata")
		}
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	duration := 500 * time.Millisecond
	for {
		var buf bytes.Buffer
		if err := pprof.StartCPUProfile(&buf); err != nil {
			t.Fatalf("StartCPUProfile failed: %v", err)
		}
		work(duration)
		pprof.StopCPUProfile()
		if cpuProfileContains(t, buf.Bytes(), "cpuProfileHotLoop") {
			return
		}

		duration *= 2
		if time.Until(deadline) < duration {
			t.Fatalf("CPU profile does not contain sampled function %q (last compressed profile=%d bytes)", "cpuProfileHotLoop", buf.Len())
		}
		t.Logf("CPU profile missed cpuProfileHotLoop; retrying with %s duration", duration)
	}
}

func TestStartStopCPUProfile(t *testing.T) {
	collectCPUProfile(t, func(duration time.Duration) {
		_ = cpuProfileWork(duration)
	})
}

func TestStartCPUProfileTwice(t *testing.T) {
	var buf bytes.Buffer
	err := pprof.StartCPUProfile(&buf)
	if err != nil {
		t.Fatalf("StartCPUProfile failed: %v", err)
	}
	defer pprof.StopCPUProfile()

	err = pprof.StartCPUProfile(&buf)
	if err == nil {
		t.Error("StartCPUProfile should fail when already profiling")
	}

	pprof.StopCPUProfile()

	var restarted bytes.Buffer
	if err := pprof.StartCPUProfile(&restarted); err != nil {
		t.Fatalf("StartCPUProfile after stop failed: %v", err)
	}
	_ = cpuProfileWork(300 * time.Millisecond)
	pprof.StopCPUProfile()
	// This test owns the profiler lifecycle contract: a second start must fail,
	// and a profile stopped afterward must be restartable. Requiring this short
	// restarted run to sample a particular function would duplicate the
	// statistical checks above and below, and has caused loaded Windows runners
	// to fail despite producing a complete profile.
	readCPUProfile(t, restarted.Bytes())
}

func TestCPUProfileGoroutine(t *testing.T) {
	collectCPUProfile(t, func(duration time.Duration) {
		done := make(chan uint64, 1)
		go func() {
			done <- cpuProfileWork(duration)
		}()
		if result := <-done; result == 0 {
			t.Fatal("CPU profile workload lost its nonzero state")
		}
	})
}

func TestWriteHeapProfile(t *testing.T) {
	var buf bytes.Buffer
	err := pprof.WriteHeapProfile(&buf)
	if err != nil {
		t.Fatalf("WriteHeapProfile failed: %v", err)
	}

	if buf.Len() == 0 {
		t.Error("Heap profile is empty")
	}
}

func TestLookup(t *testing.T) {
	profiles := []string{
		"goroutine",
		"heap",
		"allocs",
		"threadcreate",
		"block",
		"mutex",
	}

	for _, name := range profiles {
		p := pprof.Lookup(name)
		if p == nil {
			t.Errorf("Lookup(%q) returned nil", name)
		} else if p.Name() != name {
			t.Errorf("Profile.Name() = %q, want %q", p.Name(), name)
		}
	}

	nonExistent := pprof.Lookup("nonexistent")
	if nonExistent != nil {
		t.Error("Lookup for non-existent profile should return nil")
	}
}

func TestProfiles(t *testing.T) {
	profiles := pprof.Profiles()
	if len(profiles) == 0 {
		t.Fatal("Profiles() returned empty slice")
	}

	foundGoroutine := false
	for _, p := range profiles {
		if p.Name() == "goroutine" {
			foundGoroutine = true
			break
		}
	}
	if !foundGoroutine {
		t.Error("goroutine profile not found in Profiles()")
	}
}

func TestNewProfile(t *testing.T) {
	name := "test-profile"
	p := pprof.NewProfile(name)
	if p == nil {
		t.Fatal("NewProfile returned nil")
	}
	if p.Name() != name {
		t.Errorf("Profile.Name() = %q, want %q", p.Name(), name)
	}

	lookup := pprof.Lookup(name)
	if lookup != p {
		t.Error("Lookup did not return the newly created profile")
	}
}

func TestProfileCount(t *testing.T) {
	p := pprof.Lookup("goroutine")
	if p == nil {
		t.Fatal("goroutine profile not found")
	}

	count := p.Count()
	if count <= 0 {
		t.Errorf("Profile.Count() = %d, want > 0", count)
	}
}

func TestProfileWriteTo(t *testing.T) {
	p := pprof.Lookup("goroutine")
	if p == nil {
		t.Fatal("goroutine profile not found")
	}

	var buf bytes.Buffer
	err := p.WriteTo(&buf, 0)
	if err != nil {
		t.Fatalf("Profile.WriteTo failed: %v", err)
	}

	if buf.Len() == 0 {
		t.Error("Profile.WriteTo produced empty output")
	}
}

func TestLabels(t *testing.T) {
	labels := pprof.Labels("key1", "value1", "key2", "value2")
	_ = labels
}

func TestWithLabels(t *testing.T) {
	labels := pprof.Labels("testkey", "testvalue")
	ctx := pprof.WithLabels(context.Background(), labels)

	value, ok := pprof.Label(ctx, "testkey")
	if !ok {
		t.Error("Label not found in context")
	}
	if value != "testvalue" {
		t.Errorf("Label value = %q, want testvalue", value)
	}

	_, ok = pprof.Label(ctx, "nonexistent")
	if ok {
		t.Error("Label should not be found for non-existent key")
	}
}

func TestForLabels(t *testing.T) {
	labels := pprof.Labels("key1", "value1", "key2", "value2")
	ctx := pprof.WithLabels(context.Background(), labels)

	found := make(map[string]string)
	pprof.ForLabels(ctx, func(key, value string) bool {
		found[key] = value
		return true
	})

	if len(found) != 2 {
		t.Errorf("ForLabels found %d labels, want 2", len(found))
	}
	if found["key1"] != "value1" {
		t.Errorf("found[key1] = %q, want value1", found["key1"])
	}
	if found["key2"] != "value2" {
		t.Errorf("found[key2] = %q, want value2", found["key2"])
	}
}

func TestSetGoroutineLabels(t *testing.T) {
	labels := pprof.Labels("goroutine-key", "goroutine-value")
	ctx := pprof.WithLabels(context.Background(), labels)

	pprof.SetGoroutineLabels(ctx)
}

func TestDo(t *testing.T) {
	labels := pprof.Labels("do-key", "do-value")

	executed := false
	pprof.Do(context.Background(), labels, func(ctx context.Context) {
		executed = true

		value, ok := pprof.Label(ctx, "do-key")
		if !ok {
			t.Error("Label not found in Do context")
		}
		if value != "do-value" {
			t.Errorf("Label value = %q, want do-value", value)
		}
	})

	if !executed {
		t.Error("Do function was not executed")
	}
}

func TestProfileRemove(t *testing.T) {
	name := "test-removable-profile"
	p := pprof.NewProfile(name)
	if p == nil {
		t.Fatal("NewProfile returned nil")
	}

	dummy := 0
	p.Add(&dummy, 0)

	count := p.Count()
	if count != 1 {
		t.Errorf("Profile.Count() = %d, want 1", count)
	}

	p.Remove(&dummy)

	count = p.Count()
	if count != 0 {
		t.Errorf("After Remove, Profile.Count() = %d, want 0", count)
	}
}

func TestProfileName(t *testing.T) {
	p := pprof.Lookup("goroutine")
	if p == nil {
		t.Fatal("goroutine profile not found")
	}

	name := p.Name()
	if name != "goroutine" {
		t.Errorf("Profile.Name() = %q, want goroutine", name)
	}
}

func TestLabelSet(t *testing.T) {
	var ls pprof.LabelSet
	_ = ls
}

//go:noinline
func memProfileRate0Target(n int) [][]byte {
	out := make([][]byte, 0, 256)
	for i := 0; i < n; i++ {
		b := make([]byte, 64)
		b[0] = byte(i)
		if len(out) < cap(out) {
			out = append(out, b)
		} else {
			out[i&255] = b
		}
	}
	return out
}

//go:noinline
func memProfileRate512KTarget(n int) [][]byte {
	out := make([][]byte, 0, 256)
	for i := 0; i < n; i++ {
		b := make([]byte, 64)
		b[0] = byte(i)
		if len(out) < cap(out) {
			out = append(out, b)
		} else {
			out[i&255] = b
		}
	}
	return out
}

//go:noinline
func memProfileRate1Target(n int) []*[64]byte {
	out := make([]*[64]byte, n)
	for i := 0; i < n; i++ {
		p := new([64]byte)
		p[0] = byte(i)
		out[i] = p
	}
	return out
}

//go:noinline
func memProfileRate32KTarget(n int) []*[64]byte {
	out := make([]*[64]byte, 0, 256)
	for i := 0; i < n; i++ {
		p := new([64]byte)
		p[0] = byte(i)
		if len(out) < cap(out) {
			out = append(out, p)
		} else {
			out[i&255] = p
		}
	}
	return out
}

//go:noinline
func memProfileSmallRateTarget(n int) []*[1024]byte {
	out := make([]*[1024]byte, 0, 64)
	for i := 0; i < n; i++ {
		p := new([1024]byte)
		p[0] = byte(i)
		if len(out) < cap(out) {
			out = append(out, p)
		} else {
			out[i&63] = p
		}
	}
	return out
}

func readMemProfileRecords(inuseZero bool) []runtime.MemProfileRecord {
	var recs []runtime.MemProfileRecord
	for {
		n, ok := runtime.MemProfile(recs, inuseZero)
		if ok {
			return recs[:n]
		}
		recs = make([]runtime.MemProfileRecord, n+32)
	}
}

func sumProfileCountsBySize(recs []runtime.MemProfileRecord, objSize int64) (allocObjs, freeObjs int64) {
	for _, r := range recs {
		if r.AllocObjects > 0 && r.AllocBytes/r.AllocObjects == objSize {
			allocObjs += r.AllocObjects
			freeObjs += r.FreeObjects
		}
	}
	return allocObjs, freeObjs
}

func checkLeafFrameForSymbol(t *testing.T, recs []runtime.MemProfileRecord, wantSubstr string) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	foundTarget := false
	for _, r := range recs {
		stk := r.Stack()
		if len(stk) == 0 {
			continue
		}
		frames := runtime.CallersFrames(stk)
		firstFrame, _ := frames.Next()
		for _, forbidden := range []string{
			"runtime.gcAllocObjectSlow",
			"runtime.gcMProfCharge",
			"runtime.gcMProfSample",
			"runtime.gcMProfBacktrace",
		} {
			if strings.Contains(firstFrame.Function, forbidden) {
				t.Fatalf("recorded leaf frame leaked internal profiler/allocator frame %q", firstFrame.Function)
			}
		}
		if strings.Contains(firstFrame.Function, wantSubstr) {
			foundTarget = true
			continue
		}
		// Allow one runtime allocator wrapper (e.g. runtime.makeslice/gcAlloc*)
		// immediately below the user leaf frame.
		if strings.HasPrefix(firstFrame.Function, "runtime.") {
			frames2 := runtime.CallersFrames(stk)
			for {
				fr, more := frames2.Next()
				if strings.HasPrefix(fr.Function, "runtime.") {
					if !more {
						break
					}
					continue
				}
				if strings.Contains(fr.Function, wantSubstr) {
					foundTarget = true
				}
				break
			}
		}
	}
	if !foundTarget {
		t.Fatalf("no MemProfileRecord has %q as its user leaf frame", wantSubstr)
	}
}

func TestMemProfileSamplingRates(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("wasm freestanding runtime does not support heap allocation profiling")
	}
	origRate := runtime.MemProfileRate
	origProcs := runtime.GOMAXPROCS(1)
	defer func() {
		runtime.MemProfileRate = origRate
		runtime.GOMAXPROCS(origProcs)
	}()

	// 1. MemProfileRate == 0 must add zero samples for memProfileRate0Target.
	// Flush a single allocation + GC after switching to rate=0 so stock Go's
	// per-P memProfRate transition finishes before recording the baseline.
	runtime.MemProfileRate = 0
	runtime.GC()
	var rate0Warmup any = make([]byte, 64)
	runtime.KeepAlive(rate0Warmup)
	runtime.GC()
	runtime.GC()
	alloc0Before, _ := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	keep0 := memProfileRate0Target(100000)
	runtime.GC()
	runtime.GC()
	alloc0After, _ := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	runtime.KeepAlive(keep0)
	if alloc0After != alloc0Before {
		t.Fatalf("MemProfileRate=0 recorded 64B samples: before=%d after=%d", alloc0Before, alloc0After)
	}
	var rate0Buf bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&rate0Buf, 1); err != nil {
		t.Fatalf("pprof.Lookup(heap).WriteTo at rate=0 failed: %v", err)
	}
	if strings.Contains(rate0Buf.String(), "memProfileRate0Target") {
		t.Fatalf("MemProfileRate=0 heap profile unexpectedly contains memProfileRate0Target")
	}

	// 2. MemProfileRate == 512 KiB must capture Poisson samples (~128 for 64 MiB)
	// and symbolize the user leaf frame in the heap profile on Unix targets.
	runtime.MemProfileRate = 512 * 1024
	runtime.GC()
	allocBefore, _ := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	keep512 := memProfileRate512KTarget(1024 * 1024) // 64 MiB of 64B objects
	runtime.GC()
	recs512 := readMemProfileRecords(true)
	allocAfter, _ := sumProfileCountsBySize(recs512, 64)
	samples64 := allocAfter - allocBefore
	if samples64 < 40 || samples64 > 280 {
		t.Fatalf("MemProfileRate=512KiB 64B sample count = %d, want in [40, 280] (expected ~128)", samples64)
	}
	checkLeafFrameForSymbol(t, recs512, "memProfileRate512KTarget")
	var heapBuf bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&heapBuf, 1); err != nil {
		t.Fatalf("pprof.Lookup(heap).WriteTo failed: %v", err)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if !strings.Contains(heapBuf.String(), "memProfileRate512KTarget") {
			t.Fatalf("heap profile missing symbolized frame memProfileRate512KTarget")
		}
	}
	runtime.KeepAlive(keep512)

	// 3. MemProfileRate == 32 KiB (lump TLAB charge = 8 KiB, comparable to rate)
	// verifies overshoot carry-forward keeps sampling density unbiased (~512 for 16 MiB).
	runtime.MemProfileRate = 32 * 1024
	runtime.GC()
	alloc32Before, _ := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	keep32 := memProfileRate32KTarget(256 * 1024) // 16 MiB of 64B objects
	runtime.GC()
	recs32 := readMemProfileRecords(true)
	alloc32After, _ := sumProfileCountsBySize(recs32, 64)
	if got := alloc32After - alloc32Before; got < 340 || got > 720 {
		t.Fatalf("MemProfileRate=32KiB 64B sample count = %d, want in [340, 720] (expected ~512)", got)
	}
	checkLeafFrameForSymbol(t, recs32, "memProfileRate32KTarget")
	runtime.KeepAlive(keep32)

	// 4. Small rate <= elemSize (rate=512, 1 KiB objects): direct per-alloc
	// mode must keep sampling density accurate (~4096*(1-e^-2) ~= 3542 for 4 MiB)
	// without shrinking TLABs to a single element.
	runtime.MemProfileRate = 512
	runtime.GC()
	allocSmallBefore, _ := sumProfileCountsBySize(readMemProfileRecords(true), 1024)
	keepSmall := memProfileSmallRateTarget(4096) // 4 MiB of 1 KiB objects
	runtime.GC()
	allocSmallAfter, _ := sumProfileCountsBySize(readMemProfileRecords(true), 1024)
	if got := allocSmallAfter - allocSmallBefore; got < 2600 || got > 4096 {
		t.Fatalf("MemProfileRate=512 1KiB sample count = %d, want in [2600, 4096] (expected ~3542)", got)
	}
	runtime.KeepAlive(keepSmall)

	// 5. MemProfileRate == 1 must track exact allocations/frees, record exact
	// leaf frames, and snapshot via pprof.Lookup("heap").WriteTo without livelock.
	runtime.MemProfileRate = 0
	runtime.GC()
	_, freeBefore := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	func() {
		runtime.MemProfileRate = 1
		objs := memProfileRate1Target(256)
		checkLeafFrameForSymbol(t, readMemProfileRecords(true), "memProfileRate1Target")
		var rate1Buf bytes.Buffer
		if err := pprof.Lookup("heap").WriteTo(&rate1Buf, 1); err != nil {
			runtime.MemProfileRate = 0
			t.Fatalf("heap profile write at MemProfileRate=1 failed: %v", err)
		}
		runtime.MemProfileRate = 0
		runtime.KeepAlive(objs)
	}()
	runtime.GC()
	runtime.GC()
	_, freeAfter := sumProfileCountsBySize(readMemProfileRecords(true), 64)
	if got := freeAfter - freeBefore; got < 256 {
		t.Fatalf("MemProfileRate=1 freed 64B objects = %d, want >= 256", got)
	}
}
