//go:build !llgo_bdwgc && !baremetal && !nogc

package gotest

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

type gcRootProbeObj struct {
	id      int
	payload [64]byte
}

type gcRootMixedStruct struct {
	fakeHead uintptr
	realA    *gcRootProbeObj
	midPad   [8]uint64
	realB    *gcRootProbeObj
	tailPad  [8]uint64
}

type gcRootNestedElem struct {
	fake uintptr
	real *gcRootProbeObj
	tail uintptr
}

var (
	gcRootPreciseMixed  gcRootMixedStruct
	gcRootPreciseNested [2]gcRootNestedElem
)

// TestGlobalGCRootsPrecisePtrMask verifies that package global root scanning
// uses exact ptrData and ptrMask bitmaps: non-pointer uintptr/uint64 fields
// (leading, interior, trailing beyond ptrData, and inside struct arrays) never
// retain heap objects, while real pointer fields stay strongly rooted across GC.
func TestGlobalGCRootsPrecisePtrMask(t *testing.T) {
	t.Cleanup(func() {
		gcRootPreciseMixed = gcRootMixedStruct{}
		gcRootPreciseNested = [2]gcRootNestedElem{}
	})

	var deadCleaned, liveCleaned atomic.Int32
	var deadWeak, liveWeak [4]weak.Pointer[gcRootProbeObj]

	created := make(chan struct{})
	go func() {
		defer close(created)
		dead := [4]*gcRootProbeObj{{id: 101}, {id: 102}, {id: 103}, {id: 104}}
		live := [4]*gcRootProbeObj{{id: 201}, {id: 202}, {id: 203}, {id: 204}}
		for i, obj := range dead {
			deadWeak[i] = weak.Make(obj)
			runtime.AddCleanup(obj, func(struct{}) { deadCleaned.Add(1) }, struct{}{})
		}
		for i, obj := range live {
			liveWeak[i] = weak.Make(obj)
			runtime.AddCleanup(obj, func(struct{}) { liveCleaned.Add(1) }, struct{}{})
		}

		gcRootPreciseMixed.fakeHead = uintptr(unsafe.Pointer(dead[0]))
		gcRootPreciseMixed.realA = live[0]
		gcRootPreciseMixed.midPad[3] = uint64(uintptr(unsafe.Pointer(dead[1])))
		gcRootPreciseMixed.realB = live[1]
		gcRootPreciseMixed.tailPad[2] = uint64(uintptr(unsafe.Pointer(dead[2])))

		gcRootPreciseNested[0].real = live[2]
		gcRootPreciseNested[1].fake = uintptr(unsafe.Pointer(dead[3]))
		gcRootPreciseNested[1].real = live[3]
		gcRootPreciseNested[1].tail = uintptr(unsafe.Pointer(dead[2]))
	}()
	<-created

	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		runtime.GC()
		if deadWeak[0].Value() == nil && deadWeak[1].Value() == nil &&
			deadWeak[2].Value() == nil && deadWeak[3].Value() == nil &&
			deadCleaned.Load() == 4 {
			break
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	for i := range deadWeak {
		if v := deadWeak[i].Value(); v != nil {
			t.Fatalf("dead object %d (id=%d) falsely retained by non-pointer global field", i, v.id)
		}
	}
	if got := deadCleaned.Load(); got != 4 {
		t.Fatalf("dead cleanups fired = %d, want 4", got)
	}

	for range 3 {
		runtime.GC()
	}
	wantLive := [4]*gcRootProbeObj{
		gcRootPreciseMixed.realA,
		gcRootPreciseMixed.realB,
		gcRootPreciseNested[0].real,
		gcRootPreciseNested[1].real,
	}
	for i, got := range wantLive {
		if got == nil || got.id != 201+i || liveWeak[i].Value() != got {
			t.Fatalf("live global pointer %d corrupted: got=%v weak=%v", i, got, liveWeak[i].Value())
		}
	}
	if got := liveCleaned.Load(); got != 0 {
		t.Fatalf("live objects erroneously cleaned: %d", got)
	}
	// Observe non-pointer fields after GC so the compiler cannot DSE the stores.
	if gcRootPreciseMixed.fakeHead == 0 || gcRootPreciseMixed.midPad[3] == 0 ||
		gcRootPreciseMixed.tailPad[2] == 0 || gcRootPreciseNested[1].fake == 0 ||
		gcRootPreciseNested[1].tail == 0 {
		t.Fatal("non-pointer global fields unexpectedly zero")
	}
}
