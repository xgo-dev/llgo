package gc

import (
	"errors"
	"testing"
	"unsafe"
)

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
