//go:build llgo && !wasm && !windows

package syntax_test

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

//llgo:cdecl
type qsortCmp func(a, b unsafe.Pointer) int32

//go:linkname cQsort C.qsort
func cQsort(base unsafe.Pointer, num, size uintptr, cmp qsortCmp)

//go:linkname syntaxCallCmpPair C.syntax_call_cmp_pair
func syntaxCallCmpPair(cmp qsortCmp, a, b unsafe.Pointer) int32

//go:linkname syntaxCallCmpOnPthread C.syntax_call_cmp_on_pthread
func syntaxCallCmpOnPthread(cmp qsortCmp, a, b unsafe.Pointer) int32

func myInt32Cmp(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func cmpInt32Helper(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func myHelperCallingCmp(a, b unsafe.Pointer) int32 {
	return cmpInt32Helper(a, b)
}

var qsortSinkPtr *int32
var qsortChan chan int32

func complexAllocGCCmp(a, b unsafe.Pointer) int32 {
	box := new([4]int32)
	box[0] = *(*int32)(a)
	box[1] = *(*int32)(b)
	qsortSinkPtr = &box[0]
	runtime.GC()
	return box[0] - box[1]
}

func complexPanicCmp(a, b unsafe.Pointer) int32 {
	va, vb := *(*int32)(a), *(*int32)(b)
	if va == -777 || vb == -777 {
		panic("qsort-sentinel-panic")
	}
	return va - vb
}

func complexSuspendCmp(a, b unsafe.Pointer) int32 {
	delta := <-qsortChan
	return *(*int32)(a) - *(*int32)(b) + delta
}

func nestedReentryCmp(a, b unsafe.Pointer) int32 {
	// Nested Go->C->Go->C->Go reentry (allocating inner callback) must not fail-fast.
	return syntaxCallCmpPair(func(x, y unsafe.Pointer) int32 {
		tmp := new(int32)
		*tmp = *(*int32)(x) - *(*int32)(y)
		qsortSinkPtr = tmp
		return *tmp
	}, a, b)
}

func TestCQsortImplicitNonCastCallbacks(t *testing.T) {
	input := []int32{42, -7, 19, 0, 100, -3, 5, 19, 1, -100}
	want := slices.Clone(input)
	slices.Sort(want)

	// 1. Implicit non-cast anonymous non-capturing function literal.
	a := slices.Clone(input)
	cQsort(unsafe.Pointer(&a[0]), uintptr(len(a)), unsafe.Sizeof(int32(0)), func(x, y unsafe.Pointer) int32 {
		return *(*int32)(x) - *(*int32)(y)
	})
	if !slices.Equal(a, want) {
		t.Fatalf("anonymous non-cast qsort = %v, want %v", a, want)
	}

	// 2. Implicit non-cast top-level named Go function.
	b := slices.Clone(input)
	cQsort(unsafe.Pointer(&b[0]), uintptr(len(b)), unsafe.Sizeof(int32(0)), myInt32Cmp)
	if !slices.Equal(b, want) {
		t.Fatalf("named non-cast qsort = %v, want %v", b, want)
	}

	// 3. Pure-leaf callback calling a pure-leaf Go helper.
	c := slices.Clone(input)
	cQsort(unsafe.Pointer(&c[0]), uintptr(len(c)), unsafe.Sizeof(int32(0)), myHelperCallingCmp)
	if !slices.Equal(c, want) {
		t.Fatalf("helper-calling qsort = %v, want %v", c, want)
	}

	// 4. Direct Go call to //export function must not trigger nonblocking fail-fast.
	if got := LlgoSyntaxCdeclAdd10(32); got != 42 {
		t.Fatalf("direct Go call to //export = %d, want 42", got)
	}
}

func TestCQsortPureLeafNilDerefRecoversAcrossC(t *testing.T) {
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		var x int32 = 10
		_ = syntaxCallCmpPair(myInt32Cmp, nil, unsafe.Pointer(&x))
	}()
	if recovered == nil {
		t.Fatal("expected nil-pointer panic when C passes NULL to pure-leaf comparator")
	}
	errVal, ok := recovered.(error)
	if !ok || !strings.Contains(errVal.Error(), "nil pointer dereference") {
		t.Fatalf("unexpected recovered value: %T %v", recovered, recovered)
	}
}

func TestCQsortComplexCallbacksAndExternalPthread(t *testing.T) {
	input := []int32{9, 2, 7, 1, 5}
	want := []int32{1, 2, 5, 7, 9}

	// 1. Allocating + runtime.GC() + GC pointer write inside callback.
	a := slices.Clone(input)
	cQsort(unsafe.Pointer(&a[0]), uintptr(len(a)), unsafe.Sizeof(int32(0)), complexAllocGCCmp)
	if !slices.Equal(a, want) {
		t.Fatalf("alloc+GC qsort = %v, want %v", a, want)
	}

	// 2. Panic and recover across C boundary.
	var rec any
	func() {
		defer func() { rec = recover() }()
		p := []int32{3, -777, 1}
		cQsort(unsafe.Pointer(&p[0]), uintptr(len(p)), unsafe.Sizeof(int32(0)), complexPanicCmp)
	}()
	if rec != "qsort-sentinel-panic" {
		t.Fatalf("panic across C recovered = %v, want qsort-sentinel-panic", rec)
	}

	// 3. Suspending on unbuffered channel inside callback.
	qsortChan = make(chan int32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		qsortChan <- 0
	}()
	x, y := int32(30), int32(12)
	if got := syntaxCallCmpPair(complexSuspendCmp, unsafe.Pointer(&x), unsafe.Pointer(&y)); got != 18 {
		t.Fatalf("suspending callback = %d, want 18", got)
	}
	<-done

	// 4. Nested Go->C->Go->C->Go callbacks (no false fail-fast).
	if got := syntaxCallCmpPair(nestedReentryCmp, unsafe.Pointer(&x), unsafe.Pointer(&y)); got != 18 {
		t.Fatalf("nested callback = %d, want 18", got)
	}

	// 5. External C pthread invoking both pure-leaf and allocating non-leaf callbacks.
	if got := syntaxCallCmpOnPthread(myInt32Cmp, unsafe.Pointer(&x), unsafe.Pointer(&y)); got != 18 {
		t.Fatalf("pthread pure-leaf callback = %d, want 18", got)
	}
	if got := syntaxCallCmpOnPthread(complexAllocGCCmp, unsafe.Pointer(&x), unsafe.Pointer(&y)); got != 18 {
		t.Fatalf("pthread allocating+GC callback = %d, want 18", got)
	}
}
