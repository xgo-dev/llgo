//go:build llgo && !wasm && !windows

package callbackleaf

import (
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

//llgo:cdecl
type u64Cb func(x uint64) uint64

//llgo:cdecl
type ptrCb func(p *int32) int32

//go:linkname cSetInner C.cb_leaf_set_inner
func cSetInner(cb u64Cb)

//go:linkname cLeafStep C.cb_leaf_step
func cLeafStep(x uint64) uint64

//go:linkname cRunLoop C.cb_leaf_run_loop
func cRunLoop(cb u64Cb, seed uint64, iters int32) uint64

//go:linkname cReenterInner C.cb_leaf_reenter_inner
func cReenterInner(x uint64) uint64

//go:linkname cTouchPtr C.cb_leaf_touch_ptr
func cTouchPtr(p *int32) int32

//go:linkname cRunPtr C.cb_leaf_run_ptr
func cRunPtr(cb ptrCb, p *int32) int32

func leafReentryCb(x uint64) uint64 {
	return cLeafStep((x + 3) ^ (x >> 7))
}

func leafThroughReenterCb(x uint64) uint64 {
	return cReenterInner(x + 10)
}

func leafPtrCb(p *int32) int32 {
	v := *p + 2
	return cTouchPtr(&v)
}

func innerGCAndPanicCb(x uint64) uint64 {
	// Allocate on Go heap and force STW GC inside nested C->Go->C->Go callback.
	buf := make([]byte, 4096)
	buf[0] = byte(x)
	runtime.GC()
	if x == 100 {
		panic("nested-zero-guard-reentry-panic")
	}
	return x + uint64(buf[0]) + 1000
}

func TestCCallbackLeafCCallReentryAndGCStress(t *testing.T) {
	// 1. Direct leaf C-call fast path correctness.
	got := cRunLoop(leafReentryCb, 12345, 500)
	want := uint64(12345)
	for range 500 {
		t1 := (want + 3) ^ (want >> 7)
		want = (t1 ^ 0x9e3779b97f4a7c15) + 17
	}
	if got != want {
		t.Fatalf("leafReentryCb loop = %#x, want %#x", got, want)
	}

	// 2. Concurrent STW GC stress while multiple goroutines execute zero-guard
	//    leaf C-call callbacks and rooted pointer C callbacks.
	var stop atomic.Bool
	var gcWG sync.WaitGroup
	var workerWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for !stop.Load() {
			sink := make([][]byte, 64)
			for i := range sink {
				sink[i] = make([]byte, 512)
			}
			runtime.GC()
		}
	}()

	for g := range 4 {
		workerWG.Add(1)
		go func(id int) {
			defer workerWG.Done()
			for iter := range 200 {
				seed := uint64(id*1000 + iter)
				r := cRunLoop(leafReentryCb, seed, 32)
				exp := seed
				for range 32 {
					t1 := (exp + 3) ^ (exp >> 7)
					exp = (t1 ^ 0x9e3779b97f4a7c15) + 17
				}
				if r != exp {
					t.Errorf("goroutine %d iter %d: got %#x, want %#x", id, iter, r, exp)
					return
				}
				boxed := new(int32)
				*boxed = int32(id*10 + iter)
				pr := cRunPtr(leafPtrCb, boxed)
				if wantP := (*boxed+2)*3 + 5; pr != wantP {
					t.Errorf("leafPtrCb(%d) = %d, want %d", *boxed, pr, wantP)
					return
				}
			}
		}(g)
	}
	workerWG.Wait()
	stop.Store(true)
	gcWG.Wait()
}

func TestCCallbackLeafCCallNestedGCAndPanicUnwind(t *testing.T) {
	cSetInner(innerGCAndPanicCb)
	defer cSetInner(nil)

	// Normal return through C -> zero-guard Go cb -> opaque C -> allocating+GC Go cb.
	got := cRunLoop(leafThroughReenterCb, 5, 1)
	// x=5 -> leafThroughReenterCb passes 15 -> cReenterInner passes 16 -> 16+16+1000=1032
	if got != 1032 {
		t.Fatalf("nested reentry normal return = %d, want 1032", got)
	}

	// Panic inside inner Go callback must unwind cleanly through opaque C AND
	// the zero-guard leafThroughReenterCb trampoline back to recover().
	var rec any
	func() {
		defer func() { rec = recover() }()
		// 89 + 10 + 1 == 100 triggers sentinel panic in innerGCAndPanicCb.
		_ = cRunLoop(leafThroughReenterCb, 89, 1)
	}()
	if rec != "nested-zero-guard-reentry-panic" {
		t.Fatalf("nested panic recovered = %v, want nested-zero-guard-reentry-panic", rec)
	}

	// Cold nil-pointer trap inside zero-guard leafPtrCb must also recover cleanly.
	var nilRec any
	func() {
		defer func() { nilRec = recover() }()
		_ = cRunPtr(leafPtrCb, nil)
	}()
	errVal, ok := nilRec.(error)
	if !ok || !strings.Contains(errVal.Error(), "nil pointer dereference") {
		t.Fatalf("nil deref recovered = %T %v, want nil pointer dereference error", nilRec, nilRec)
	}
}

