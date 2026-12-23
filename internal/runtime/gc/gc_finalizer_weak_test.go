package gc

import (
	"testing"
	"unsafe"
)

func TestWeakHandleDeduplicationAndClearing(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// Non-heap pointers return cleared handles.
	var stackVal int
	for _, invalid := range []unsafe.Pointer{nil, h.Alloc(0, nil, true), unsafe.Pointer(&stackVal)} {
		w := h.NewWeakHandle(invalid)
		if w == nil || w.Value() != nil {
			t.Fatalf("NewWeakHandle(%v) = %v (val=%v), want cleared handle", invalid, w, w.Value())
		}
	}

	obj := h.AllocNoScan(64, true)
	root := obj
	roots.globals = []globalRoot{{base: unsafe.Pointer(&root), ptrData: ptrSize, bitmap: []byte{0x01}}}

	w1 := h.NewWeakHandle(obj)
	w2 := h.NewWeakHandle(obj)
	w3 := h.NewWeakHandle(unsafe.Add(obj, 24)) // interior pointer deduplicates to same object
	if w1 != w2 || w1 != w3 {
		t.Fatalf("weak handles not deduplicated: w1=%p w2=%p w3=%p", w1, w2, w3)
	}
	if w1.Value() != obj {
		t.Fatalf("w1.Value() = %v, want %v", w1.Value(), obj)
	}

	// Survives GC while strongly rooted.
	h.TriggerGC(true)
	if w1.Value() != obj {
		t.Fatalf("weak handle cleared prematurely while rooted")
	}

	// Cleared on GC once unrooted.
	root = nil
	h.TriggerGC(true)
	if w1.Value() != nil {
		t.Fatalf("weak handle not cleared after target collection: got %v", w1.Value())
	}

	// Reallocating in the same slot yields a fresh distinct WeakHandle while old stays nil.
	obj2 := h.AllocNoScan(64, true)
	wNew := h.NewWeakHandle(obj2)
	if w1.Value() != nil {
		t.Fatalf("old weak handle unexpectedly revived after slot reuse")
	}
	if wNew == w1 || wNew.Value() != obj2 {
		t.Fatalf("new weak handle invalid: wNew=%p val=%v want %v", wNew, wNew.Value(), obj2)
	}
}

