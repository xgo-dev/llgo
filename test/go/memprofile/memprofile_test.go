package memprofile

import (
	"bytes"
	"fmt"
	"math"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"
)

var tinySink []*int32

func TestRuntimeMemProfileReportsTinyAllocations(t *testing.T) {
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = oldRate
	}()

	const n = 4096
	tinySink = make([]*int32, 0, n)
	for i := 0; i < n; i++ {
		p := new(int32)
		*p = int32(i)
		tinySink = append(tinySink, p)
	}
	runtime.GC()
	runtime.GC()

	records := readMemProfile(t)
	wantBytes := int64(n * 4)
	for _, r := range records {
		inUseObjects := r.InUseObjects()
		inUseBytes := r.InUseBytes()
		if inUseObjects <= 0 || inUseBytes <= 0 {
			continue
		}
		if got := len(r.Stack()); got > len(r.Stack0) {
			t.Fatalf("MemProfileRecord.Stack length = %d, want <= %d", got, len(r.Stack0))
		}
		if inUseBytes/inUseObjects == 16 && inUseBytes >= wantBytes {
			return
		}
	}
	t.Fatalf("MemProfile did not report tiny allocations totaling at least %d bytes: %#v", wantBytes, records)
}

func TestRuntimePprofHeapProfileReportsTinyAllocations(t *testing.T) {
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = oldRate
	}()

	const n = 4096
	allocateTinyObjects(n)
	runtime.GC()
	runtime.GC()

	var buf bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&buf, 1); err != nil {
		t.Fatalf("heap profile WriteTo failed: %v", err)
	}

	var inUseObjects, inUseBytes, allocObjects, allocBytes, rate int64
	if _, err := fmt.Fscanf(bytes.NewReader(buf.Bytes()), "heap profile: %d: %d [%d: %d] @ heap/%d",
		&inUseObjects, &inUseBytes, &allocObjects, &allocBytes, &rate); err != nil {
		t.Fatalf("failed to parse heap profile header: %v\n%s", err, buf.String())
	}
	wantBytes := int64(n * 4)
	if inUseObjects <= 0 || allocObjects <= 0 || inUseBytes < wantBytes || allocBytes < wantBytes {
		t.Fatalf("heap profile totals = %d: %d [%d: %d], want live allocation bytes >= %d\n%s",
			inUseObjects, inUseBytes, allocObjects, allocBytes, wantBytes, buf.String())
	}
}

func readMemProfile(t *testing.T) []runtime.MemProfileRecord {
	t.Helper()
	var records []runtime.MemProfileRecord
	for {
		n, ok := runtime.MemProfile(records, false)
		if ok {
			return records[:n]
		}
		records = make([]runtime.MemProfileRecord, n+10)
	}
}

func allocateTinyObjects(n int) {
	tinySink = make([]*int32, 0, n)
	for i := 0; i < n; i++ {
		p := new(int32)
		*p = int32(i)
		tinySink = append(tinySink, p)
	}
}

type finResurrectBox struct {
	id  int
	pad [40]byte
}

var (
	resurrectMu    sync.Mutex
	resurrectBoxes []*finResurrectBox
)

//go:noinline
func allocResurrectedBox(id int) {
	b := &finResurrectBox{id: id}
	runtime.SetFinalizer(b, func(p *finResurrectBox) {
		resurrectMu.Lock()
		resurrectBoxes = append(resurrectBoxes, p)
		resurrectMu.Unlock()
	})
}

