//go:build llgo && !baremetal && !wasm && !nogc

package metrics_test

import (
	"runtime"
	"runtime/metrics"
	"testing"
)

func TestBDWGCObjectMetrics(t *testing.T) {
	// BDWGC reports allocation events without live/free object counts (both 0),
	// whereas LLGo's precise GC truthfully reports frees and live = allocs - frees.
	// In either mode, the live metric must never silently become a cumulative allocation count.
	runtime.GC()
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:objects"},
		{Name: "/gc/heap/frees:objects"},
		{Name: "/gc/heap/objects:objects"},
	}
	metrics.Read(samples)
	allocs := samples[0].Value.Uint64()
	frees := samples[1].Value.Uint64()
	live := samples[2].Value.Uint64()
	if allocs == 0 {
		t.Fatal("allocation metric reports no events")
	}
	if frees == 0 {
		if live != 0 {
			t.Fatalf("unavailable %s = %d, want 0", samples[2].Name, live)
		}
		return
	}
	if frees > allocs {
		t.Fatalf("%s = %d exceeds %s = %d", samples[1].Name, frees, samples[0].Name, allocs)
	}
	if live != allocs-frees {
		t.Fatalf("%s = %d, want allocs(%d) - frees(%d) = %d", samples[2].Name, live, allocs, frees, allocs-frees)
	}
}
