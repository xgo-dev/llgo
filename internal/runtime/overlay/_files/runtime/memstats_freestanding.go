//go:build llgo && freestanding

package runtime

import "unsafe"

// MemStats records statistics about the memory allocator.
type MemStats struct {
	Alloc         uint64
	TotalAlloc    uint64
	Sys           uint64
	Lookups       uint64
	Mallocs       uint64
	Frees         uint64
	HeapAlloc     uint64
	HeapSys       uint64
	HeapIdle      uint64
	HeapInuse     uint64
	HeapReleased  uint64
	HeapObjects   uint64
	StackInuse    uint64
	StackSys      uint64
	MSpanInuse    uint64
	MSpanSys      uint64
	MCacheInuse   uint64
	MCacheSys     uint64
	BuckHashSys   uint64
	GCSys         uint64
	OtherSys      uint64
	NextGC        uint64
	LastGC        uint64
	PauseTotalNs  uint64
	PauseNs       [256]uint64
	PauseEnd      [256]uint64
	NumGC         uint32
	NumForcedGC   uint32
	GCCPUFraction float64
	EnableGC      bool
	DebugGC       bool
	BySize        [61]struct {
		Size    uint32
		Mallocs uint64
		Frees   uint64
	}
}

func ReadMemStats(m *MemStats) {
	if m == nil {
		return
	}
	memclrNoHeapPointers(unsafe.Pointer(m), unsafe.Sizeof(*m))
	var live, totalAlloc, totalAllocs, cycles, forced, freed, osHeap, nextT, cframeOS uint64
	rtReadGCAllStats(&live, &totalAlloc, &totalAllocs, &cycles, &forced, &freed)
	lastGC := rtReadGCLastGC()
	rtReadGCExtraStats(&osHeap, nil, nil, &nextT)
	rtReadCFrameStats(nil, nil, nil, &cframeOS)
	if forced > cycles {
		forced = cycles
	}
	var heapObjs, heapIdle uint64
	if totalAllocs >= freed {
		heapObjs = totalAllocs - freed
	}
	if osHeap >= live {
		heapIdle = osHeap - live
	}
	m.Alloc = live
	m.TotalAlloc = totalAlloc
	m.HeapAlloc = live
	m.Mallocs = totalAllocs
	m.Frees = freed
	m.HeapObjects = heapObjs
	m.NumGC = uint32(cycles)
	m.NumForcedGC = uint32(forced)
	m.HeapSys = osHeap
	m.HeapInuse = live
	m.HeapIdle = heapIdle
	m.Sys = osHeap + cframeOS
	m.NextGC = nextT
	m.LastGC = lastGC
	m.EnableGC = true
}
