package gc

import (
	"errors"
	"testing"
	"unsafe"
)

type mockPageSlab struct {
	backing []byte
	base    unsafe.Pointer
	bytes   uintptr
}

// mockPageSource simulates OS/Wasm virtual memory pages using aligned Go byte
// slices so every pointer returned stays strictly within one Go allocation
// (100% compliant with go test -race / -d=checkptr).
type mockPageSource struct {
	slabs       map[uintptr]*mockPageSlab
	allocCalls  int
	freeCalls   int
	adviseCalls int
	totalAlloc  uintptr
	totalFreed  uintptr
	totalAdvise uintptr
	failAfter   int
}

func (m *mockPageSource) AllocPages(bytes, align uintptr) (unsafe.Pointer, error) {
	if m.failAfter > 0 && m.allocCalls >= m.failAfter {
		return nil, errors.New("mock page source: out of memory")
	}
	if align < 8 {
		align = 8
	}
	buf := make([]byte, bytes+align)
	rawAddr := uintptr(unsafe.Pointer(&buf[0]))
	rem := rawAddr & (align - 1)
	var off uintptr
	if rem != 0 {
		off = align - rem
	}
	base := unsafe.Pointer(&buf[off])
	if uintptr(base)&(align-1) != 0 {
		panic("mockPageSource: returned unaligned base")
	}
	if m.slabs == nil {
		m.slabs = make(map[uintptr]*mockPageSlab)
	}
	m.slabs[uintptr(base)] = &mockPageSlab{
		backing: buf,
		base:    base,
		bytes:   bytes,
	}
	m.allocCalls++
	m.totalAlloc += bytes
	return base, nil
}

func (m *mockPageSource) FreePages(ptr unsafe.Pointer, bytes uintptr) {
	addr := uintptr(ptr)
	slab, ok := m.slabs[addr]
	if !ok {
		panic("mockPageSource: FreePages on unknown or already-freed pointer")
	}
	if slab.bytes != bytes {
		panic("mockPageSource: FreePages size mismatch")
	}
	delete(m.slabs, addr)
	m.freeCalls++
	m.totalFreed += bytes
}

func (m *mockPageSource) AdviseUnused(ptr unsafe.Pointer, bytes uintptr) {
	addr := uintptr(ptr)
	slab, ok := m.slabs[addr]
	if !ok {
		panic("mockPageSource: AdviseUnused on unknown pointer")
	}
	if slab.bytes != bytes {
		panic("mockPageSource: AdviseUnused size mismatch")
	}
	m.adviseCalls++
	m.totalAdvise += bytes
}

type globalRoot struct {
	base    unsafe.Pointer
	ptrData uintptr
	bitmap  []byte
}

type gRoot struct {
	gcFrame   *ShadowFrame
	coroFrame unsafe.Pointer
	coroType  *TypeDesc
}

type mockRootProvider struct {
	inSTW      bool
	stwCount   int
	globals    []globalRoot
	goroutines []gRoot
	wbBuf      []unsafe.Pointer

	onGlobalRoot func()
	onFlushWB    func(emit func(unsafe.Pointer))
}

func (r *mockRootProvider) StopTheWorld() {
	if r.inSTW {
		panic("mockRootProvider: nested StopTheWorld")
	}
	r.inSTW = true
	r.stwCount++
}

func (r *mockRootProvider) StartTheWorld() {
	if !r.inSTW {
		panic("mockRootProvider: StartTheWorld outside STW")
	}
	r.inSTW = false
}

func (r *mockRootProvider) ForEachGlobalRoot(fn func(base unsafe.Pointer, ptrData uintptr, bitmap []byte)) {
	if !r.inSTW {
		panic("mockRootProvider: ForEachGlobalRoot outside STW")
	}
	for _, g := range r.globals {
		fn(g.base, g.ptrData, g.bitmap)
	}
	if r.onGlobalRoot != nil {
		r.onGlobalRoot()
	}
}

func (r *mockRootProvider) ForEachGRoot(fn func(gcFrame *ShadowFrame, coroFrame unsafe.Pointer, coroType *TypeDesc)) {
	if !r.inSTW {
		panic("mockRootProvider: ForEachGRoot outside STW")
	}
	for _, gr := range r.goroutines {
		fn(gr.gcFrame, gr.coroFrame, gr.coroType)
	}
}

