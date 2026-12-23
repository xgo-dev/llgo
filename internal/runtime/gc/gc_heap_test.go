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

func TestCyclicGraphInteriorPointersAndSlotReuse(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// Node layout: { next unsafe.Pointer, payload unsafe.Pointer, tag uint64 }
	type node struct {
		next    unsafe.Pointer
		payload unsafe.Pointer
		tag     uint64
	}
	nodeTyp := &TypeDesc{
		Size:    unsafe.Sizeof(node{}),
		PtrData: 2 * ptrSize,
		Bitmap:  []byte{0x03}, // word 0 (next) + word 1 (payload)
	}

	allocNode := func(tag uint64) *node {
		p := h.Alloc(unsafe.Sizeof(node{}), nodeTyp, true)
		n := (*node)(p)
		n.tag = tag
		return n
	}

	// Live cycle: A -> B -> C -> A, with noscan payload attached to B.
	a := allocNode(1)
	b := allocNode(2)
	c := allocNode(3)
	payload := h.AllocNoScan(64, true)
	*(*uint64)(payload) = 0xDEADBEEF12345678
	a.next = unsafe.Pointer(b)
	b.next = unsafe.Pointer(c)
	b.payload = payload
	c.next = unsafe.Pointer(a)

	// Unreachable cycle: X -> Y -> X.
	x := allocNode(10)
	y := allocNode(11)
	x.next = unsafe.Pointer(y)
	y.next = unsafe.Pointer(x)

	// Root A ONLY via an interior pointer to a.tag (not base of a!).
	interiorRoot := unsafe.Pointer(&a.tag)
	roots.globals = []globalRoot{{
		base:    unsafe.Pointer(&interiorRoot),
		ptrData: ptrSize,
		bitmap:  []byte{0x01},
	}}

	h.TriggerGC(true)

	// Live cycle + payload survive.
	for _, live := range []unsafe.Pointer{unsafe.Pointer(a), unsafe.Pointer(b), unsafe.Pointer(c), payload} {
		if _, _, _, ok := h.findObject(live); !ok {
			t.Fatalf("expected live object %v to survive interior-rooted cycle GC", live)
		}
	}
	if *(*uint64)(payload) != 0xDEADBEEF12345678 || a.tag != 1 || b.tag != 2 || c.tag != 3 {
		t.Fatal("live cycle contents corrupted")
	}
	// Dead cycle collected.
	for _, dead := range []unsafe.Pointer{unsafe.Pointer(x), unsafe.Pointer(y)} {
		if _, _, _, ok := h.findObject(dead); ok {
			t.Fatalf("expected unreachable cycle object %v to be collected", dead)
		}
	}

	// Drop interior root and verify the entire cycle and payload are reclaimed.
	interiorRoot = nil
	h.TriggerGC(true)

	var st MemStats
	h.ReadMemStats(&st)
	if st.HeapAlloc != 0 || st.HeapInuse != 0 || st.HeapIdle == 0 {
		t.Fatalf("expected full reclamation after unrooting cycle, got stats=%+v", st)
	}
	assertMemStatsInvariants(t, st)

	// Reallocating reuses idleSmall spans without calling AllocPages again.
	pagesBefore := pages.allocCalls
	_ = allocNode(99)
	if pages.allocCalls != pagesBefore {
		t.Fatalf("expected idleSmall span reuse, got %d new AllocPages calls", pages.allocCalls-pagesBefore)
	}
}

