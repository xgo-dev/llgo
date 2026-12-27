//go:build llgo && !freestanding

package runtime

import (
	"internal/godebugs"
	"unsafe"
)

// Pure-Go cross-package hooks for internal/coverage/cfile and runtime/metrics
// (Go 1.24+).

// rtCovCounterBlob mirrors internal/coverage/rtcov.CovCounterBlob.
type rtCovCounterBlob struct {
	counters *uint32
	length   uint64
}

//go:linkname coverageGetCovCounterList internal/coverage/cfile.getCovCounterList
func coverageGetCovCounterList() []rtCovCounterBlob {
	return nil
}

// --- runtime/metrics.runtime_readMetrics ---

const (
	rtMetricKindBad              int = 0
	rtMetricKindUint64           int = 1
	rtMetricKindFloat64          int = 2
	rtMetricKindFloat64Histogram int = 3
)

// rtMetricValue mirrors runtime/metrics.Value.
type rtMetricValue struct {
	kind    int
	scalar  uint64
	pointer unsafe.Pointer
}

// rtMetricSample mirrors runtime/metrics.Sample.
type rtMetricSample struct {
	name  string
	value rtMetricValue
}

// rtMetricFloat64Histogram mirrors runtime/metrics.Float64Histogram.
type rtMetricFloat64Histogram struct {
	counts  []uint64
	buckets []float64
}

var rtMetricZeroBuckets = []float64{0, rtFloat64PosInf()}

func rtFloat64PosInf() float64 {
	bits := uint64(0x7FF0000000000000)
	return *(*float64)(unsafe.Pointer(&bits))
}

func rtMetricSetUint64(v *rtMetricValue, x uint64) {
	v.kind = rtMetricKindUint64
	v.scalar = x
	v.pointer = nil
}

func rtMetricSetFloat64(v *rtMetricValue, f float64) {
	v.kind = rtMetricKindFloat64
	v.scalar = *(*uint64)(unsafe.Pointer(&f))
	v.pointer = nil
}

func rtMetricSetZeroHistogram(v *rtMetricValue) {
	var hist *rtMetricFloat64Histogram
	if v.kind == rtMetricKindFloat64Histogram && v.pointer != nil {
		hist = (*rtMetricFloat64Histogram)(v.pointer)
	} else {
		v.kind = rtMetricKindFloat64Histogram
		hist = new(rtMetricFloat64Histogram)
		v.pointer = unsafe.Pointer(hist)
	}
	v.scalar = 0
	hist.buckets = rtMetricZeroBuckets
	if len(hist.counts) != len(rtMetricZeroBuckets)-1 {
		hist.counts = make([]uint64, len(rtMetricZeroBuckets)-1)
	} else {
		for i := range hist.counts {
			hist.counts[i] = 0
		}
	}
}

func rtMetricIsValidGodebug(name string) bool {
	const prefix = "/godebug/non-default-behavior/"
	const suffix = ":events"
	if len(name) <= len(prefix)+len(suffix) {
		return false
	}
	if name[:len(prefix)] != prefix || name[len(name)-len(suffix):] != suffix {
		return false
	}
	setting := name[len(prefix) : len(name)-len(suffix)]
	info := godebugs.Lookup(setting)
	return info != nil && !info.Opaque
}

type rtGodebugMetric struct {
	name string
	read func() uint64
}

var (
	rtGodebugMetricsLock rtMutex
	rtGodebugMetrics     []rtGodebugMetric
)

//go:linkname godebugRegisterMetric internal/godebug.registerMetric
func godebugRegisterMetric(name string, read func() uint64) {
	if name == "" || read == nil {
		return
	}
	rtGodebugMetricsLock.lock()
	for i := range rtGodebugMetrics {
		if rtGodebugMetrics[i].name == name {
			rtGodebugMetrics[i].read = read
			rtGodebugMetricsLock.unlock()
			return
		}
	}
	rtGodebugMetrics = append(rtGodebugMetrics, rtGodebugMetric{name: name, read: read})
	rtGodebugMetricsLock.unlock()
}

func rtReadGodebugMetric(name string) (uint64, bool) {
	rtGodebugMetricsLock.lock()
	var fn func() uint64
	for i := range rtGodebugMetrics {
		if rtGodebugMetrics[i].name == name {
			fn = rtGodebugMetrics[i].read
			break
		}
	}
	rtGodebugMetricsLock.unlock()
	if fn != nil {
		return fn(), true
	}
	if rtMetricIsValidGodebug(name) {
		return 0, true
	}
	return 0, false
}

func rtEnsureMemSnapshot(snap *rtMemSnapshot, loaded *bool) {
	if !*loaded {
		*snap = rtCollectMemSnapshot()
		*loaded = true
	}
}

