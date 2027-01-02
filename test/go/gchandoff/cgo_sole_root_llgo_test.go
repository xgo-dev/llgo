//go:build llgo && !wasm

package gchandoff_test

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"
	"weak"

	"github.com/xgo-dev/llgo/test/go/gchandoff"
)

const (
	cgoSoleMagic     uint64 = 0x43474f534f4c4531 // "CGOSOLE1"
	cgoSoleLeafMagic uint64 = 0x43474f4c45414632 // "CGOLEAF2"
)

type cgoSoleLeaf struct {
	seq   uint64
	magic uint64
	words [6]uint64
}

type cgoSolePayload struct {
	seq   uint64
	magic uint64
	tag   uint64
	leaf  *cgoSoleLeaf
	words [8]uint64
}

//llgo:cdecl
type foreignEntryCB func(seq uint64, ctid uint64) uint64

//llgo:cdecl
type nestedCB func(seq uint64) uint64

//llgo:cdecl
type retPtrCB func(seq uint64) *cgoSolePayload

//go:linkname cRunOnForeignThread C.gchandoff_run_on_foreign_thread
func cRunOnForeignThread(entry foreignEntryCB, seq uint64, outRes *uint64, outTID *uint64) int32

//go:linkname cReenterNested C.gchandoff_reenter_nested
func cReenterNested(cb nestedCB, seq uint64) uint64

//go:linkname cCallReturningPtr C.gchandoff_call_returning_ptr
func cCallReturningPtr(cb retPtrCB, seq uint64) *cgoSolePayload

//go:linkname cCallPanickingCB C.gchandoff_call_panicking_cb
func cCallPanickingCB(cb nestedCB, seq uint64) uint64

//go:noinline
func makeCGoSolePayload(seq uint64, freed *atomic.Bool) *cgoSolePayload {
	leaf := &cgoSoleLeaf{
		seq:   seq,
		magic: cgoSoleLeafMagic ^ seq,
	}
	for i := range leaf.words {
		leaf.words[i] = seq*23 + uint64(i)*11 + 0x50505
	}
	p := &cgoSolePayload{
		seq:   seq,
		magic: cgoSoleMagic ^ seq,
		tag:   seq*89 + 13,
		leaf:  leaf,
	}
	for i := range p.words {
		p.words[i] = seq*61 + uint64(i)*37 + 0x60606
	}
	if freed != nil {
		runtime.AddCleanup(p, func(flag *atomic.Bool) {
			flag.Store(true)
		}, freed)
	}
	return p
}

//go:noinline
func verifyCGoSolePayload(p *cgoSolePayload, seq uint64) (uint64, error) {
	if p == nil {
		return 0, fmt.Errorf("cgo sole-root payload is nil for seq=%d", seq)
	}
	if p.seq != seq || p.magic != (cgoSoleMagic^seq) || p.tag != seq*89+13 {
		return 0, fmt.Errorf("corrupted cgo payload header seq=%d got={seq:%d magic:%#x tag:%d}", seq, p.seq, p.magic, p.tag)
	}
	if p.leaf == nil || p.leaf.seq != seq || p.leaf.magic != (cgoSoleLeafMagic^seq) {
		return 0, fmt.Errorf("corrupted cgo leaf header seq=%d got=%+v", seq, p.leaf)
	}
	var sum uint64 = p.magic ^ p.tag ^ p.leaf.magic
	for i, w := range p.words {
		want := seq*61 + uint64(i)*37 + 0x60606
		if w != want {
			return 0, fmt.Errorf("corrupted cgo payload word[%d] seq=%d got=%#x want=%#x", i, seq, w, want)
		}
		sum ^= w
	}
	for i, w := range p.leaf.words {
		want := seq*23 + uint64(i)*11 + 0x50505
		if w != want {
			return 0, fmt.Errorf("corrupted cgo leaf word[%d] seq=%d got=%#x want=%#x", i, seq, w, want)
		}
		sum ^= w
	}
	return sum, nil
}