func TestAddCleanupVsSetFinalizer(t *testing.T) {
	t.Run("AddCleanup_NoResurrection_OutsideSTW", func(t *testing.T) {
		pages := &mockPageSource{}
		roots := &mockRootProvider{}
		h := NewHeap(ProfilePrecise, pages, roots)
		h.SetGCPercent(-1)

		target := h.AllocNoScan(64, true)
		argObj := h.AllocNoScan(32, true)
		*(*uint64)(argObj) = 0x5A5A5A5A5A5A5A5A

		var ran1, ran2 int
		var sawSTW bool
		var argAlive bool
		var argVal uint64

		cb1 := func(arg unsafe.Pointer) {
			ran1++
			if roots.inSTW {
				sawSTW = true
			}
			_, _, _, argAlive = h.findObject(arg)
			argVal = *(*uint64)(arg)
		}
		var hostCookie int = 42
		cb2 := func(arg unsafe.Pointer) {
			ran2++
			if roots.inSTW {
				sawSTW = true
			}
			if *(*int)(arg) != 42 {
				t.Errorf("unexpected host cookie %d", *(*int)(arg))
			}
		}

		h.AddCleanup(target, unsafe.Pointer(&cb1), argObj)
		h.AddCleanup(unsafe.Add(target, 16), unsafe.Pointer(&cb2), unsafe.Pointer(&hostCookie))

		// Unroot both target and argObj and trigger one GC.
		h.TriggerGC(true)

		if ran1 != 1 || ran2 != 1 {
			t.Fatalf("cleanups ran (%d, %d), want (1, 1)", ran1, ran2)
		}
		if sawSTW {
			t.Fatal("cleanup callback executed inside STW")
		}
		if !argAlive || argVal != 0x5A5A5A5A5A5A5A5A {
			t.Fatalf("cleanup heap arg not kept alive: alive=%v val=0x%x", argAlive, argVal)
		}
		// Target must NOT be resurrected (swept immediately on cycle 1).
		if _, _, _, ok := h.findObject(target); ok {
			t.Fatal("AddCleanup resurrected target object")
		}

		// Second GC: cleanups do not fire again, and argObj is now swept.
		h.TriggerGC(true)
		if ran1 != 1 || ran2 != 1 {
			t.Fatalf("cleanups fired again on second GC: (%d, %d)", ran1, ran2)
		}
		var st MemStats
		h.ReadMemStats(&st)
		if st.HeapAlloc != 0 {
			t.Fatalf("expected HeapAlloc == 0 after second GC, got %d", st.HeapAlloc)
		}
	})

	t.Run("SetFinalizer_ResurrectsOnce_OutsideSTW", func(t *testing.T) {
		pages := &mockPageSource{}
		roots := &mockRootProvider{}
		h := NewHeap(ProfilePrecise, pages, roots)
		h.SetGCPercent(-1)

		type parentObj struct {
			child unsafe.Pointer
		}
		parentTyp := &TypeDesc{Size: unsafe.Sizeof(parentObj{}), PtrData: ptrSize, Bitmap: []byte{0x01}}

		parent := h.Alloc(unsafe.Sizeof(parentObj{}), parentTyp, true)
		child := h.AllocNoScan(32, true)
		*(*uint64)(child) = 0x7B7B7B7B7B7B7B7B
		(*parentObj)(parent).child = child

		// Register a weak handle on parent; weak handle clears on first GC even
		// though finalizer resurrects parent once.
		wh := h.NewWeakHandle(parent)

		// Also register and clear a finalizer on a separate object.
		clearedObj := h.AllocNoScan(32, true)
		clearedRan := 0
		cbCleared := func(unsafe.Pointer) { clearedRan++ }
		h.SetFinalizer(clearedObj, unsafe.Pointer(&cbCleared))
		h.SetFinalizer(clearedObj, nil)

		var finRuns int
		var sawSTW bool
		var gotObj unsafe.Pointer
		var childLive bool
		var childVal uint64
		cbFin := func(obj unsafe.Pointer) {
			finRuns++
			if roots.inSTW {
				sawSTW = true
			}
			gotObj = obj
			c := (*parentObj)(obj).child
			_, _, _, childLive = h.findObject(c)
			childVal = *(*uint64)(c)
		}
		h.SetFinalizer(parent, unsafe.Pointer(&cbFin))

		// GC #1: parent + child resurrected once; clearedObj collected immediately.
		h.TriggerGC(true)

		if clearedRan != 0 {
			t.Fatalf("cleared finalizer ran %d times", clearedRan)
		}
		if _, _, _, ok := h.findObject(clearedObj); ok {
			t.Fatal("clearedObj should have been collected on GC #1")
		}
		if wh.Value() != nil {
			t.Fatal("weak handle should be cleared once target is no longer strongly reachable")
		}
		if finRuns != 1 || sawSTW || gotObj != parent {
			t.Fatalf("finalizer state: runs=%d sawSTW=%v gotObj=%v want=%v", finRuns, sawSTW, gotObj, parent)
		}
		if !childLive || childVal != 0x7B7B7B7B7B7B7B7B {
			t.Fatalf("finalizer transitive child not resurrected: live=%v val=0x%x", childLive, childVal)
		}
		if _, _, _, ok := h.findObject(parent); !ok {
			t.Fatal("parent should still be live after resurrecting GC #1")
		}

		// GC #2: finalizer must NOT fire again; parent and child are now collected.
		h.TriggerGC(true)
		if finRuns != 1 {
			t.Fatalf("finalizer fired again on GC #2 (runs=%d)", finRuns)
		}
		if _, _, _, ok := h.findObject(parent); ok {
			t.Fatal("parent was not collected on GC #2")
		}
		if _, _, _, ok := h.findObject(child); ok {
			t.Fatal("child was not collected on GC #2")
		}
		var st MemStats
		h.ReadMemStats(&st)
		if st.HeapAlloc != 0 {
			t.Fatalf("HeapAlloc = %d after GC #2, want 0", st.HeapAlloc)
		}
	})
}

