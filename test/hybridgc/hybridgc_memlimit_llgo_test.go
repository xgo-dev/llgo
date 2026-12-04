//go:build llgo && (darwin || linux) && (amd64 || arm64) && hybridgc && go1.24

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package hybridgc_test

import (
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestHybridGCSetMemoryLimitWithGOGCOff(t *testing.T) {
	prevLimit := debug.SetMemoryLimit(-1)
	if prevLimit <= 0 {
		t.Fatalf("expected positive default memory limit, got %d", prevLimit)
	}
	prevGC := debug.SetGCPercent(-1)
	defer func() {
		debug.SetMemoryLimit(prevLimit)
		debug.SetGCPercent(prevGC)
	}()

	const limit = 24 << 20 // 24 MiB soft limit with GOGC=off
	if got := debug.SetMemoryLimit(limit); got != prevLimit {
		t.Fatalf("SetMemoryLimit returned %d, want %d", got, prevLimit)
	}
	if got := debug.SetMemoryLimit(-1); got != limit {
		t.Fatalf("SetMemoryLimit(-1) returned %d, want %d", got, limit)
	}

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	// Allocate 96 MiB of short-lived garbage with GOGC=-1; only GOMEMLIMIT can trigger GC.
	var sink []byte
	for i := 0; i < 3072; i++ {
		b := make([]byte, 32<<10)
		b[0] = byte(i)
		sink = b
	}
	runtime.KeepAlive(sink)

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.NumGC <= before.NumGC {
		t.Fatalf("expected GOMEMLIMIT to trigger automatic GC with GOGC=-1: before=%d after=%d",
			before.NumGC, after.NumGC)
	}

	// Verify resetting back to math.MaxInt64 works.
	if got := debug.SetMemoryLimit(math.MaxInt64); got != limit {
		t.Fatalf("SetMemoryLimit(MaxInt64) returned %d, want %d", got, limit)
	}
}

func TestHybridGCReadMemStatsIncludesUncollectedAllocations(t *testing.T) {
	oldPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldPercent)
	oldLimit := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(oldLimit)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	payload := make([][]byte, 512)
	for i := range payload {
		payload[i] = make([]byte, 128<<10)
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(payload)
	if after.NumGC != before.NumGC {
		t.Fatalf("GC count changed from %d to %d", before.NumGC, after.NumGC)
	}
	if after.HeapAlloc < before.HeapAlloc+(64<<20) {
		t.Fatalf("HeapAlloc before=%d after=%d; want at least 64 MiB growth", before.HeapAlloc, after.HeapAlloc)
	}
}

func TestHybridGCFreeOSMemoryAndSpanSplitReuse(t *testing.T) {
	oldPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldPercent)
	oldLimit := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(oldLimit)
	// Phase 1: allocate 48 MiB of 64 KiB (8-page) blocks, then release them.
	big := make([][]byte, 768)
	for i := range big {
		b := make([]byte, 64<<10)
		b[0] = byte(i)
		b[len(b)-1] = byte(i ^ 0x5a)
		big[i] = b
	}
	var beforeFree runtime.MemStats
	runtime.ReadMemStats(&beforeFree)
	runtime.KeepAlive(big)
	big = nil
	debug.FreeOSMemory()

	var afterBig runtime.MemStats
	runtime.ReadMemStats(&afterBig)
	sysAfterBig := afterBig.HeapSys
	if afterBig.HeapReleased <= beforeFree.HeapReleased {
		t.Fatalf("HeapReleased did not grow after FreeOSMemory: before=%d after=%d", beforeFree.HeapReleased, afterBig.HeapReleased)
	}

	// Phase 2: allocate 32 MiB of smaller 1-page / 2-page objects (8 KiB / 16 KiB).
	// Free-span splitting must reuse the freed 8-page spans rather than mapping
	// another 32 MiB of fresh virtual arenas.
	small := make([][]byte, 2048)
	for i := range small {
		sz := 8 << 10
		if i&1 == 1 {
			sz = 16 << 10
		}
		b := make([]byte, sz)
		b[0] = byte(i)
		b[sz-1] = byte(i ^ 0xa5)
		small[i] = b
	}
	for i, b := range small {
		if b[0] != byte(i) || b[len(b)-1] != byte(i^0xa5) {
			t.Fatalf("corrupted split-reused buffer at index %d", i)
		}
	}

	var afterSmall runtime.MemStats
	runtime.ReadMemStats(&afterSmall)
	if afterSmall.HeapSys > sysAfterBig+(16<<20) {
		t.Fatalf("expected split free spans to be reused without large HeapSys growth: before=%d MiB after=%d MiB",
			sysAfterBig>>20, afterSmall.HeapSys>>20)
	}

	small = nil
	debug.FreeOSMemory()
}