func (r *mockRootProvider) FlushWriteBarrierBuffers(fn func(ptr unsafe.Pointer)) {
	if !r.inSTW {
		panic("mockRootProvider: FlushWriteBarrierBuffers outside STW")
	}
	for _, p := range r.wbBuf {
		fn(p)
	}
	r.wbBuf = r.wbBuf[:0]
	if r.onFlushWB != nil {
		r.onFlushWB(fn)
	}
}

func assertMemStatsInvariants(t *testing.T, st MemStats) {
	t.Helper()
	if st.Alloc != st.HeapAlloc {
		t.Fatalf("Alloc (%d) != HeapAlloc (%d)", st.Alloc, st.HeapAlloc)
	}
	if st.HeapInuse+st.HeapIdle != st.Sys {
		t.Fatalf("HeapInuse (%d) + HeapIdle (%d) != Sys (%d)", st.HeapInuse, st.HeapIdle, st.Sys)
	}
	if st.HeapReleased > st.HeapIdle {
		t.Fatalf("HeapReleased (%d) > HeapIdle (%d)", st.HeapReleased, st.HeapIdle)
	}
	if st.HeapAlloc > st.HeapInuse {
		t.Fatalf("HeapAlloc (%d) > HeapInuse (%d)", st.HeapAlloc, st.HeapInuse)
	}
}

func TestSizeClassesMatchLeanSpec(t *testing.T) {
	// Exact 32 classes verified in verify/lean/SliceGrow.lean.
	want := [32]uintptr{
		8, 16, 32, 48, 64, 80, 96, 112,
		128, 144, 160, 176, 192, 208, 224, 256,
		288, 320, 384, 448, 512, 576, 640, 768,
		896, 1024, 1280, 1536, 1792, 2048, 3072, 4096,
	}
	if sizeClasses != want {
		t.Fatalf("sizeClasses mismatch:\ngot:  %v\nwant: %v", sizeClasses, want)
	}
	for i, c := range sizeClasses {
		if i > 0 && c <= sizeClasses[i-1] {
			t.Fatalf("sizeClasses not strictly increasing at %d: %d <= %d", i, c, sizeClasses[i-1])
		}
		if c >= 16 && c%16 != 0 {
			t.Fatalf("sizeClasses[%d] = %d is not 16-byte SIMD aligned", i, c)
		}
	}

	if cls, ok := sizeToClass(0); ok || cls != -1 {
		t.Fatalf("sizeToClass(0) = (%d, %v), want (-1, false)", cls, ok)
	}
	if cls, ok := sizeToClass(maxSmallSize + 1); ok || cls != -1 {
		t.Fatalf("sizeToClass(4097) = (%d, %v), want (-1, false)", cls, ok)
	}
	if sz, ok := roundUpSize(0); !ok || sz != 0 {
		t.Fatalf("roundUpSize(0) = (%d, %v), want (0, true)", sz, ok)
	}

	for s := uintptr(1); s <= maxSmallSize; s++ {
		cls, ok := sizeToClass(s)
		if !ok || cls < 0 || cls >= numSizeClasses {
			t.Fatalf("sizeToClass(%d) = (%d, %v), want valid class", s, cls, ok)
		}
		got := sizeClasses[cls]
		if got < s {
			t.Fatalf("sizeClasses[%d] = %d < %d", cls, got, s)
		}
		if cls > 0 && sizeClasses[cls-1] >= s {
			t.Fatalf("sizeToClass(%d) = %d (%dB) skipped smaller fitting class %d (%dB)",
				s, cls, got, cls-1, sizeClasses[cls-1])
		}
		rounded, ok := roundUpSize(s)
		if !ok || rounded != got {
			t.Fatalf("roundUpSize(%d) = (%d, %v), want (%d, true)", s, rounded, ok, got)
		}
	}

	largeCases := [][2]uintptr{
		{4097, 8192},
		{8192, 8192},
		{8193, 16384},
		{16384, 16384},
		{20000, 24576},
	}
	for _, tc := range largeCases {
		got, ok := roundUpSize(tc[0])
		if !ok || got != tc[1] {
			t.Fatalf("roundUpSize(%d) = (%d, %v), want (%d, true)", tc[0], got, ok, tc[1])
		}
	}

	// Overflow boundary checks (closing the post-rounding wrap window from SliceGrow.lean).
	maxFit := maxUintptr - (pageSize - 1)
	if got, ok := roundUpSize(maxFit); !ok || got != maxFit {
		t.Fatalf("roundUpSize(maxFit) = (%x, %v), want (%x, true)", got, ok, maxFit)
	}
	if _, ok := roundUpSize(maxFit + 1); ok {
		t.Fatalf("roundUpSize(maxFit+1) unexpectedly succeeded")
	}
	if _, ok := roundUpSize(maxUintptr); ok {
		t.Fatalf("roundUpSize(maxUintptr) unexpectedly succeeded")
	}

	// Multiplication overflow check on both 32-bit and 64-bit uintptr.
	halfShift := unsafe.Sizeof(uintptr(0))*8 - 2
	if _, ok := checkedAllocBytes((uintptr(1)<<halfShift)+1, 4); ok {
		t.Fatalf("checkedAllocBytes((1<<%d)+1, 4) unexpectedly succeeded", halfShift)
	}
	if got, ok := checkedAllocBytes(10, 16); !ok || got != 160 {
		t.Fatalf("checkedAllocBytes(10, 16) = (%d, %v), want (160, true)", got, ok)
	}

	// Heap Alloc / AllocNoScan reject overflowing sizes cleanly without panicking.
	pages := &mockPageSource{}
	h := NewHeap(ProfilePrecise, pages, nil)
	if p := h.Alloc(maxUintptr, nil, true); p != nil {
		t.Fatalf("Alloc(maxUintptr) = %v, want nil", p)
	}
	if p := h.AllocNoScan(maxFit+1, true); p != nil {
		t.Fatalf("AllocNoScan(maxFit+1) = %v, want nil", p)
	}
	if pages.allocCalls != 0 {
		t.Fatalf("overflowing allocs unexpectedly requested pages (%d calls)", pages.allocCalls)
	}
}