func TestNestedGCDuringQueuedCallbacks(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	// Disable auto-GC while setting up objects, then enable GOGC=0 before triggering.
	h.SetGCPercent(-1)

	type node struct {
		child unsafe.Pointer
		tag   uint64
	}
	nodeTyp := &TypeDesc{Size: unsafe.Sizeof(node{}), PtrData: ptrSize, Bitmap: []byte{0x01}}

	obj1 := h.Alloc(unsafe.Sizeof(node{}), nodeTyp, true)
	obj2 := h.Alloc(unsafe.Sizeof(node{}), nodeTyp, true)
	child2 := h.AllocNoScan(64, true)
	*(*uint64)(child2) = 0xCAFE123456789ABC
	(*node)(obj1).tag = 1
	(*node)(obj2).tag = 2
	(*node)(obj2).child = child2

	// obj3 will become eligible for finalization during the nested GC triggered by fin1.
	obj3 := h.AllocNoScan(32, true)
	*(*uint64)(obj3) = 0x3333333333333333
	root3 := obj3
	roots.globals = []globalRoot{{base: unsafe.Pointer(&root3), ptrData: ptrSize, bitmap: []byte{0x01}}}

	var order []int
	var obj1AliveAfterNested, obj2AliveInFin2, child2AliveInFin2, obj3AliveInFin3 bool
	var child2ValInFin2, obj3ValInFin3 uint64

	cb3 := func(arg unsafe.Pointer) {
		order = append(order, 3)
		_, _, _, obj3AliveInFin3 = h.findObject(arg)
		if obj3AliveInFin3 {
			obj3ValInFin3 = *(*uint64)(arg)
		}
	}
	h.SetFinalizer(obj3, unsafe.Pointer(&cb3))

	cb1 := func(arg unsafe.Pointer) {
		order = append(order, 1)
		// Drop root3 so the nested GC queues cb3 while outer drainCallbacks is running!
		root3 = nil
		// With GOGC=0, allocating 8192 B immediately triggers a nested GC!
		if p := h.AllocNoScan(8192, true); p == nil {
			t.Errorf("nested alloc inside fin1 returned nil")
		}
		// Even after nested GC, arg (obj1) must still be alive until fin1 returns!
		_, _, _, obj1AliveAfterNested = h.findObject(arg)
	}
	cb2 := func(arg unsafe.Pointer) {
		order = append(order, 2)
		_, _, _, obj2AliveInFin2 = h.findObject(arg)
		if obj2AliveInFin2 {
			c := (*node)(arg).child
			_, _, _, child2AliveInFin2 = h.findObject(c)
			if child2AliveInFin2 {
				child2ValInFin2 = *(*uint64)(c)
			}
		}
	}
	// Also register a cleanup with a heap-allocated arg on obj2's sibling so we
	// verify queued cleanup args also survive nested GC triggered by fin1.
	cleanupTarget := h.AllocNoScan(32, true)
	cleanupArg := h.AllocNoScan(32, true)
	*(*uint64)(cleanupArg) = 0x4444444444444444
	var cleanupArgAlive bool
	var cleanupArgVal uint64
	cbCleanup := func(arg unsafe.Pointer) {
		order = append(order, 4)
		_, _, _, cleanupArgAlive = h.findObject(arg)
		if cleanupArgAlive {
			cleanupArgVal = *(*uint64)(arg)
		}
	}
	h.AddCleanup(cleanupTarget, unsafe.Pointer(&cbCleanup), cleanupArg)

	h.SetFinalizer(obj1, unsafe.Pointer(&cb1))
	h.SetFinalizer(obj2, unsafe.Pointer(&cb2))

	h.SetGCPercent(0)
	h.TriggerGC(true)

	if len(order) != 4 || order[0] != 1 || order[1] != 2 || order[2] != 4 || order[3] != 3 {
		t.Fatalf("unexpected callback order %v, want [1 2 4 3]", order)
	}
	if !obj1AliveAfterNested {
		t.Fatal("in-flight callback arg obj1 was prematurely freed by nested GC")
	}
	if !obj2AliveInFin2 || !child2AliveInFin2 || child2ValInFin2 != 0xCAFE123456789ABC {
		t.Fatalf("queued callback arg obj2/child2 freed by nested GC: obj2=%v child2=%v val=0x%x",
			obj2AliveInFin2, child2AliveInFin2, child2ValInFin2)
	}
	if !cleanupArgAlive || cleanupArgVal != 0x4444444444444444 {
		t.Fatalf("queued cleanup heap arg freed by nested GC: alive=%v val=0x%x", cleanupArgAlive, cleanupArgVal)
	}
	if !obj3AliveInFin3 || obj3ValInFin3 != 0x3333333333333333 {
		t.Fatalf("nested-queued callback arg obj3 invalid: alive=%v val=0x%x", obj3AliveInFin3, obj3ValInFin3)
	}

	// Once callbacks have returned, a subsequent GC reclaims everything cleanly.
	h.SetGCPercent(-1)
	h.TriggerGC(true)
	var st MemStats
	h.ReadMemStats(&st)
	if st.HeapAlloc != 0 {
		t.Fatalf("expected HeapAlloc == 0 after post-callback GC, got %d", st.HeapAlloc)
	}
}