//go:noinline
func allocUnreachableCGoSibling(seq uint64) weak.Pointer[cgoSolePayload] {
	sib := makeCGoSolePayload(seq^0xcafe0000, nil)
	return weak.Make(sib)
}

func readCGoNumGC() uint32 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.NumGC
}

var cgoGarbageSink uint64

//go:noinline
func forceCGoGCAndCheckSibling(sib *weak.Pointer[cgoSolePayload], minCycles uint32) (gcBefore, gcAfter uint32, err error) {
	gcBefore = readCGoNumGC()
	var acc uint64
	for round := 0; round < 6; round++ {
		for i := 0; i < 64; i++ {
			b := make([]byte, 512)
			b[0] = byte(round + i)
			acc += uint64(b[0])
		}
		runtime.GC()
		gcAfter = readCGoNumGC()
		if gcAfter >= gcBefore+minCycles && sib.Value() == nil {
			cgoGarbageSink ^= acc
			return gcBefore, gcAfter, nil
		}
		runtime.Gosched()
	}
	cgoGarbageSink ^= acc
	if gcAfter <= gcBefore {
		return gcBefore, gcAfter, fmt.Errorf("GC cycles did not advance: before=%d after=%d", gcBefore, gcAfter)
	}
	if sib.Value() != nil {
		return gcBefore, gcAfter, fmt.Errorf("unreachable sibling NOT collected after %d GC cycles", gcAfter-gcBefore)
	}
	return gcBefore, gcAfter, nil
}

// Plain-integer-only synchronization state for foreign-thread callback tests.
// NO strong Go pointer to any live sole-root payload is EVER placed here.
var (
	foreignEnteredTIDCh chan uint64
	foreignContinueCh   chan uint64
	foreignSibWeak      weak.Pointer[cgoSolePayload]
	foreignLiveFreed    atomic.Bool
	foreignErrText      atomic.Value
	foreignObservedTID  atomic.Uint64
)

//llgo:cdecl
//export llgo_gchandoff_nested_cb
func LlgoGCHandoffNestedCB(seq uint64) uint64 {
	// Pass ONLY plain uint64 thread ID over channel; never pass any Go pointer.
	tid := gchandoff.CurrentCThreadID()
	foreignEnteredTIDCh <- tid
	tok := <-foreignContinueCh
	return tok ^ 0x55aa
}

//llgo:cdecl
//export llgo_gchandoff_foreign_entry
func LlgoGCHandoffForeignEntry(seq uint64, ctid uint64) uint64 {
	goTID := gchandoff.CurrentCThreadID()
	foreignObservedTID.Store(goTID)
	if goTID == 0 || goTID != ctid {
		foreignErrText.Store(fmt.Sprintf("foreign thread ID mismatch: goTID=%#x ctid=%#x", goTID, ctid))
		return 0
	}

	// Allocate unreachable sibling (tracked only via weak.Pointer) and live
	// sole-root payload held EXCLUSIVELY in this foreign callback's shadow frame.
	foreignSibWeak = allocUnreachableCGoSibling(seq)
	live := makeCGoSolePayload(seq, &foreignLiveFreed)

	// Re-enter C and then nested Go callback (depth 2 on rtCBStack) while main
	// runs STW GC cycles; live is rooted solely via this foreign M's rtCBStack.
	nestedRes := cReenterNested(nestedCB(LlgoGCHandoffNestedCB), seq)
	if nestedRes != (seq ^ 0x55aa) {
		foreignErrText.Store(fmt.Sprintf("nested callback token mismatch: got=%#x want=%#x", nestedRes, seq^0x55aa))
		return 0
	}
	if foreignLiveFreed.Load() {
		foreignErrText.Store("foreign sole-root payload cleanup fired prematurely")
		return 0
	}
	sum, err := verifyCGoSolePayload(live, seq)
	if err != nil {
		foreignErrText.Store(err.Error())
		return 0
	}
	return sum
}