func TestShadowFrameAndCoroFrameRootScanning(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	objA := h.AllocNoScan(32, true)
	objB := h.AllocNoScan(32, true)
	objC := h.AllocNoScan(64, true)
	objD := h.AllocNoScan(32, true)
	objE := h.AllocNoScan(32, true)
	objDead := h.AllocNoScan(32, true)

	// Build a 2-level ShadowFrame chain with inline pointer slots immediately
	// following ShadowFrame (no padding on 32-bit or 64-bit targets).
	type shadowFrame2 struct {
		hdr   ShadowFrame
		slots [2]unsafe.Pointer
	}
	if unsafe.Offsetof(shadowFrame2{}.slots) != unsafe.Sizeof(ShadowFrame{}) {
		t.Fatalf("unexpected padding between ShadowFrame (%d) and inline slots (%d)",
			unsafe.Sizeof(ShadowFrame{}), unsafe.Offsetof(shadowFrame2{}.slots))
	}

	outerSF := shadowFrame2{
		hdr:   ShadowFrame{Prev: nil, NSlots: 2},
		slots: [2]unsafe.Pointer{objA, nil},
	}
	innerSF := shadowFrame2{
		hdr:   ShadowFrame{Prev: &outerSF.hdr, NSlots: 2},
		slots: [2]unsafe.Pointer{objB, unsafe.Add(objC, 24)}, // interior pointer to objC
	}

	// Build a 2-level coroutine frame chain using CoroFrameHeader + spill words.
	// Child frame is allocated on the GC heap; parent frame is on host stack/heap.
	type testCoroFrame struct {
		hdr       CoroFrameHeader
		spillPtr  unsafe.Pointer
		nonPtrInt uintptr // holds raw uintptr(objDead) to prove precise (non-conservative) scanning
	}
	abi := HostCoroFrameABI()
	spillWord := uint(unsafe.Offsetof(testCoroFrame{}.spillPtr) / ptrSize)
	if unsafe.Offsetof(testCoroFrame{}.hdr.Child) != uintptr(abi.ChildOffset) {
		t.Fatalf("Child offset mismatch")
	}
	// Bitmap sets bit 0 (Child @0) and spillWord (spillPtr), omitting Resume/State/Flags/nonPtrInt.
	coroBitmap := make([]byte, (spillWord/8)+1)
	coroBitmap[0] |= 1 << 0
	coroBitmap[spillWord/8] |= 1 << (spillWord % 8)
	coroTyp := &TypeDesc{
		Size:    unsafe.Sizeof(testCoroFrame{}),
		PtrData: unsafe.Offsetof(testCoroFrame{}.spillPtr) + ptrSize,
		Bitmap:  coroBitmap,
	}

	childPtr := h.Alloc(unsafe.Sizeof(testCoroFrame{}), coroTyp, true)
	childCoro := (*testCoroFrame)(childPtr)
	childCoro.hdr.State = 2
	childCoro.spillPtr = objE
	childCoro.nonPtrInt = uintptr(objDead) // fake bit-pattern in non-pointer word!

	parentCoro := testCoroFrame{
		hdr:       CoroFrameHeader{Child: childPtr, State: 1},
		spillPtr:  objD,
		nonPtrInt: uintptr(objDead),
	}

	roots.goroutines = []gRoot{{
		gcFrame:   &innerSF.hdr,
		coroFrame: unsafe.Pointer(&parentCoro),
		coroType:  coroTyp,
	}}

	h.TriggerGC(true)

	for name, p := range map[string]unsafe.Pointer{
		"objA(outerSF)":  objA,
		"objB(innerSF)":  objB,
		"objC(interior)": objC,
		"objD(parent)":   objD,
		"objE(child)":    objE,
		"childCoro":      childPtr,
	} {
		if _, _, _, ok := h.findObject(p); !ok {
			t.Fatalf("expected %s (%v) to survive precise root scan", name, p)
		}
	}
	if _, _, _, ok := h.findObject(objDead); ok {
		t.Fatalf("expected objDead (%v) to be collected despite non-pointer uintptr bit pattern", objDead)
	}
}