func TestAddCleanupSelfReferencePanics(t *testing.T) {
	pages := &mockPageSource{}
	h := NewHeap(ProfilePrecise, pages, nil)
	h.SetGCPercent(-1)

	target := h.AllocNoScan(64, true)
	cb := func(unsafe.Pointer) {}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s: expected panic, did not panic", name)
			}
		}()
		fn()
	}

	assertPanics("exact_target", func() {
		h.AddCleanup(target, unsafe.Pointer(&cb), target)
	})
	assertPanics("interior_arg", func() {
		h.AddCleanup(target, unsafe.Pointer(&cb), unsafe.Add(target, 8))
	})
	assertPanics("interior_target_base_arg", func() {
		h.AddCleanup(unsafe.Add(target, 16), unsafe.Pointer(&cb), target)
	})
}

func TestGOGCAndGOMEMLIMITPacing(t *testing.T) {
	// 1. Default settings & query behavior.
	pages := &mockPageSource{}
	h := NewHeap(ProfilePrecise, pages, nil)
	if prev := h.SetGCPercent(100); prev != 100 {
		t.Fatalf("default GOGC = %d, want 100", prev)
	}
	if prev := h.SetMemoryLimit(-1); prev != maxInt64 {
		t.Fatalf("default memLimit = %d, want %d", prev, maxInt64)
	}

	// 2. Automatic GOGC-driven pacing collects garbage without explicit TriggerGC.
	for range 128 {
		if h.AllocNoScan(1024, false) == nil {
			t.Fatal("alloc failed")
		}
	}
	var st MemStats
	h.ReadMemStats(&st)
	if st.NumGC == 0 {
		t.Fatal("expected automatic GOGC-driven GC to trigger")
	}
	if st.HeapAlloc >= 64*1024 {
		t.Fatalf("expected GOGC pacing to keep garbage HeapAlloc bounded, got %d", st.HeapAlloc)
	}

	// 3. GOGC=-1 disables GOGC-driven triggers when memLimit is unlimited.
	hOff := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hOff.SetGCPercent(-1)
	for range 128 {
		_ = hOff.AllocNoScan(1024, false)
	}
	hOff.ReadMemStats(&st)
	if st.NumGC != 0 {
		t.Fatalf("GOGC=-1 unexpectedly triggered %d GCs", st.NumGC)
	}

	// 4. GOGC=-1 + GOMEMLIMIT still triggers automatic collections and bounds HeapAlloc.
	hLim := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hLim.SetGCPercent(-1)
	const limit = 24 * 1024
	if prev := hLim.SetMemoryLimit(limit); prev != maxInt64 {
		t.Fatalf("SetMemoryLimit prev = %d, want %d", prev, maxInt64)
	}
	if cur := hLim.SetMemoryLimit(-1); cur != limit {
		t.Fatalf("SetMemoryLimit(-1) = %d, want %d", cur, limit)
	}
	for range 128 {
		_ = hLim.AllocNoScan(1024, false)
		hLim.ReadMemStats(&st)
		if st.HeapAlloc > limit {
			t.Fatalf("HeapAlloc %d exceeded GOMEMLIMIT %d on garbage workload", st.HeapAlloc, limit)
		}
	}
	hLim.ReadMemStats(&st)
	if st.NumGC < 4 {
		t.Fatalf("expected multiple GOMEMLIMIT-driven collections, got NumGC=%d", st.NumGC)
	}

	// 5. Adaptive tightening: as live heap approaches memLimit, nextTrigger tightens below GOGC goal.
	hTight := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hTight.SetGCPercent(100)
	hTight.SetMemoryLimit(100 * 1024)
	hTight.recomputeTrigger(80*1024, 80*1024) // GOGC=100 wants 160 KiB; limit=100 KiB tightens to < 100 KiB.
	if hTight.nextTrigger <= 80*1024 || hTight.nextTrigger >= 100*1024 {
		t.Fatalf("expected tightened trigger in (80KiB, 100KiB), got %d", hTight.nextTrigger)
	}

	// 5b. Very large memLimit near maxInt64 must not overflow headroom*7 arithmetic.
	hHuge := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hHuge.SetGCPercent(-1)
	hHuge.SetMemoryLimit(maxInt64 - 1)
	if hHuge.nextTrigger < uint64(maxInt64)/2 {
		t.Fatalf("large memLimit overflowed nextTrigger: got %d, want > %d", hHuge.nextTrigger, uint64(maxInt64)/2)
	}

	// 5c. Retained memory (Sys - HeapReleased) triggers GOMEMLIMIT even when HeapAlloc is tiny.
	retPages := &mockPageSource{}
	retRoots := &mockRootProvider{}
	hRet := NewHeap(ProfilePrecise, retPages, retRoots)
	hRet.SetGCPercent(-1)
	// Allocate 1 object in each of 10 distinct size classes => 10 * 8 KiB = 80 KiB retained Sys.
	var keepOne unsafe.Pointer
	for i := range 10 {
		p := hRet.AllocNoScan(sizeClasses[i], true)
		if i == 0 {
			keepOne = p
		}
	}
	retRoots.globals = []globalRoot{{base: unsafe.Pointer(&keepOne), ptrData: ptrSize, bitmap: []byte{0x01}}}
	hRet.ReadMemStats(&st)
	if st.Sys != 80*1024 {
		t.Fatalf("expected 80 KiB retained Sys across 10 classes, got %d", st.Sys)
	}
	// Set GOMEMLIMIT to 48 KiB: next allocation must trigger GC and scavenge idle spans below limit.
	hRet.SetMemoryLimit(48 * 1024)
	_ = hRet.AllocNoScan(sizeClasses[0], true)
	hRet.ReadMemStats(&st)
	if st.NumGC == 0 {
		t.Fatal("expected GOMEMLIMIT to trigger GC when retained Sys exceeded limit")
	}
	if st.Sys > 48*1024 {
		t.Fatalf("expected GOMEMLIMIT scavenging to bring Sys <= 48 KiB, got %d", st.Sys)
	}
	if retPages.freeCalls == 0 {
		t.Fatal("expected GOMEMLIMIT scavenging to release idle spans via FreePages")
	}
	assertMemStatsInvariants(t, st)

	// 6. GOGC=0 triggers on every allocation.
	hZero := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hZero.SetGCPercent(0)
	for range 5 {
		_ = hZero.AllocNoScan(64, false)
	}
	hZero.ReadMemStats(&st)
	if st.NumGC != 5 {
		t.Fatalf("GOGC=0 NumGC = %d, want 5", st.NumGC)
	}
}

