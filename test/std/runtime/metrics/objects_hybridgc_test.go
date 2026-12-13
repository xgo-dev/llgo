//go:build llgo && (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

package metrics_test

import (
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"testing"
)

func TestHybridGCObjectMetrics(t *testing.T) {
	oldPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldPercent)
	oldLimit := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(oldLimit)
	runtime.GC()

	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:objects"},
		{Name: "/gc/heap/frees:objects"},
		{Name: "/gc/heap/objects:objects"},
	}
	metrics.Read(samples)
	before := samples[2].Value.Uint64()

	const count = 4096
	objects := make([]*[128]byte, count)
	for i := range objects {
		objects[i] = new([128]byte)
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	metrics.Read(samples)
	runtime.KeepAlive(objects)

	if want := stats.Mallocs - stats.Frees; stats.HeapObjects != want {
		t.Fatalf("MemStats.HeapObjects = %d, want Mallocs - Frees = %d", stats.HeapObjects, want)
	}
	allocs, frees, live := samples[0].Value.Uint64(), samples[1].Value.Uint64(), samples[2].Value.Uint64()
	if want := allocs - frees; live != want {
		t.Fatalf("/gc/heap/objects:objects = %d, want allocs - frees = %d", live, want)
	}
	if live < before+count {
		t.Fatalf("heap objects before = %d, after = %d, want growth of at least %d", before, live, count)
	}
}