func TestZeroSizeAndSmallLargeAllocReuse(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// 1. Zero-size allocations return stable non-nil sentinel and consume 0 bytes.
	z1 := h.Alloc(0, nil, true)
	z2 := h.AllocNoScan(0, false)
	if z1 == nil || z1 != z2 {
		t.Fatalf("zero-size pointers: z1=%v z2=%v, want identical non-nil sentinel", z1, z2)
	}
	var st MemStats
	h.ReadMemStats(&st)
	if st.Alloc != 0 || st.Sys != 0 || pages.allocCalls != 0 {
		t.Fatalf("zero-size alloc consumed memory: stats=%+v allocCalls=%d", st, pages.allocCalls)
	}

	// 2. Small scan vs noscan span segregation & zeroing on slot reuse.
	scanTyp := &TypeDesc{Size: 32, PtrData: ptrSize, Bitmap: []byte{0x01}}
	noPtrTyp := &TypeDesc{Size: 32, PtrData: 0}

	pScan := h.Alloc(32, scanTyp, true)
	pNoScan1 := h.AllocNoScan(32, true)
	pNoScan2 := h.Alloc(32, noPtrTyp, true) // PtrData == 0 routes to noscan span

	spScan, _, _, ok1 := h.findObject(pScan)
	spNo1, _, _, ok2 := h.findObject(pNoScan1)
	spNo2, _, _, ok3 := h.findObject(pNoScan2)
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("findObject failed: ok=(%v,%v,%v)", ok1, ok2, ok3)
	}
	if spScan.noscan || spScan.types == nil {
		t.Fatalf("scan object placed in noscan span")
	}
	if !spNo1.noscan || spNo1.types != nil {
		t.Fatalf("noscan object has scan metadata")
	}
	if spNo1 != spNo2 {
		t.Fatalf("expected PtrData==0 Alloc and AllocNoScan of same class to share noscan span")
	}
	if spScan == spNo1 {
		t.Fatalf("scan and noscan objects must not share a span")
	}

	// Dirty pNoScan1, keep pNoScan2 rooted so span stays active, sweep pNoScan1,
	// then reallocate with zero=true and verify memory is zeroed.
	buf1 := unsafe.Slice((*byte)(pNoScan1), 32)
	for i := range buf1 {
		buf1[i] = 0xAA
	}
	rootSlot := pNoScan2
	roots.globals = []globalRoot{{base: unsafe.Pointer(&rootSlot), ptrData: ptrSize, bitmap: []byte{0x01}}}
	h.TriggerGC(true)

	pReused := h.AllocNoScan(32, true)
	if pReused != pNoScan1 {
		t.Fatalf("expected freed slot %v to be reused, got %v", pNoScan1, pReused)
	}
	for i, b := range unsafe.Slice((*byte)(pReused), 32) {
		if b != 0 {
			t.Fatalf("reused zero=true slot byte %d = 0x%x, want 0", i, b)
		}
	}

	// 3. Large object (> 4096 B) allocation & exact-size idle large-span caching.
	roots.globals = nil
	h.TriggerGC(true)

	allocBeforeLarge := pages.allocCalls
	big1 := h.AllocNoScan(10000, true) // rounds to 16384 B (2 * 8192)
	if big1 == nil {
		t.Fatal("large alloc returned nil")
	}
	if pages.allocCalls != allocBeforeLarge+1 {
		t.Fatalf("expected 1 AllocPages for large object, got %d", pages.allocCalls-allocBeforeLarge)
	}
	h.ReadMemStats(&st)
	if st.HeapAlloc != 16384 {
		t.Fatalf("HeapAlloc = %d, want 16384", st.HeapAlloc)
	}
	assertMemStatsInvariants(t, st)

	// Sweep big1 into idleLarge cache (zero FreePages calls).
	h.TriggerGC(true)
	if pages.freeCalls != 0 {
		t.Fatalf("expected idleLarge cache to retain freed large span, got %d FreePages", pages.freeCalls)
	}
	h.ReadMemStats(&st)
	if st.HeapAlloc != 0 || st.HeapIdle < 16384 {
		t.Fatalf("unexpected stats after large sweep: %+v", st)
	}
	assertMemStatsInvariants(t, st)

	// Allocate same 16 KiB size again -> must hit exact-size idleLarge cache.
	allocBeforeReuse := pages.allocCalls
	big2 := h.AllocNoScan(12000, true) // also rounds to 16384 B
	if big2 != big1 {
		t.Fatalf("expected large span reuse %v, got %v", big1, big2)
	}
	if pages.allocCalls != allocBeforeReuse {
		t.Fatalf("large span cache miss: AllocPages incremented by %d", pages.allocCalls-allocBeforeReuse)
	}

	// 4. Linear & Tiny profiles use 4096 B spans.
	for _, prof := range []Profile{ProfileLinear, ProfileTiny} {
		lp := &mockPageSource{}
		lh := NewHeap(prof, lp, nil)
		if p := lh.AllocNoScan(64, true); p == nil {
			t.Fatalf("profile %d: AllocNoScan returned nil", prof)
		}
		if lp.totalAlloc != linearPageSize {
			t.Fatalf("profile %d: span size = %d, want %d", prof, lp.totalAlloc, linearPageSize)
		}
	}

	// 5. PageSource OOM handled gracefully without panicking.
	oomPages := &mockPageSource{failAfter: 1}
	oomHeap := NewHeap(ProfilePrecise, oomPages, nil)
	if p := oomHeap.AllocNoScan(4096, true); p == nil {
		t.Fatal("first alloc should succeed")
	}
	if p := oomHeap.AllocNoScan(16384, true); p != nil {
		t.Fatalf("OOM alloc returned %v, want nil", p)
	}
}