//go:linkname metricsRead runtime/metrics.runtime_readMetrics
func metricsRead(samplesp unsafe.Pointer, length, capacity int) {
	_ = capacity
	if samplesp == nil || length <= 0 {
		return
	}
	samples := unsafe.Slice((*rtMetricSample)(samplesp), length)

	var snap rtMemSnapshot
	memLoaded := false

	for i := range samples {
		s := &samples[i]
		switch s.name {
		case "/sched/gomaxprocs:threads":
			rtMetricSetUint64(&s.value, uint64(GOMAXPROCS(0)))
		case "/sched/goroutines:goroutines":
			rtMetricSetUint64(&s.value, uint64(NumGoroutine()))
		case "/sched/goroutines/running:goroutines":
			rtMetricSetUint64(&s.value, 1)
		case "/sched/goroutines/runnable:goroutines":
			rtMetricSetUint64(&s.value, uint64(rtAtomicLoad32(&rtSched.globLen)))
		case "/sched/goroutines/waiting:goroutines":
			n := NumGoroutine()
			if n > 1 {
				rtMetricSetUint64(&s.value, uint64(n-1))
			} else {
				rtMetricSetUint64(&s.value, 0)
			}
		case "/sched/goroutines/not-in-go:goroutines":
			rtMetricSetUint64(&s.value, 0)
		case "/sched/goroutines-created:goroutines":
			rtMetricSetUint64(&s.value, rtTotalGoroutinesCreated())
		case "/sched/threads/total:threads":
			rtMetricSetUint64(&s.value, uint64(rtAtomicLoad32(&rtActiveWorkers))+1)

		case "/gc/gogc:percent":
			pct := gcEffectivePercent()
			if pct < 0 {
				rtMetricSetUint64(&s.value, ^uint64(0))
			} else {
				rtMetricSetUint64(&s.value, uint64(pct))
			}
		case "/gc/gomemlimit:bytes":
			rtMetricSetUint64(&s.value, rtGetMemoryLimit())
		case "/gc/cycles/total:gc-cycles":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, uint64(snap.numGC))
		case "/gc/cycles/forced:gc-cycles":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, uint64(snap.numForcedGC))
		case "/gc/cycles/automatic:gc-cycles":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			auto := uint64(0)
			if snap.numGC >= snap.numForcedGC {
				auto = uint64(snap.numGC - snap.numForcedGC)
			}
			rtMetricSetUint64(&s.value, auto)
		case "/gc/heap/allocs:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.totalAlloc)
		case "/gc/heap/allocs:objects":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.mallocs)
		case "/gc/heap/frees:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			freed := uint64(0)
			if snap.totalAlloc >= snap.live {
				freed = snap.totalAlloc - snap.live
			}
			rtMetricSetUint64(&s.value, freed)
		case "/gc/heap/frees:objects":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.frees)
		case "/gc/heap/live:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.live)
		case "/gc/heap/goal:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.nextGC)
		case "/gc/heap/objects:objects":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.heapObjects)
		case "/gc/stack/starting-size:bytes":
			rtMetricSetUint64(&s.value, 2048)

		case "/memory/classes/heap/objects:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.live)
		case "/memory/classes/heap/free:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.heapIdle)
		case "/memory/classes/heap/released:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.heapReleased)
		case "/memory/classes/total:bytes":
			rtEnsureMemSnapshot(&snap, &memLoaded)
			rtMetricSetUint64(&s.value, snap.sys)

		case "/gc/limiter/last-enabled:gc-cycle":
			rtMetricSetUint64(&s.value, gcLimiterLastEnabledCycle())

		case "/cgo/go-to-c-calls:calls",
			"/gc/cleanups/executed:cleanups",
			"/gc/cleanups/queued:cleanups",
			"/gc/finalizers/executed:finalizers",
			"/gc/finalizers/queued:finalizers",
			"/gc/heap/tiny/allocs:objects",
			"/gc/scan/globals:bytes",
			"/gc/scan/heap:bytes",
			"/gc/scan/stack:bytes",
			"/gc/scan/total:bytes",
			"/memory/classes/heap/stacks:bytes",
			"/memory/classes/heap/unused:bytes",
			"/memory/classes/metadata/mcache/free:bytes",
			"/memory/classes/metadata/mcache/inuse:bytes",
			"/memory/classes/metadata/mspan/free:bytes",
			"/memory/classes/metadata/mspan/inuse:bytes",
			"/memory/classes/metadata/other:bytes",
			"/memory/classes/os-stacks:bytes",
			"/memory/classes/other:bytes",
			"/memory/classes/profiling/buckets:bytes":
			rtMetricSetUint64(&s.value, 0)

		case "/cpu/classes/gc/mark/assist:cpu-seconds",
			"/cpu/classes/gc/mark/dedicated:cpu-seconds",
			"/cpu/classes/gc/mark/idle:cpu-seconds",
			"/cpu/classes/gc/pause:cpu-seconds",
			"/cpu/classes/gc/total:cpu-seconds",
			"/cpu/classes/idle:cpu-seconds",
			"/cpu/classes/scavenge/assist:cpu-seconds",
			"/cpu/classes/scavenge/background:cpu-seconds",
			"/cpu/classes/scavenge/total:cpu-seconds",
			"/cpu/classes/total:cpu-seconds",
			"/cpu/classes/user:cpu-seconds",
			"/sync/mutex/wait/total:seconds":
			rtMetricSetFloat64(&s.value, 0)

		case "/gc/heap/allocs-by-size:bytes",
			"/gc/heap/frees-by-size:bytes",
			"/gc/pauses:seconds",
			"/sched/latencies:seconds",
			"/sched/pauses/stopping/gc:seconds",
			"/sched/pauses/stopping/other:seconds",
			"/sched/pauses/total/gc:seconds",
			"/sched/pauses/total/other:seconds":
			rtMetricSetZeroHistogram(&s.value)

		default:
			if v, ok := rtReadGodebugMetric(s.name); ok {
				rtMetricSetUint64(&s.value, v)
			} else {
				s.value.kind = rtMetricKindBad
				s.value.scalar = 0
				s.value.pointer = nil
			}
		}
	}
}
