package runtime_test

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

func TestMemStatsLastGC(t *testing.T) {
	before := time.Now().UnixNano()
	runtime.GC()
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	if ms1.NumGC == 0 {
		t.Fatalf("expected NumGC > 0 after runtime.GC(), got 0")
	}
	if ms1.LastGC == 0 {
		t.Fatalf("expected MemStats.LastGC > 0 after runtime.GC(), got 0")
	}
	after1 := time.Now().UnixNano()
	// Allow generous wall-clock skew tolerance while validating Unix epoch ns scale.
	const slack = int64(time.Minute)
	if int64(ms1.LastGC) < before-slack || int64(ms1.LastGC) > after1+slack {
		t.Fatalf("MemStats.LastGC = %d out of expected wall-clock window [%d, %d]", ms1.LastGC, before-slack, after1+slack)
	}

	// Wait for at least one wall-clock tick past ms1.LastGC (Windows
	// GetSystemTimeAsFileTime ticks every ~15.625ms, so a fixed 2ms sleep
	// can observe the same wall-clock timestamp).
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		time.Sleep(2 * time.Millisecond)
		if time.Now().UnixNano() > int64(ms1.LastGC) || time.Now().After(deadline) {
			break
		}
	}
	runtime.GC()
	var ms2 runtime.MemStats
	runtime.ReadMemStats(&ms2)
	if ms2.NumGC <= ms1.NumGC {
		t.Fatalf("expected NumGC to advance: ms1=%d ms2=%d", ms1.NumGC, ms2.NumGC)
	}
	if ms2.LastGC < ms1.LastGC {
		t.Fatalf("expected MemStats.LastGC to be monotonic: ms1=%d ms2=%d", ms1.LastGC, ms2.LastGC)
	}
	if ms2.LastGC == ms1.LastGC {
		t.Fatalf("expected MemStats.LastGC to advance after sleep + runtime.GC(): both %d", ms2.LastGC)
	}

	var gs debug.GCStats
	debug.ReadGCStats(&gs)
	if gs.LastGC.IsZero() {
		t.Fatalf("expected debug.GCStats.LastGC to be non-zero after runtime.GC()")
	}
	if uint64(gs.LastGC.UnixNano()) < ms1.LastGC {
		t.Fatalf("expected debug.GCStats.LastGC (%d) >= ms1.LastGC (%d)", gs.LastGC.UnixNano(), ms1.LastGC)
	}
}
