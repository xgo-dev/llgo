//go:build llgo && go1.25 && !wasm && !baremetal && !nogc

package runtimehooks

import (
	"reflect"
	"runtime"
	"testing"
	"unsafe"
	"weak"
)

//go:linkname wbTestBeginMark runtime.rtGCBeginMark
func wbTestBeginMark()

//go:linkname wbTestEndMarkAndSweep runtime.rtGCEndMarkAndSweep
func wbTestEndMarkAndSweep()

//go:linkname wbTestReflectTypedmemclrpartial reflect.typedmemclrpartial
func wbTestReflectTypedmemclrpartial(t unsafe.Pointer, ptr unsafe.Pointer, off, size uintptr)

//go:linkname wbTestMapsTypedmemmove internal/runtime/maps.typedmemmove
func wbTestMapsTypedmemmove(t unsafe.Pointer, dst, src unsafe.Pointer)

//go:linkname wbTestChanRecv runtime.chanrecv
func wbTestChanRecv(chRaw, val unsafe.Pointer, block bool) (selected, received bool)

type wbMarkNode struct {
	id   int
	next *wbMarkNode
	pad  [6]uintptr // >= 64B so nodes never share a 16B tiny-alloc block
}

type wbPartialBox struct {
	before uintptr
	p0     *wbMarkNode
	p1     *wbMarkNode
	after  uintptr
	tail   *wbMarkNode
}

type wbPairBox struct {
	a   *wbMarkNode
	b   *wbMarkNode
	tag uintptr
}

type wbWideChanElem struct {
	a   *wbMarkNode
	b   *wbMarkNode
	tag uintptr
}

//go:noinline
func wbABITypeOf(v any) unsafe.Pointer {
	return (*[2]unsafe.Pointer)(unsafe.Pointer(&v))[0]
}

//go:noinline
func wbAllocWhiteNode(id int) (weak.Pointer[wbMarkNode], uintptr) {
	n := &wbMarkNode{id: id}
	wp := weak.Make(n)
	raw := uintptr(unsafe.Pointer(n))
	return wp, raw
}

//go:noinline
func wbRawStorePtr(slot **wbMarkNode, raw uintptr) {
	*(*uintptr)(unsafe.Pointer(slot)) = raw
}

//go:noinline
func wbRawClearPtr(slot **wbMarkNode) {
	*(*uintptr)(unsafe.Pointer(slot)) = 0
}

//go:noinline
func wbCheckSurvives(t *testing.T, label string, wp weak.Pointer[wbMarkNode], wantAlive bool) {
	t.Helper()
	gotAlive := wp.Value() != nil
	if gotAlive != wantAlive {
		t.Fatalf("%s: weak.Pointer alive=%v, want %v", label, gotAlive, wantAlive)
	}
}