func TestRuntimeMemProfileFinalizerResurrection(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && !(runtime.GOOS == "windows" && runtime.GOARCH == "amd64") {
		t.Skip("symbolized MemProfile stack frames require darwin, linux, or windows/amd64")
	}
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = oldRate
		resurrectMu.Lock()
		resurrectBoxes = nil
		resurrectMu.Unlock()
	}()

	const n = 256
	resurrectMu.Lock()
	resurrectBoxes = make([]*finResurrectBox, 0, n)
	resurrectMu.Unlock()
	for i := 0; i < n; i++ {
		allocResurrectedBox(i)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		resurrectMu.Lock()
		got := len(resurrectBoxes)
		resurrectMu.Unlock()
		if got >= n {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	resurrectMu.Lock()
	gotResurrected := len(resurrectBoxes)
	resurrectMu.Unlock()
	if gotResurrected < n {
		t.Fatalf("resurrected finalizer count = %d, want %d", gotResurrected, n)
	}
	runtime.GC()
	runtime.GC()

	records := readMemProfile(t)
	var liveObjs, liveBytes int64
	for _, r := range records {
		if r.InUseObjects() <= 0 {
			continue
		}
		frames := runtime.CallersFrames(r.Stack())
		for {
			fr, more := frames.Next()
			if strings.Contains(fr.Function, "allocResurrectedBox") {
				liveObjs += r.InUseObjects()
				liveBytes += r.InUseBytes()
				break
			}
			if !more {
				break
			}
		}
	}
	if liveObjs < n {
		t.Fatalf("finalizer-resurrected live objects in MemProfile = %d (bytes=%d), want >= %d", liveObjs, liveBytes, n)
	}
	resurrectMu.Lock()
	runtime.KeepAlive(resurrectBoxes)
	resurrectMu.Unlock()
}

var (
	sampleSink17k *[17 * 1024]byte
	sampleSink18k *[18 * 1024]byte
	sampleSink256 *[256]byte
	sampleSink33k *[33 * 1024]byte
)

//go:noinline
func allocSampled17k() {
	sampleSink17k = new([17 * 1024]byte)
}

//go:noinline
func allocSampled18k() {
	sampleSink18k = new([18 * 1024]byte)
}

//go:noinline
func allocSampled256() {
	sampleSink256 = new([256]byte)
}

//go:noinline
func allocSampledSizes(n int) {
	for i := 0; i < n; i++ {
		allocSampled17k()
		allocSampled18k()
		allocSampled256()
		runtime.Gosched()
	}
}

func scaleSample(count, size, rate int64) (int64, int64) {
	if count == 0 || size == 0 || rate <= 1 {
		return count, size
	}
	avg := float64(size) / float64(count)
	s := 1 / (1 - math.Exp(-avg/float64(rate)))
	return int64(float64(count) * s), int64(float64(size) * s)
}

func TestRuntimeMemProfileNonPowerOfTwoSizes(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && !(runtime.GOOS == "windows" && runtime.GOARCH == "amd64") {
		t.Skip("symbolized MemProfile stack frames require darwin, linux, or windows/amd64")
	}
	oldRate := runtime.MemProfileRate
	defer func() {
		runtime.MemProfileRate = oldRate
		sampleSink17k = nil
		sampleSink18k = nil
		sampleSink256 = nil
		sampleSink33k = nil
	}()

	// 1. Large non-16KiB-aligned allocation (33 KiB) at MemProfileRate=1 must
	// not inflate profile size to the 48 KiB OS page span.
	runtime.MemProfileRate = 1
	sampleSink33k = new([33 * 1024]byte)
	sampleSink33k[0] = 1
	runtime.GC()
	runtime.GC()
	found33k := false
	for _, r := range readMemProfile(t) {
		if r.InUseObjects() <= 0 {
			continue
		}
		sz := r.InUseBytes() / r.InUseObjects()
		if sz >= 33*1024 && sz <= 40*1024 {
			frames := runtime.CallersFrames(r.Stack())
			for {
				fr, more := frames.Next()
				if strings.Contains(fr.Function, "TestRuntimeMemProfileNonPowerOfTwoSizes") {
					found33k = true
					break
				}
				if !more {
					break
				}
			}
		}
	}
	if !found33k {
		t.Fatalf("MemProfile did not report 33 KiB allocation with tight size in [33KiB, 40KiB]")
	}

	// 2. Poisson sampling at MemProfileRate=16 KiB over interleaved 17 KiB,
	// 18 KiB, and 256 B allocations must unsample accurately without coarse
	// size-class inflation or log2 quantization bias. Key buckets by distinct
	// helper function names rather than relying on consecutive source lines.
	sites := []struct {
		fn   string
		size int64
	}{
		{"allocSampled17k", 17 * 1024},
		{"allocSampled18k", 18 * 1024},
		{"allocSampled256", 256},
	}
	type stat struct{ obj, bytes int64 }
	readSampledSites := func() map[string]stat {
		runtime.GC()
		runtime.GC()
		var recs []runtime.MemProfileRecord
		for {
			n, ok := runtime.MemProfile(recs, true)
			if ok {
				recs = recs[:n]
				break
			}
			recs = make([]runtime.MemProfileRecord, n+32)
		}
		out := map[string]stat{}
		for _, r := range recs {
			frames := runtime.CallersFrames(r.Stack())
			matched := false
			for !matched {
				fr, more := frames.Next()
				for _, site := range sites {
					if strings.Contains(fr.Function, site.fn) {
						s := out[site.fn]
						s.obj += r.AllocObjects
						s.bytes += r.AllocBytes
						out[site.fn] = s
						matched = true
						break
					}
				}
				if !more {
					break
				}
			}
		}
		return out
	}
	const iters = 30000
	runtime.MemProfileRate = 16 * 1024
	before := readSampledSites()
	allocSampledSizes(iters)
	after := readSampledSites()
	if len(after) != len(sites) {
		t.Fatalf("expected %d sampled allocation sites, got %d: %#v", len(sites), len(after), after)
	}
	for _, site := range sites {
		a := after[site.fn]
		b := before[site.fn]
		uObj, uBytes := scaleSample(a.obj-b.obj, a.bytes-b.bytes, int64(runtime.MemProfileRate))
		loObj, hiObj := int64(iters*80/100), int64(iters*120/100)
		loBytes, hiBytes := int64(iters)*site.size*80/100, int64(iters)*site.size*120/100
		if uObj < loObj || uObj > hiObj {
			t.Fatalf("%s (size=%d) unsampled objects=%d outside [%d, %d]", site.fn, site.size, uObj, loObj, hiObj)
		}
		if uBytes < loBytes || uBytes > hiBytes {
			t.Fatalf("%s (size=%d) unsampled bytes=%d outside [%d, %d]", site.fn, site.size, uBytes, loBytes, hiBytes)
		}
	}
}