func TestHybridWriteBarrierYuasaDijkstraAndRange(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	type box struct {
		next unsafe.Pointer
	}
	boxTyp := &TypeDesc{
		Size:    unsafe.Sizeof(box{}),
		PtrData: ptrSize,
		Bitmap:  []byte{0x01},
	}
	allocBox := func() *box {
		return (*box)(h.Alloc(unsafe.Sizeof(box{}), boxTyp, true))
	}

	// Inactive write barrier simply updates *slot without shading.
	inactiveTarget := h.AllocNoScan(16, true)
	var inactiveSlot unsafe.Pointer
	h.WriteBarrier(&inactiveSlot, inactiveTarget)
	if inactiveSlot != inactiveTarget {
		t.Fatalf("inactive WriteBarrier did not store newVal")
	}

	// Set up objects for concurrent-mark hybrid WB verification:
	// 1. blackRoot is rooted and drained to Black before onFlushWB runs.
	blackRoot := allocBox()
	dijkNew := allocBox()
	dijkChild := h.AllocNoScan(32, true)
	dijkNew.next = dijkChild

	// 2. yuasaSlot is an unrooted slot overwritten with nil during active mark.
	yuasaOld := allocBox()
	yuasaChild := h.AllocNoScan(32, true)
	yuasaOld.next = yuasaChild
	yuasaSlot := unsafe.Pointer(yuasaOld)

	// 3. rangeBuf contains pointers (and unaligned leading byte) scanned via WriteBarrierRange.
	rangeObj0 := h.AllocNoScan(32, true)
	rangeObj1 := h.AllocNoScan(32, true)
	type rangeStruct struct {
		pad  [1]byte
		ptrs [3]unsafe.Pointer
	}
	rs := rangeStruct{ptrs: [3]unsafe.Pointer{rangeObj0, nil, rangeObj1}}

	// 4. bufObj delivered via RootProvider.FlushWriteBarrierBuffers.
	bufObj := allocBox()
	bufChild := h.AllocNoScan(32, true)
	bufObj.next = bufChild
	roots.wbBuf = []unsafe.Pointer{unsafe.Pointer(bufObj)}

	// 5. trulyDead is never touched by roots or write barriers.
	trulyDead := h.AllocNoScan(32, true)

	rootPtr := unsafe.Pointer(blackRoot)
	roots.globals = []globalRoot{{base: unsafe.Pointer(&rootPtr), ptrData: ptrSize, bitmap: []byte{0x01}}}

	// During onFlushWB, blackRoot is ALREADY marked Black and wbActive is true.
	var midAlloc unsafe.Pointer
	roots.onFlushWB = func(emit func(unsafe.Pointer)) {
		if !h.wbActive {
			t.Error("expected wbActive == true during FlushWriteBarrierBuffers")
		}
		// Dijkstra insertion into already-Black object:
		h.WriteBarrier(&blackRoot.next, unsafe.Pointer(dijkNew))
		// Yuasa deletion of pointer from slot:
		h.WriteBarrier(&yuasaSlot, nil)
		// Bulk range barrier starting from a genuinely unaligned address (+1 byte):
		unalignedBase := unsafe.Add(unsafe.Pointer(&rs), 1)
		if uintptr(unalignedBase)&(ptrSize-1) == 0 {
			t.Errorf("expected unaligned base pointer for WriteBarrierRange test")
		}
		h.WriteBarrierRange(unalignedBase, unsafe.Sizeof(rs)-1)
		// Mid-cycle allocation must be Allocate-Black (survives sweep):
		midAlloc = h.AllocNoScan(32, true)
	}

	h.TriggerGC(true)

	if yuasaSlot != nil {
		t.Fatal("Yuasa WriteBarrier did not overwrite slot with nil")
	}
	if blackRoot.next != unsafe.Pointer(dijkNew) {
		t.Fatal("Dijkstra WriteBarrier did not store newVal")
	}

	mustSurvive := map[string]unsafe.Pointer{
		"blackRoot":  unsafe.Pointer(blackRoot),
		"dijkNew":    unsafe.Pointer(dijkNew),
		"dijkChild":  dijkChild,
		"yuasaOld":   unsafe.Pointer(yuasaOld),
		"yuasaChild": yuasaChild,
		"rangeObj0":  rangeObj0,
		"rangeObj1":  rangeObj1,
		"bufObj":     unsafe.Pointer(bufObj),
		"bufChild":   bufChild,
		"midAlloc":   midAlloc,
	}
	for name, p := range mustSurvive {
		if _, _, _, ok := h.findObject(p); !ok {
			t.Fatalf("expected %s (%v) to survive write barrier / allocate-black", name, p)
		}
	}
	if _, _, _, ok := h.findObject(trulyDead); ok {
		t.Fatalf("expected trulyDead (%v) to be collected", trulyDead)
	}
}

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