func TestNoGCAndArenaProfiles(t *testing.T) {
	t.Run("ProfileNoGC", func(t *testing.T) {
		pages := &mockPageSource{}
		roots := &mockRootProvider{}
		h := NewHeap(ProfileNoGC, pages, roots)

		p1 := h.AllocNoScan(8, true)
		p2 := h.Alloc(24, nil, true) // >= 16B aligned to 16B
		p3 := h.AllocNoScan(16384, true)
		if p1 == nil || p2 == nil || p3 == nil {
			t.Fatal("ProfileNoGC allocation returned nil")
		}
		if uintptr(p2)%16 != 0 {
			t.Fatalf("ProfileNoGC 24B allocation %v not 16-byte aligned", p2)
		}

		// TriggerGC and Reset are no-ops for ProfileNoGC.
		h.TriggerGC(true)
		h.Reset()

		var st MemStats
		h.ReadMemStats(&st)
		if st.NumGC != 0 || roots.stwCount != 0 {
			t.Fatalf("ProfileNoGC TriggerGC should be a no-op: NumGC=%d stw=%d", st.NumGC, roots.stwCount)
		}
		if pages.freeCalls != 0 || st.HeapAlloc == 0 {
			t.Fatalf("ProfileNoGC Reset should be a no-op: freeCalls=%d stats=%+v", pages.freeCalls, st)
		}
	})

	t.Run("ProfileArena_Reset", func(t *testing.T) {
		pages := &mockPageSource{}
		roots := &mockRootProvider{}
		h := NewHeap(ProfileArena, pages, roots)

		for range 40 {
			p := h.AllocNoScan(512, true)
			if p == nil {
				t.Fatal("ProfileArena alloc returned nil")
			}
			*(*uint64)(p) = 0xCAFEBABE
		}
		h.TriggerGC(true)

		var stBefore MemStats
		h.ReadMemStats(&stBefore)
		if stBefore.NumGC != 0 || roots.stwCount != 0 {
			t.Fatalf("ProfileArena TriggerGC should be no-op: NumGC=%d stw=%d", stBefore.NumGC, roots.stwCount)
		}
		if pages.allocCalls < 2 || stBefore.HeapAlloc < 20*1024 {
			t.Fatalf("expected multi-chunk arena allocation: allocCalls=%d stats=%+v", pages.allocCalls, stBefore)
		}

		h.Reset()
		var stAfter MemStats
		h.ReadMemStats(&stAfter)
		if len(pages.slabs) != 0 || pages.freeCalls != pages.allocCalls {
			t.Fatalf("Reset did not return all pages: slabs=%d alloc=%d free=%d",
				len(pages.slabs), pages.allocCalls, pages.freeCalls)
		}
		if stAfter.Alloc != 0 || stAfter.HeapAlloc != 0 || stAfter.HeapInuse != 0 || stAfter.Sys != 0 {
			t.Fatalf("Reset did not clear live stats: %+v", stAfter)
		}
		if stAfter.TotalAlloc != stBefore.TotalAlloc {
			t.Fatalf("Reset should preserve cumulative TotalAlloc: got %d want %d", stAfter.TotalAlloc, stBefore.TotalAlloc)
		}

		// Arena remains usable after Reset.
		if p := h.AllocNoScan(128, true); p == nil {
			t.Fatal("ProfileArena alloc after Reset returned nil")
		}
	})
}