func TestFreeOSMemoryMemStatsAndMemProfile(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// ReadMemStats(nil) must be a safe no-op.
	h.ReadMemStats(nil)

	// Allocate both small and large objects, then free via FreeOSMemory.
	_ = h.AllocNoScan(64, true)
	_ = h.AllocNoScan(16384, true)

	h.FreeOSMemory()

	var st MemStats
	h.ReadMemStats(&st)
	if st.NumGC != 1 {
		t.Fatalf("FreeOSMemory NumGC = %d, want 1", st.NumGC)
	}
	if pages.freeCalls != 2 || len(pages.slabs) != 0 {
		t.Fatalf("expected FreeOSMemory to return both idle small and large spans via FreePages: free=%d slabs=%d",
			pages.freeCalls, len(pages.slabs))
	}
	if st.Sys != 0 || st.HeapIdle != 0 || st.HeapReleased != 0 || st.HeapInuse != 0 {
		t.Fatalf("expected all idle spans released after FreeOSMemory, got stats=%+v", st)
	}
	assertMemStatsInvariants(t, st)

	// Reallocating small object cleanly acquires a fresh span from PageSource.
	allocBefore := pages.allocCalls
	if p := h.AllocNoScan(64, true); p == nil {
		t.Fatal("alloc after FreeOSMemory returned nil")
	}
	if pages.allocCalls != allocBefore+1 {
		t.Fatalf("expected fresh AllocPages after FreeOSMemory, got delta=%d", pages.allocCalls-allocBefore)
	}
	h.ReadMemStats(&st)
	assertMemStatsInvariants(t, st)

	// Cap on idleSmall spans during regular sweep frees excess small spans via FreePages.
	capPages := &mockPageSource{}
	capHeap := NewHeap(ProfilePrecise, capPages, nil)
	capHeap.SetGCPercent(-1)
	for range maxIdleSmallSpans + 6 {
		// 2 x 4096 B fills one 8 KiB span completely.
		_ = capHeap.AllocNoScan(4096, false)
		_ = capHeap.AllocNoScan(4096, false)
	}
	capHeap.TriggerGC(true)
	if capPages.freeCalls != 6 {
		t.Fatalf("expected 6 excess idleSmall spans freed via FreePages, got %d", capPages.freeCalls)
	}
	capHeap.ReadMemStats(&st)
	if st.HeapIdle != uint64(maxIdleSmallSpans)*uint64(pageSize) {
		t.Fatalf("HeapIdle = %d, want %d", st.HeapIdle, uint64(maxIdleSmallSpans)*uint64(pageSize))
	}
	assertMemStatsInvariants(t, st)

	// MemProfile tests on a fresh heap.
	ph := NewHeap(ProfilePrecise, &mockPageSource{}, roots)
	ph.SetGCPercent(-1)

	// Profiling disabled by default (rate == 0).
	_ = ph.AllocNoScan(64, true)
	if n, ok := ph.ReadMemProfile(nil, true); n != 0 || !ok {
		t.Fatalf("ReadMemProfile with rate=0: got (%d, %v), want (0, true)", n, ok)
	}

	// Enable rate == 1 (sample every allocation).
	ph.SetMemProfileRate(1)
	scanTyp := &TypeDesc{Size: 64, PtrData: ptrSize, Bitmap: []byte{0x01}}
	liveScan := ph.Alloc(64, scanTyp, true)
	_ = ph.Alloc(64, scanTyp, true)
	_ = ph.Alloc(64, scanTyp, true)
	_ = ph.AllocNoScan(128, true)
	_ = ph.AllocNoScan(128, true)

	root := liveScan
	roots.globals = []globalRoot{{base: unsafe.Pointer(&root), ptrData: ptrSize, bitmap: []byte{0x01}}}

	// Too-small dst returns (n, false).
	if n, ok := ph.ReadMemProfile(nil, true); n != 2 || ok {
		t.Fatalf("ReadMemProfile(nil, true) = (%d, %v), want (2, false)", n, ok)
	}
	recs := make([]MemProfileRecord, 1)
	if n, ok := ph.ReadMemProfile(recs, true); n != 2 || ok {
		t.Fatalf("ReadMemProfile(len=1, true) = (%d, %v), want (2, false)", n, ok)
	}

	recs = make([]MemProfileRecord, 4)
	n, ok := ph.ReadMemProfile(recs, true)
	if !ok || n != 2 {
		t.Fatalf("ReadMemProfile(len=4, true) = (%d, %v), want (2, true)", n, ok)
	}

	// Sweep unrooted objects: 2 of 3 64B scan objects freed, 2 of 2 128B noscan freed.
	ph.TriggerGC(true)

	// inuseZero == false returns only the bucket with in-use objects (64B scan).
	n, ok = ph.ReadMemProfile(recs, false)
	if !ok || n != 1 {
		t.Fatalf("ReadMemProfile(inuseZero=false) = (%d, %v), want (1, true)", n, ok)
	}
	r := recs[0]
	if r.AllocObjects != 3 || r.FreeObjects != 2 || r.AllocBytes != 192 || r.FreeBytes != 128 {
		t.Fatalf("unexpected live profile record: %+v", r)
	}
	var zeroStack [32]uintptr
	if r.Stack0 != zeroStack {
		t.Fatalf("expected Stack0 to remain zeroed (no fake PCs), got %v", r.Stack0)
	}

	// inuseZero == true returns both buckets including the fully freed 128B bucket.
	n, ok = ph.ReadMemProfile(recs, true)
	if !ok || n != 2 {
		t.Fatalf("ReadMemProfile(inuseZero=true) = (%d, %v), want (2, true)", n, ok)
	}
	var foundFreed bool
	for _, rec := range recs[:n] {
		if rec.AllocBytes == 256 && rec.FreeBytes == 256 && rec.AllocObjects == 2 && rec.FreeObjects == 2 {
			foundFreed = true
		}
	}
	if !foundFreed {
		t.Fatalf("expected fully-freed 128B bucket in inuseZero=true output, got %+v", recs[:n])
	}

	// Probabilistic/rate-based sampling (rate == 512).
	sh := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	sh.SetGCPercent(-1)
	sh.SetMemProfileRate(512)
	for range 64 {
		_ = sh.AllocNoScan(128, false)
	}
	srecs := make([]MemProfileRecord, 4)
	sn, sok := sh.ReadMemProfile(srecs, true)
	if !sok || sn != 1 {
		t.Fatalf("sampled ReadMemProfile = (%d, %v), want (1, true)", sn, sok)
	}
	if srecs[0].AllocObjects <= 0 || srecs[0].AllocObjects >= 64 {
		t.Fatalf("expected partial sampling at rate=512 over 64x128B, got AllocObjects=%d", srecs[0].AllocObjects)
	}
	sh.TriggerGC(true)
	sn, sok = sh.ReadMemProfile(srecs, true)
	if !sok || sn != 1 || srecs[0].FreeObjects != srecs[0].AllocObjects || srecs[0].FreeBytes != srecs[0].AllocBytes {
		t.Fatalf("expected all sampled objects freed after GC, got %+v", srecs[:sn])
	}
}