func TestMultiSpanAllSizeClassesAndEdgeCases(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	// 1. Allocate across all 32 size classes (both scan and noscan) and verify
	//    alignment, binary-search span lookup, and full reclamation.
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

func TestShadowFrameNRangesScanning(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	slotObj := h.AllocNoScan(32, true)
	rangeObj := h.AllocNoScan(64, true)
	*(*uint64)(rangeObj) = 0xAABBCCDDEEFF0011
	deadObj := h.AllocNoScan(32, true)

	type stackStruct struct {
		nonPtr uintptr
		ptr    unsafe.Pointer
	}
	stackVal := stackStruct{
		nonPtr: uintptr(deadObj), // raw non-pointer word must not retain deadObj
		ptr:    rangeObj,
	}
	stackTyp := &TypeDesc{
		Size:    unsafe.Sizeof(stackStruct{}),
		PtrData: unsafe.Sizeof(stackStruct{}),
		Bitmap:  []byte{0x02}, // bit 1 = ptr, bit 0 = nonPtr (clear)
	}

	type shadowFrameSlotAndRange struct {
		hdr    ShadowFrame
		slots  [1]unsafe.Pointer
		ranges [1]RootRange
	}
	if unsafe.Offsetof(shadowFrameSlotAndRange{}.slots) != unsafe.Sizeof(ShadowFrame{}) {
		t.Fatalf("unexpected padding before slots")
	}
	if unsafe.Offsetof(shadowFrameSlotAndRange{}.ranges) != unsafe.Sizeof(ShadowFrame{})+ptrSize {
		t.Fatalf("unexpected padding before ranges")
	}

	sf := shadowFrameSlotAndRange{
		hdr:    ShadowFrame{Prev: nil, NSlots: 1, NRanges: 1},
		slots:  [1]unsafe.Pointer{slotObj},
		ranges: [1]RootRange{{Base: unsafe.Pointer(&stackVal), Type: stackTyp}},
	}
	roots.goroutines = []gRoot{{gcFrame: &sf.hdr}}

	h.TriggerGC(true)

	if _, _, _, ok := h.findObject(slotObj); !ok {
		t.Fatal("slotObj rooted in ShadowFrame.slots was collected")
	}
	if _, _, _, ok := h.findObject(rangeObj); !ok {
		t.Fatal("rangeObj rooted ONLY via ShadowFrame.ranges was collected")
	}
	if *(*uint64)(rangeObj) != 0xAABBCCDDEEFF0011 {
		t.Fatal("rangeObj payload corrupted")
	}
	if _, _, _, ok := h.findObject(deadObj); ok {
		t.Fatal("deadObj was conservatively retained via non-pointer word in RootRange")
	}
}

func TestCoroFrameOversizedPtrDataClamped(t *testing.T) {
	pages := &mockPageSource{}
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, pages, roots)
	h.SetGCPercent(-1)

	liveHostSpill := h.AllocNoScan(32, true)
	liveHeapSpill := h.AllocNoScan(32, true)
	canaryDeadHost := h.AllocNoScan(32, true)
	canaryDeadHeap := h.AllocNoScan(32, true)

	type smallCoro struct {
		hdr   CoroFrameHeader
		spill unsafe.Pointer
	}
	spillWord := uint(unsafe.Offsetof(smallCoro{}.spill) / ptrSize)
	// Oversized all-1s bitmap & PtrData=1024 >> sizeof(smallCoro).
	// Set every word bit beyond spillWord to 1 so any over-read past smallCoro
	// would scan the adjacent neighbor canary pointer and falsely retain it!
	oversizedBitmap := make([]byte, 32)
	for i := range oversizedBitmap {
		oversizedBitmap[i] = 0xFF
	}
	oversizedBitmap[0] = byte(1<<0 | (1 << spillWord) | (^((byte(1) << (spillWord + 1)) - 1)))

	// Case 1: Host-allocated frame with adjacent canary pointer right after it;
	// PtrData > Size must clamp strictly to Size and NOT scan pair.neighbor.
	type hostFramePair struct {
		frame    smallCoro
		neighbor unsafe.Pointer
	}
	hostPair := hostFramePair{
		frame:    smallCoro{spill: liveHostSpill},
		neighbor: canaryDeadHost,
	}
	hostTyp := &TypeDesc{
		Size:    unsafe.Sizeof(smallCoro{}),
		PtrData: 1024, // deliberately oversized!
		Bitmap:  oversizedBitmap,
	}

	// Case 2: Heap-allocated frame with Size == 0 and PtrData > elemSize; place
	// an adjacent slot in the exact same span holding canaryDeadHeap.
	heapTyp := &TypeDesc{
		Size:    0,
		PtrData: 1024, // deliberately oversized!
		Bitmap:  oversizedBitmap,
	}
	heapCoroPtr := h.Alloc(unsafe.Sizeof(smallCoro{}), heapTyp, true)
	(*smallCoro)(heapCoroPtr).spill = liveHeapSpill
	neighborSlot := h.Alloc(unsafe.Sizeof(smallCoro{}), &TypeDesc{Size: unsafe.Sizeof(smallCoro{}), PtrData: ptrSize, Bitmap: []byte{0x01}}, true)
	*(*unsafe.Pointer)(neighborSlot) = canaryDeadHeap

	roots.goroutines = []gRoot{
		{coroFrame: unsafe.Pointer(&hostPair.frame), coroType: hostTyp},
		{coroFrame: heapCoroPtr, coroType: heapTyp},
	}

	// Must not panic, trigger -d=checkptr, or read adjacent neighbor canaries.
	h.TriggerGC(true)

	if _, _, _, ok := h.findObject(liveHostSpill); !ok {
		t.Fatal("liveHostSpill lost during clamped host coroFrame scan")
	}
	if _, _, _, ok := h.findObject(liveHeapSpill); !ok {
		t.Fatal("liveHeapSpill lost during clamped heap coroFrame scan")
	}
	if _, _, _, ok := h.findObject(heapCoroPtr); !ok {
		t.Fatal("heapCoroPtr itself lost during GC")
	}
	if _, _, _, ok := h.findObject(canaryDeadHost); ok {
		t.Fatal("host coroFrame scan over-read past coroType.Size and retained canaryDeadHost")
	}
	if _, _, _, ok := h.findObject(canaryDeadHeap); ok {
		t.Fatal("heap coroFrame scan over-read past span elemSize and retained canaryDeadHeap")
	}
}