var (
	retObjSibWeak   weak.Pointer[cgoSolePayload]
	retObjLiveFreed atomic.Bool
	retObjGCBefore  atomic.Uint32
	retObjGCAfter   atomic.Uint32
	retObjCBErr     atomic.Value
)

func makeReturningObjCB(seq uint64) *cgoSolePayload {
	retObjSibWeak = allocUnreachableCGoSibling(seq)
	obj := makeCGoSolePayload(seq, &retObjLiveFreed)
	// Force GC at GC-safe point inside callback right before returning obj
	// across the C callback return boundary (cbFrame -> cgocallbackExit).
	before, after, err := forceCGoGCAndCheckSibling(&retObjSibWeak, 2)
	retObjGCBefore.Store(before)
	retObjGCAfter.Store(after)
	if err != nil {
		retObjCBErr.Store(err.Error())
	}
	return obj
}

var (
	panicCBSibWeak   weak.Pointer[cgoSolePayload]
	panicCBLiveFreed atomic.Bool
)

func panickingSoleRootCB(seq uint64) uint64 {
	panicCBSibWeak = allocUnreachableCGoSibling(seq)
	panic(makeCGoSolePayload(seq, &panicCBLiveFreed))
}

// TestCCallbackAndForeignThreadSoleRootSurvival verifies GC sole-root survival
// across:
//  1. A genuine foreign OS thread (pthread_create / CreateThread) invoking an
//     //export C-to-Go callback and nested C re-entry while main runs STW GC
//     cycles (only plain uint64 values cross synchronization channels).
//  2. A C callback returning a freshly allocated Go heap object directly back
//     through the C callback return boundary with GC before and after return.
//  3. A C callback panicking with a sole-root heap payload that unwinds across
//     the C boundary via cgocallbackUnwind / mp.cbUnwindRoot and survives
//     explicit pre-recover GC cycles in the catching Go defer.
func TestCCallbackAndForeignThreadSoleRootSurvival(t *testing.T) {
	if runtime.GOOS == "windows" && runtime.GOARCH != "amd64" {
		t.Skip("foreign external thread exit hook requires Darwin, Linux, or Win64")
	}

	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	t.Run("foreign_thread_export_nested_cb_sole_root", func(t *testing.T) {
		const seq uint64 = 0x41001
		mainTID := gchandoff.CurrentCThreadID()
		if mainTID == 0 {
			t.Fatal("main OS thread ID is 0")
		}

		foreignEnteredTIDCh = make(chan uint64, 1)
		foreignContinueCh = make(chan uint64)
		foreignSibWeak = weak.Pointer[cgoSolePayload]{}
		foreignLiveFreed.Store(false)
		foreignErrText = atomic.Value{}
		foreignObservedTID.Store(0)

		var outRes, outTID uint64
		doneCh := make(chan int32, 1)
		go func() {
			rc := cRunOnForeignThread(foreignEntryCB(LlgoGCHandoffForeignEntry), seq, &outRes, &outTID)
			doneCh <- rc
		}()

		cbTID := <-foreignEnteredTIDCh
		if cbTID == 0 || cbTID == mainTID {
			t.Fatalf("expected genuine foreign thread ID != mainTID (%#x), got %#x", mainTID, cbTID)
		}

		gcBefore, gcAfter, err := forceCGoGCAndCheckSibling(&foreignSibWeak, 3)
		if err != nil {
			foreignContinueCh <- seq
			<-doneCh
			t.Fatal(err)
		}
		if foreignLiveFreed.Load() {
			foreignContinueCh <- seq
			<-doneCh
			t.Fatal("foreign sole-root payload cleanup fired while foreign thread was active")
		}

		foreignContinueCh <- seq
		rc := <-doneCh
		if rc != 0 {
			t.Fatalf("gchandoff_run_on_foreign_thread failed rc=%d", rc)
		}
		if v := foreignErrText.Load(); v != nil {
			t.Fatalf("foreign callback failed: %v", v)
		}
		if outTID == 0 || outTID != cbTID || outTID != foreignObservedTID.Load() {
			t.Fatalf("foreign thread ID mismatch: outTID=%#x cbTID=%#x obs=%#x", outTID, cbTID, foreignObservedTID.Load())
		}
		if outRes == 0 {
			t.Fatal("expected non-zero verified payload checksum from foreign callback")
		}
		t.Logf("foreign_thread_export_nested_cb OK: mainTID=%#x foreignTID=%#x gcDelta=%d checksum=%#x siblingCollected=true",
			mainTID, outTID, gcAfter-gcBefore, outRes)
	})

	t.Run("c_callback_return_path_sole_root", func(t *testing.T) {
		const seq uint64 = 0x42002
		retObjSibWeak = weak.Pointer[cgoSolePayload]{}
		retObjLiveFreed.Store(false)
		retObjGCBefore.Store(0)
		retObjGCAfter.Store(0)
		retObjCBErr = atomic.Value{}

		obj := cCallReturningPtr(retPtrCB(makeReturningObjCB), seq)
		if v := retObjCBErr.Load(); v != nil {
			t.Fatalf("callback GC check failed: %v", v)
		}
		if retObjGCAfter.Load() <= retObjGCBefore.Load() {
			t.Fatalf("expected GC inside callback: before=%d after=%d", retObjGCBefore.Load(), retObjGCAfter.Load())
		}

		// Force additional GC cycles after returning across C callback exit
		// while obj is held exclusively by this caller.
		postBefore := readCGoNumGC()
		for range 2 {
			for i := 0; i < 64; i++ {
				b := make([]byte, 256)
				cgoGarbageSink += uint64(b[0])
			}
			runtime.GC()
		}
		postAfter := readCGoNumGC()
		if postAfter <= postBefore {
			t.Fatalf("expected post-return GC cycles: before=%d after=%d", postBefore, postAfter)
		}
		if retObjLiveFreed.Load() {
			t.Fatal("returned sole-root payload cleanup fired prematurely")
		}
		sum, err := verifyCGoSolePayload(obj, seq)
		if err != nil {
			t.Fatal(err)
		}
		if unsafe.Pointer(obj) == nil || sum == 0 {
			t.Fatalf("invalid returned object ptr=%p sum=%#x", obj, sum)
		}
		runtime.KeepAlive(obj)
		t.Logf("c_callback_return_path OK: cbGCDelta=%d postGCDelta=%d checksum=%#x siblingCollected=true",
			retObjGCAfter.Load()-retObjGCBefore.Load(), postAfter-postBefore, sum)
	})

	t.Run("c_callback_unwind_across_c_sole_root", func(t *testing.T) {
		const seq uint64 = 0x43003
		panicCBSibWeak = weak.Pointer[cgoSolePayload]{}
		panicCBLiveFreed.Store(false)

		var recovered any
		var gcBefore, gcAfter uint32
		var gcErr error

		func() {
			defer func() {
				gcBefore, gcAfter, gcErr = forceCGoGCAndCheckSibling(&panicCBSibWeak, 2)
				recovered = recover()
			}()
			_ = cCallPanickingCB(nestedCB(panickingSoleRootCB), seq)
		}()

		if gcErr != nil {
			t.Fatal(gcErr)
		}
		if panicCBLiveFreed.Load() {
			t.Fatal("unwound C-callback sole-root payload cleanup fired prematurely")
		}
		payload, ok := recovered.(*cgoSolePayload)
		if !ok {
			t.Fatalf("recovered = %T (%v), want *cgoSolePayload", recovered, recovered)
		}
		sum, err := verifyCGoSolePayload(payload, seq)
		if err != nil {
			t.Fatal(err)
		}
		runtime.KeepAlive(payload)
		t.Logf("c_callback_unwind_across_c OK: gcDelta=%d checksum=%#x siblingCollected=true",
			gcAfter-gcBefore, sum)
	})
}