func TestMultiSpanAllSizeClassesAndEdgeCases(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// 1. Allocate across all 32 size classes (both scan and noscan) and verify
	//    alignment, span lookup, and full reclamation.
	var livePtrs []unsafe.Pointer
	for _, sz := range sizeClasses {
		pNo := h.AllocNoScan(sz, true)
		if pNo == nil {
			t.Fatalf("AllocNoScan(%d) returned nil", sz)
		}
		if sz >= 16 && uintptr(pNo)%16 != 0 {
			t.Fatalf("class %dB pointer %v not 16-byte aligned", sz, pNo)
		}
		livePtrs = append(livePtrs, pNo)

		typ := &TypeDesc{Size: sz, PtrData: ptrSize, Bitmap: []byte{0x01}}
		pSc := h.Alloc(sz, typ, true)
		if pSc == nil {
			t.Fatalf("Alloc(%d, scan) returned nil", sz)
		}
		livePtrs = append(livePtrs, pSc)
	}
	for _, p := range livePtrs {
		if _, _, base, ok := h.findObject(p); !ok || base != p {
			t.Fatalf("findObject(%v) failed: base=%v ok=%v", p, base, ok)
		}
	}

	// Verify slack tail bytes in class 30 (3072B in 8192B span => 2 slots = 6144B) are rejected.
	p3072 := h.AllocNoScan(3072, true)
	sp3072, _, _, ok := h.findObject(p3072)
	if !ok || sp3072.nelems != 2 {
		t.Fatalf("expected 3072B span with nelems=2, got ok=%v nelems=%d", ok, sp3072.nelems)
	}
	slackPtr := unsafe.Add(sp3072.base, 2*3072)
	if _, _, _, ok := h.findObject(slackPtr); ok {
		t.Fatalf("findObject unexpectedly accepted slack tail pointer %v", slackPtr)
	}

	// 2. Fill an entire 1024-slot 8B span plus spillover into a 2nd span,
	//    root every even slot, sweep odd slots, then refill.
	const count8 = 1100
	ptrs8 := make([]unsafe.Pointer, count8)
	for i := range count8 {
		p := h.AllocNoScan(8, true)
		if p == nil {
			t.Fatalf("8B alloc #%d returned nil", i)
		}
		*(*uint64)(p) = uint64(i + 1)
		ptrs8[i] = p
	}
	// Root even indices via a global root slice backing array.
	evenRoots := make([]unsafe.Pointer, 0, count8/2)
	for i := 0; i < count8; i += 2 {
		evenRoots = append(evenRoots, ptrs8[i])
	}
	rootBitmap := make([]byte, (len(evenRoots)+7)/8)
	for i := range len(evenRoots) {
		rootBitmap[i/8] |= 1 << (uint(i) % 8)
	}
	roots.globals = []globalRoot{{
		base:    unsafe.Pointer(&evenRoots[0]),
		ptrData: uintptr(len(evenRoots)) * ptrSize,
		bitmap:  rootBitmap,
	}}
	h.TriggerGC(true)
	for i := range count8 {
		_, _, _, alive := h.findObject(ptrs8[i])
		if i%2 == 0 {
			if !alive || *(*uint64)(ptrs8[i]) != uint64(i+1) {
				t.Fatalf("even 8B object #%d lost or corrupted", i)
			}
		} else if alive {
			t.Fatalf("odd 8B object #%d was not collected", i)
		}
	}
	// Reallocate 550 8B objects into the freed odd slots without needing extra spans.
	pagesBeforeRefill := pages.allocCalls
	for range count8 / 2 {
		if h.AllocNoScan(8, true) == nil {
			t.Fatal("refill 8B alloc failed")
		}
	}
	if pages.allocCalls != pagesBeforeRefill {
		t.Fatalf("expected freed odd slots to satisfy refill, got %d new AllocPages", pages.allocCalls-pagesBeforeRefill)
	}

	// 3. Large scan object (> 4096 B) keeps referenced small child alive, and
	//    finalizer replacement + cleanup-waits-for-finalizer semantics hold.
	roots.globals = nil
	h.TriggerGC(true)

	largeScanTyp := &TypeDesc{Size: 16384, PtrData: ptrSize, Bitmap: []byte{0x01}}
	bigScan := h.Alloc(10000, largeScanTyp, true)
	bigChild := h.AllocNoScan(64, true)
	*(*uint64)(bigChild) = 0x1122334455667788
	*(*unsafe.Pointer)(bigScan) = bigChild

	var fin1Runs, fin2Runs, cleanupRuns int
	cbFin1 := func(unsafe.Pointer) { fin1Runs++ }
	cbFin2 := func(obj unsafe.Pointer) {
		fin2Runs++
		child := *(*unsafe.Pointer)(obj)
		if *(*uint64)(child) != 0x1122334455667788 {
			t.Errorf("large scan child corrupted during finalizer")
		}
	}
	cbCleanup := func(unsafe.Pointer) { cleanupRuns++ }

	h.SetFinalizer(bigScan, unsafe.Pointer(&cbFin1))
	h.SetFinalizer(bigScan, unsafe.Pointer(&cbFin2)) // replaces cbFin1
	h.AddCleanup(bigScan, unsafe.Pointer(&cbCleanup), nil)

	// Cycle 1: cbFin2 resurrects bigScan + bigChild; cbFin1 does not run;
	// cleanup waits because bigScan was resurrected.
	h.TriggerGC(true)
	if fin1Runs != 0 || fin2Runs != 1 || cleanupRuns != 0 {
		t.Fatalf("after cycle 1: fin1=%d fin2=%d cleanup=%d, want (0,1,0)", fin1Runs, fin2Runs, cleanupRuns)
	}
	// Cycle 2: bigScan is swept and cleanup fires now.
	h.TriggerGC(true)
	if fin1Runs != 0 || fin2Runs != 1 || cleanupRuns != 1 {
		t.Fatalf("after cycle 2: fin1=%d fin2=%d cleanup=%d, want (0,1,1)", fin1Runs, fin2Runs, cleanupRuns)
	}

	// 4. Bounded idleLarge cache evicts via FreePages once > maxIdleLargeBytes (8 MiB).
	hCap := NewHeap(ProfilePrecise, &mockPageSource{}, nil)
	hCap.SetGCPercent(-1)
	capPages := hCap.pages.(*mockPageSource)
	// Allocate 3 x 3 MiB (9 MiB > 8 MiB cap), then sweep all 3.
	for range 3 {
		if hCap.AllocNoScan(3*1024*1024, false) == nil {
			t.Fatal("3 MiB large alloc failed")
		}
	}
	hCap.TriggerGC(true)
	if capPages.freeCalls == 0 {
		t.Fatalf("expected idleLarge cache overflow (> 8 MiB) to call FreePages")
	}
	var st MemStats
	hCap.ReadMemStats(&st)
	if st.HeapIdle > uint64(maxIdleLargeBytes) {
		t.Fatalf("HeapIdle (%d) exceeded maxIdleLargeBytes (%d)", st.HeapIdle, maxIdleLargeBytes)
	}
	assertMemStatsInvariants(t, st)
}