// descendingPageSource hands out aligned pages in strictly descending virtual
// address order from a single large contiguous buffer to exercise O(1) span
// registration and multi-page lookup.
type descendingPageSource struct {
	backing []byte
	baseOff uintptr
	cursor  uintptr
}

func newDescendingPageSource(totalBytes uintptr) *descendingPageSource {
	const align = uintptr(pageSize)
	buf := make([]byte, totalBytes+align)
	raw := uintptr(unsafe.Pointer(&buf[0]))
	var off uintptr
	if rem := raw & (align - 1); rem != 0 {
		off = align - rem
	}
	return &descendingPageSource{
		backing: buf,
		baseOff: off,
		cursor:  totalBytes,
	}
}

func (d *descendingPageSource) AllocPages(bytes, align uintptr) (unsafe.Pointer, error) {
	if align < pageSize {
		align = pageSize
	}
	if bytes > d.cursor {
		return nil, errors.New("descendingPageSource: out of space")
	}
	next := (d.cursor - bytes) &^ (align - 1)
	d.cursor = next
	return unsafe.Pointer(&d.backing[d.baseOff+next]), nil
}

func (d *descendingPageSource) FreePages(unsafe.Pointer, uintptr)    {}
func (d *descendingPageSource) AdviseUnused(unsafe.Pointer, uintptr) {}