// TestRuntimeWriteBarriersDuringActiveMark deterministically opens the runtime
// mark window via rtGCBeginMark/rtGCEndMarkAndSweep so every bulk reflect,
// map, and channel write-barrier branch executes while marking is active.
func TestRuntimeWriteBarriersDuringActiveMark(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)
	runtime.GC()

	// 1. Negative control: raw uintptr store/clear without a write barrier must
	//    leave a white node unmarked so rtGCEndMarkAndSweep reclaims it.
	t.Run("NegativeControl_RawUnsafeNoWB", func(t *testing.T) {
		slot := new(*wbMarkNode)
		wp, raw := wbAllocWhiteNode(101)
		wbTestBeginMark()
		wbRawStorePtr(slot, raw)
		wbRawClearPtr(slot)
		wbTestEndMarkAndSweep()
		wbCheckSurvives(t, "raw unsafe no-WB control", wp, false)
	})

	// 2. reflect.Copy exercises reflect.typedslicecopy pre-WB (Yuasa on
	//    overwritten dst) and post-WB (Dijkstra on copied src).
	t.Run("ReflectSliceCopy_PreAndPostWB", func(t *testing.T) {
		dst := make([]*wbMarkNode, 2)
		src := make([]*wbMarkNode, 2)
		wpDstOld, rawDstOld := wbAllocWhiteNode(201)
		wpSrcNew, rawSrcNew := wbAllocWhiteNode(202)
		wbTestBeginMark()
		wbRawStorePtr(&dst[0], rawDstOld)
		wbRawStorePtr(&src[1], rawSrcNew)
		if n := reflect.Copy(reflect.ValueOf(dst), reflect.ValueOf(src)); n != 2 {
			wbTestEndMarkAndSweep()
			t.Fatalf("reflect.Copy = %d, want 2", n)
		}
		// Wipe both slices with raw stores so survival depends solely on WB shading.
		wbRawClearPtr(&dst[0])
		wbRawClearPtr(&dst[1])
		wbRawClearPtr(&src[0])
		wbRawClearPtr(&src[1])
		wbTestEndMarkAndSweep()
		wbCheckSurvives(t, "reflect.Copy overwritten dst (Yuasa)", wpDstOld, true)
		wbCheckSurvives(t, "reflect.Copy copied src (Dijkstra)", wpSrcNew, true)
	})

	// 3. reflect.Value.Clear on a pointer slice exercises reflect.typedarrayclear.
	t.Run("ReflectArrayClear_ValueClear", func(t *testing.T) {
		s := make([]*wbMarkNode, 4)
		wp0, raw0 := wbAllocWhiteNode(301)
		wp3, raw3 := wbAllocWhiteNode(302)
		wbTestBeginMark()
		wbRawStorePtr(&s[0], raw0)
		wbRawStorePtr(&s[3], raw3)
		reflect.ValueOf(s).Clear()
		wbTestEndMarkAndSweep()
		if s[0] != nil || s[3] != nil {
			t.Fatalf("reflect.Value.Clear did not zero slice elements: s[0]=%v s[3]=%v", s[0], s[3])
		}
		wbCheckSurvives(t, "reflect.Value.Clear s[0]", wp0, true)
		wbCheckSurvives(t, "reflect.Value.Clear s[3]", wp3, true)
	})

	// 4. reflect.typedmemclrpartial with nonzero off must NOT double-apply off:
	//    it must shade and clear strictly [ptr, ptr+size), leaving adjacent
	//    sentinels intact and NOT shading an untouched white pointer past ptr+size.
	t.Run("ReflectTypedmemclrpartial_BoundsAndWB", func(t *testing.T) {
		const (
			beforeSentinel = uintptr(0x1122334455667788)
			afterSentinel  = uintptr(0x8877665544332211)
		)
		box := &wbPartialBox{
			before: beforeSentinel,
			after:  afterSentinel,
		}
		typ := wbABITypeOf(*box)
		off := unsafe.Offsetof(box.p0)
		if off == 0 {
			t.Fatal("expected nonzero offset for box.p0")
		}
		clearSize := unsafe.Sizeof(box.p0) + unsafe.Sizeof(box.p1)

		wp0, raw0 := wbAllocWhiteNode(401)
		wp1, raw1 := wbAllocWhiteNode(402)
		wpTail, rawTail := wbAllocWhiteNode(403)
		wbTestBeginMark()
		wbRawStorePtr(&box.p0, raw0)
		wbRawStorePtr(&box.p1, raw1)
		wbRawStorePtr(&box.tail, rawTail)
		// Go ABI contract: ptr already points off bytes into box.
		wbTestReflectTypedmemclrpartial(typ, unsafe.Add(unsafe.Pointer(box), off), off, clearSize)
		// Clear box.tail without a barrier so wpTail only survives on range overshoot.
		wbRawClearPtr(&box.tail)
		wbTestEndMarkAndSweep()

		if box.before != beforeSentinel {
			t.Fatalf("before sentinel clobbered: got %#x, want %#x", box.before, beforeSentinel)
		}
		if box.after != afterSentinel {
			t.Fatalf("after sentinel clobbered (double-offset bug): got %#x, want %#x", box.after, afterSentinel)
		}
		if box.p0 != nil || box.p1 != nil {
			t.Fatalf("partial range not cleared: p0=%v p1=%v", box.p0, box.p1)
		}
		wbCheckSurvives(t, "typedmemclrpartial p0", wp0, true)
		wbCheckSurvives(t, "typedmemclrpartial p1", wp1, true)
		wbCheckSurvives(t, "typedmemclrpartial untouched tail", wpTail, false)
	})

	// 5. internal/runtime/maps.typedmemmove must run both pre-WB and post-WB.
	t.Run("MapsTypedmemmove_PreAndPostWB", func(t *testing.T) {
		dst := &wbPairBox{}
		src := &wbPairBox{}
		typ := wbABITypeOf(*dst)
		wpOld, rawOld := wbAllocWhiteNode(501)
		wpNew, rawNew := wbAllocWhiteNode(502)
		wbTestBeginMark()
		wbRawStorePtr(&dst.a, rawOld)
		wbRawStorePtr(&src.b, rawNew)
		wbTestMapsTypedmemmove(typ, unsafe.Pointer(dst), unsafe.Pointer(src))
		wbRawClearPtr(&dst.a)
		wbRawClearPtr(&dst.b)
		wbRawClearPtr(&src.a)
		wbRawClearPtr(&src.b)
		wbTestEndMarkAndSweep()
		wbCheckSurvives(t, "maps.typedmemmove overwritten dst (Yuasa)", wpOld, true)
		wbCheckSurvives(t, "maps.typedmemmove copied src (Dijkstra)", wpNew, true)
	})

	// 6. Channel send (Dijkstra) and direct runtime.chanrecv (Yuasa on
	//    overwritten dst) for both 8-byte pointer elements (chanCopyElem8 /
	//    chanZeroElem8) and multi-word pointer structs (chanCopyElem / chanZeroElem).
	t.Run("ChanSend_8BAndWideStructWB", func(t *testing.T) {
		ch8 := make(chan *wbMarkNode, 2)
		chWide := make(chan wbWideChanElem, 2)
		src8 := new(*wbMarkNode)
		srcWide := &wbWideChanElem{tag: 77}

		wp8, raw8 := wbAllocWhiteNode(601)
		wpWideA, rawWideA := wbAllocWhiteNode(602)
		wpWideB, rawWideB := wbAllocWhiteNode(603)

		wbTestBeginMark()
		// ch8 and chWide were already scanned empty during wbTestBeginMark, so
		// their buffers are black; survival depends strictly on chansend WB.
		wbRawStorePtr(src8, raw8)
		ch8 <- *src8
		wbRawClearPtr(src8)

		wbRawStorePtr(&srcWide.a, rawWideA)
		wbRawStorePtr(&srcWide.b, rawWideB)
		chWide <- *srcWide
		wbRawClearPtr(&srcWide.a)
		wbRawClearPtr(&srcWide.b)
		wbTestEndMarkAndSweep()

		if got := <-ch8; got == nil || got.id != 601 {
			t.Fatalf("8B chan recv after mark = %#v, want id=601", got)
		}
		if gotWide := <-chWide; gotWide.tag != 77 || gotWide.a == nil || gotWide.a.id != 602 || gotWide.b == nil || gotWide.b.id != 603 {
			t.Fatalf("wide chan recv after mark = %#v, want tag=77 a=602 b=603", gotWide)
		}
		wbCheckSurvives(t, "8B pointer chansend WB", wp8, true)
		wbCheckSurvives(t, "wide struct chansend field a WB", wpWideA, true)
		wbCheckSurvives(t, "wide struct chansend field b WB", wpWideB, true)
	})

	t.Run("ChanRecv_8BAndWideStructYuasaWB", func(t *testing.T) {
		ch8 := make(chan *wbMarkNode, 1)
		chWide := make(chan wbWideChanElem, 1)
		// Pre-populate zero values before mark begins so chanrecv overwrites
		// white destination pointers with nil without any compiler-emitted WB.
		ch8 <- nil
		chWide <- wbWideChanElem{tag: 88}

		dst8 := new(*wbMarkNode)
		dstWide := &wbWideChanElem{}
		ch8Ptr := unsafe.Pointer(reflect.ValueOf(ch8).Pointer())
		chWidePtr := unsafe.Pointer(reflect.ValueOf(chWide).Pointer())

		wpDst8, rawDst8 := wbAllocWhiteNode(611)
		wpDstWideA, rawDstWideA := wbAllocWhiteNode(612)
		wpDstWideB, rawDstWideB := wbAllocWhiteNode(613)

		wbTestBeginMark()
		wbRawStorePtr(dst8, rawDst8)
		sel8, ok8 := wbTestChanRecv(ch8Ptr, unsafe.Pointer(dst8), true)
		wbRawClearPtr(dst8)

		wbRawStorePtr(&dstWide.a, rawDstWideA)
		wbRawStorePtr(&dstWide.b, rawDstWideB)
		selW, okW := wbTestChanRecv(chWidePtr, unsafe.Pointer(dstWide), true)
		wbRawClearPtr(&dstWide.a)
		wbRawClearPtr(&dstWide.b)
		wbTestEndMarkAndSweep()

		if !sel8 || !ok8 || *dst8 != nil {
			t.Fatalf("8B chanrecv = (%v,%v) *dst8=%v", sel8, ok8, *dst8)
		}
		if !selW || !okW || dstWide.tag != 88 || dstWide.a != nil || dstWide.b != nil {
			t.Fatalf("wide chanrecv = (%v,%v) dstWide=%#v", selW, okW, *dstWide)
		}
		wbCheckSurvives(t, "8B chanrecv overwritten dst (Yuasa)", wpDst8, true)
		wbCheckSurvives(t, "wide chanrecv overwritten dst.a (Yuasa)", wpDstWideA, true)
		wbCheckSurvives(t, "wide chanrecv overwritten dst.b (Yuasa)", wpDstWideB, true)
	})
}