//go:noinline
func expF32Folded(x float32) float32 {
	return float32(math.Exp(float64(x)))
}

//go:noinline
func expF32Reference(x float32) float32 {
	d := math.Exp(float64(x))
	// Keep d used twice so reference does not fold to __llgo.exp.f32.
	if d < -1 {
		return 0
	}
	return float32(d)
}

func TestExpF32ExactBitParity(t *testing.T) {
	specials := []float32{
		0, float32(math.Copysign(0, -1)),
		1, -1, 0.5, -0.5,
		float32(math.Ln2), -float32(math.Ln2),
		float32(math.Inf(1)), float32(math.Inf(-1)),
		float32(math.NaN()),
		88.72283, 88.72284, 89.0, 100.0,
		-87.33654, -103.27893, -103.97208, -104.0, -200.0,
		math.SmallestNonzeroFloat32, -math.SmallestNonzeroFloat32,
		math.MaxFloat32, -math.MaxFloat32,
	}
	for _, x := range specials {
		got := expF32Folded(x)
		want := expF32Reference(x)
		if math.Float32bits(got) != math.Float32bits(want) {
			t.Fatalf("expF32Folded(%g / %#08x): got bits %#08x (%g), want %#08x (%g)",
				x, math.Float32bits(x), math.Float32bits(got), got, math.Float32bits(want), want)
		}
	}
	// Verify exact bit-level quieting parity for signaling NaNs and payload qNaNs.
	nanBits := []uint32{
		0x7f800001, // positive signaling NaN -> quiet 0x7fc00001
		0xff800001, // negative signaling NaN -> quiet 0xffc00001
		0x7fbfffff, // signaling NaN max payload -> quiet 0x7fffffff
		0x7fc00001, // positive quiet NaN
		0xffc00001, // negative quiet NaN
		0x7fffffff, // max quiet NaN
	}
	for _, bits := range nanBits {
		x := math.Float32frombits(bits)
		got := math.Float32bits(expF32Folded(x))
		want := math.Float32bits(expF32Reference(x))
		if got != want {
			t.Fatalf("expF32Folded(NaN %#08x): got bits %#08x, want %#08x", bits, got, want)
		}
	}
	// Sweep dense grid across active range [-105, 90].
	for i := -10500; i <= 9000; i++ {
		x := float32(i) * 0.01
		got := expF32Folded(x)
		want := expF32Reference(x)
		if math.Float32bits(got) != math.Float32bits(want) {
			t.Fatalf("expF32Folded(%g): got bits %#08x, want %#08x",
				x, math.Float32bits(got), math.Float32bits(want))
		}
	}
}

//go:noinline
func asciiUpperCountHeaderDiv(buf []byte) int {
	changed := 0
	for i := 0; 1/(i-1) != 999999999 && i < len(buf); i++ {
		c := buf[i]
		if c >= 'a' && c <= 'z' {
			buf[i] = c - 32
			changed++
		}
	}
	return changed
}

//go:noinline
func asciiUpperCount(buf []byte) int {
	changed := 0
	for i := range buf {
		c := buf[i]
		if c >= 'a' && c <= 'z' {
			buf[i] = c - 32
			changed++
		}
	}
	return changed
}

func TestCountRedStripMineBoundaries(t *testing.T) {
	// Verify trapping operations in a loop header still panic at the exact iteration.
	var divRec any
	func() {
		defer func() { divRec = recover() }()
		buf := []byte("abcd")
		_ = asciiUpperCountHeaderDiv(buf)
	}()
	if divRec == nil {
		t.Fatal("expected divide-by-zero panic in loop header at i == 1")
	}

	// Test lengths spanning 0, <224, ==224, 225, 448, 449, and >1000 to verify
	// chunked uint8 accumulation never overflows or loses boundary elements.
	for _, n := range []int{0, 1, 15, 16, 31, 32, 223, 224, 225, 255, 256, 447, 448, 449, 1025} {
		buf := make([]byte, n)
		wantChanged := 0
		for i := range buf {
			if i%3 != 0 {
				buf[i] = byte('a' + (i % 26))
				wantChanged++
			} else {
				buf[i] = byte('0' + (i % 10))
			}
		}
		got := asciiUpperCount(buf)
		if got != wantChanged {
			t.Fatalf("n=%d: asciiUpperCount = %d, want %d", n, got, wantChanged)
		}
		for i, c := range buf {
			if i%3 != 0 {
				wantC := byte('A' + (i % 26))
				if c != wantC {
					t.Fatalf("n=%d idx=%d: got %q, want %q", n, i, c, wantC)
				}
			}
		}
	}
}