func TestO1PageSpansDescendingAndMultiPageLarge(t *testing.T) {
	// 2 MiB contiguous descending arena (plenty for 128 small spans + multi-page large spans).
	dp := newDescendingPageSource(2 * 1024 * 1024)
	roots := &mockRootProvider{}
	h := NewHeap(ProfilePrecise, dp, roots)
	h.SetGCPercent(-1)

	// Allocate 128 distinct 8 KiB small spans in strictly descending address order.
	const nSpans = 128
	smallObjs := make([]unsafe.Pointer, nSpans)
	for i := range nSpans {
		// 2 x 4096 B fills one 8 KiB span; retain the first object from each span.
		p := h.AllocNoScan(4096, false)
		_ = h.AllocNoScan(4096, false)
		if p == nil {
			t.Fatalf("descending small alloc #%d failed", i)
		}
		if i > 0 && uintptr(p) >= uintptr(smallObjs[i-1]) {
			t.Fatalf("expected descending addresses: %x >= %x", uintptr(p), uintptr(smallObjs[i-1]))
		}
		smallObjs[i] = p
	}

	// Allocate a 32 KiB multi-page large object (8 x 4 KiB pageSpans entries).
	big := h.AllocNoScan(32*1024, true)
	if big == nil {
		t.Fatal("32 KiB descending large alloc failed")
	}
	// Verify O(1) interior-pointer lookup across every 4 KiB page of the large span.
	for _, off := range []uintptr{0, 4096, 8192, 12288, 20480, 28672, 32*1024 - 1} {
		sp, slot, base, ok := h.findObject(unsafe.Add(big, off))
		if !ok || slot != 0 || base != big || sp.bytes != 32*1024 {
			t.Fatalf("findObject(big+%d) failed: ok=%v slot=%d base=%v", off, ok, slot, base)
		}
	}

	// Root even small spans + big, sweep odd small spans, and verify O(1) swap-remove
	// and pageSpans cleanup.
	kept := make([]unsafe.Pointer, 0, nSpans/2+1)
	kept = append(kept, big)
	for i := 0; i < nSpans; i += 2 {
		kept = append(kept, smallObjs[i])
	}
	bm := make([]byte, (len(kept)+7)/8)
	for i := range len(kept) {
		bm[i/8] |= 1 << (uint(i) % 8)
	}
	roots.globals = []globalRoot{{base: unsafe.Pointer(&kept[0]), ptrData: uintptr(len(kept)) * ptrSize, bitmap: bm}}
	h.TriggerGC(true)

	for i := range nSpans {
		_, _, _, ok := h.findObject(smallObjs[i])
		if i%2 == 0 && !ok {
			t.Fatalf("kept even descending span #%d lost", i)
		}
		if i%2 == 1 && ok {
			t.Fatalf("swept odd descending span #%d still found in pageSpans", i)
		}
	}
	if _, _, base, ok := h.findObject(unsafe.Add(big, 24576)); !ok || base != big {
		t.Fatal("multi-page large span interior lookup failed after sweep")
	}

	// Verify activeSpans indices match every active span's activeIdx.
	for idx, sp := range h.activeSpans {
		if sp.activeIdx != idx {
			t.Fatalf("activeSpans[%d].activeIdx = %d, want %d", idx, sp.activeIdx, idx)
		}
	}
}