func TestHybridGCMemoryLimitEnvValidation(t *testing.T) {
	if os.Getenv("LLGO_HGC_MEMLIMIT_SUBPROC") == "1" {
		// Check that initialization installed the requested limit.
		want, err := strconv.ParseInt(os.Getenv("LLGO_HGC_EXPECTED_LIMIT"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := debug.SetMemoryLimit(-1); got != want {
			t.Fatalf("got memory limit %d, want %d", got, want)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	for _, tc := range []struct {
		value string
		want  int64
	}{
		{"", math.MaxInt64}, {"off", math.MaxInt64},
		{"64MiB", 64 << 20}, {"67108864", 64 << 20}, {"67108864B", 64 << 20}, {"65536KiB", 64 << 20},
		{"+64MiB", 64 << 20}, {"-0KiB", 0}, {"-0", 0}, {"+9223372036854775807B", math.MaxInt64},
	} {
		cmd := exec.Command(exe, "-test.run=^TestHybridGCMemoryLimitEnvValidation$")
		cmd.Env = append(os.Environ(), "LLGO_HGC_MEMLIMIT_SUBPROC=1", "GOMEMLIMIT="+tc.value, "LLGO_HGC_EXPECTED_LIMIT="+strconv.FormatInt(tc.want, 10))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("valid GOMEMLIMIT=%q failed: %v\n%s", tc.value, err, string(out))
		}
	}
	for _, invalid := range []string{"64MB", "64M", "64K", "-1", "-1KiB", "+KiB", "--0", "+9223372036854775808B", "abc", "1000000000000000000000000000"} {
		cmd := exec.Command(exe, "-test.run=^TestHybridGCMemoryLimitEnvValidation$")
		cmd.Env = append(os.Environ(), "LLGO_HGC_MEMLIMIT_SUBPROC=1", "GOMEMLIMIT="+invalid)
		out, err := cmd.CombinedOutput()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 2 {
			t.Fatalf("invalid GOMEMLIMIT=%q: got err=%v, want exit code 2\n%s", invalid, err, string(out))
		}
		if !strings.Contains(string(out), "malformed GOMEMLIMIT") {
			t.Fatalf("invalid GOMEMLIMIT=%q: missing diagnostic in stderr:\n%s", invalid, string(out))
		}
	}
}

func TestHybridGCConcurrentFreeOSMemoryAndSetMemoryLimit(t *testing.T) {
	prevGC := debug.SetGCPercent(10)
	prevLimit := debug.SetMemoryLimit(64 << 20)
	defer func() {
		debug.SetMemoryLimit(prevLimit)
		debug.SetGCPercent(prevGC)
	}()

	var wg sync.WaitGroup
	// 4 allocating goroutines trigger frequent background GCs + SIGURG preemptions.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ring := make([][]byte, 32)
			for i := 0; i < 4000; i++ {
				b := make([]byte, 8192+(i&3)*8192)
				b[0] = byte(i + id)
				ring[i&31] = b
			}
			runtime.KeepAlive(ring)
		}(w)
	}
	// 2 control goroutines hammer FreeOSMemory and SetMemoryLimit concurrently with STW.
	for c := 0; c < 2; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if (i+id)&1 == 0 {
					debug.FreeOSMemory()
				} else {
					debug.SetMemoryLimit(int64(16+(i%4)*16) << 20)
				}
			}
		}(c)
	}
	wg.Wait()
}
