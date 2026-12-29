package gotest

import (
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
)

type deferNonVoidBig struct {
	A, B, C, D, E, F uint64
}

//go:noinline
func deferNonVoidMakeBig(seed uint64, log *[]uint64) deferNonVoidBig {
	*log = append(*log, seed)
	return deferNonVoidBig{
		A: seed, B: seed + 1, C: seed + 2, D: seed + 3, E: seed + 4, F: seed + 5,
	}
}

func TestDeferAndGoNonVoidReturn(t *testing.T) {
	var counter atomic.Int32
	counter.Store(10)
	var log []uint64

	// Direct non-void defer (atomic.Int32.Add) + multi-word sret defer + recover.
	func() {
		defer counter.Add(-3)
		defer deferNonVoidMakeBig(42, &log)
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recover() = %v, want boom", r)
			}
		}()
		panic("boom")
	}()
	if got := counter.Load(); got != 7 {
		t.Fatalf("counter after non-void defer = %d, want 7", got)
	}
	if len(log) != 1 || log[0] != 42 {
		t.Fatalf("sret defer log = %v, want [42]", log)
	}

	// Non-void defer inside a suspending (channel-blocking) goroutine.
	ch := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer counter.Add(-2)
		defer close(done)
		v := <-ch
		if v != 99 {
			t.Errorf("chan recv = %d, want 99", v)
		}
	}()
	ch <- 99
	<-done
	if got := counter.Load(); got != 5 {
		t.Fatalf("counter after suspending non-void defer = %d, want 5", got)
	}

	// Non-void go spawns: direct, func literal, indirect, and sret struct return.
	var goDone atomic.Int32
	inc := func(d int32) int32 { return goDone.Add(d) }
	go counter.Add(1)
	go func(v int32) int32 { return goDone.Add(v) }(10)
	go inc(20)
	go func() deferNonVoidBig {
		goDone.Add(30)
		return deferNonVoidBig{A: 1, B: 2, C: 3, D: 4, E: 5, F: 6}
	}()

	for i := 0; i < 100000; i++ {
		if goDone.Load() == 60 && counter.Load() == 6 {
			break
		}
		runtime.Gosched()
	}
	if got := goDone.Load(); got != 60 {
		t.Fatalf("goDone = %d, want 60", got)
	}
	if got := counter.Load(); got != 6 {
		t.Fatalf("counter after go non-void = %d, want 6", got)
	}
}

type reflectWideMid struct {
	A [24]uint64 // 192 bytes (> 128 B 16-word inline buffer, uses 64-word tier)
}

type reflectWideLarge struct {
	A [80]uint64 // 640 bytes (uses 256-word tier)
}

func TestReflectCallWideStack(t *testing.T) {
	// Tier 1: > 16 words (192 B struct argument + scalar tail).
	var mid reflectWideMid
	for i := range mid.A {
		mid.A[i] = uint64(i + 1)
	}
	midFn := func(tag int, x reflectWideMid, tail int) uint64 {
		return uint64(tag) + x.A[0] + x.A[23] + uint64(tail)
	}
	res := reflect.ValueOf(midFn).Call([]reflect.Value{
		reflect.ValueOf(100), reflect.ValueOf(mid), reflect.ValueOf(7),
	})
	if got := res[0].Uint(); got != 132 {
		t.Fatalf("wide tier-1 Call = %d, want 132", got)
	}

	// Tier 2: > 64 words (640 B struct argument).
	var large reflectWideLarge
	large.A[0] = 11
	large.A[79] = 89
	largeFn := func(x reflectWideLarge, k uint64) uint64 {
		return x.A[0] + x.A[79] + k
	}
	res = reflect.ValueOf(largeFn).Call([]reflect.Value{
		reflect.ValueOf(large), reflect.ValueOf(uint64(5)),
	})
	if got := res[0].Uint(); got != 105 {
		t.Fatalf("wide tier-2 Call = %d, want 105", got)
	}

	// Tier 3: > 256 words ([4096]byte argument, matching goplus/reflectx TestMethodStack).
	var buf [4096]byte
	buf[0] = 13
	buf[2048] = 29
	buf[4095] = 41
	hugeFn := func(b [4096]byte, extra int) int {
		return int(b[0]) + int(b[2048]) + int(b[4095]) + extra
	}
	res = reflect.ValueOf(hugeFn).Call([]reflect.Value{
		reflect.ValueOf(buf), reflect.ValueOf(17),
	})
	if got := res[0].Int(); got != 100 {
		t.Fatalf("wide tier-3 [4096]byte Call = %d, want 100", got)
	}

	// reflect.MakeFunc with [4096]byte argument.
	mk := reflect.MakeFunc(reflect.TypeOf(hugeFn), func(args []reflect.Value) []reflect.Value {
		b := args[0].Interface().([4096]byte)
		extra := int(args[1].Int())
		return []reflect.Value{reflect.ValueOf(int(b[0]) + int(b[4095]) + extra)}
	}).Interface().(func([4096]byte, int) int)
	if got := mk(buf, 6); got != 60 {
		t.Fatalf("wide MakeFunc([4096]byte) = %d, want 60", got)
	}

	// Suspending callee invoked across wide-stack reflect.Value.Call.
	ch := make(chan int, 1)
	suspFn := func(b [4096]byte, add int) int {
		v := <-ch
		return int(b[0]) + int(b[4095]) + add + v
	}
	go func() {
		ch <- 100
	}()
	res = reflect.ValueOf(suspFn).Call([]reflect.Value{
		reflect.ValueOf(buf), reflect.ValueOf(6),
	})
	if got := res[0].Int(); got != 160 {
		t.Fatalf("wide suspending Call([4096]byte) = %d, want 160", got)
	}
}

type boxedPromoBase struct {
	X, Y int
}

func (b boxedPromoBase) Sum() int        { return b.X + b.Y }
func (b boxedPromoBase) Scale(k int) int { return (b.X + b.Y) * k }

type boxedPromoOuter struct {
	boxedPromoBase
	Tag string
}

func TestReflectPromotedMethodsOfBoxedPtrElem(t *testing.T) {
	// Only *boxedPromoOuter is boxed; boxedPromoOuter itself is never boxed by value.
	elemT := reflect.TypeOf((*boxedPromoOuter)(nil)).Elem()
	if got := elemT.NumMethod(); got != 2 {
		t.Fatalf("(*boxedPromoOuter).Elem().NumMethod() = %d, want 2", got)
	}
	mSum, ok := elemT.MethodByName("Sum")
	if !ok {
		t.Fatal("missing promoted method Sum on boxedPromoOuter")
	}
	v := reflect.New(elemT).Elem()
	v.FieldByName("X").SetInt(4)
	v.FieldByName("Y").SetInt(6)
	out := mSum.Func.Call([]reflect.Value{v})
	if got := out[0].Int(); got != 10 {
		t.Fatalf("Sum() = %d, want 10", got)
	}
	out2 := v.MethodByName("Scale").Call([]reflect.Value{reflect.ValueOf(3)})
	if got := out2[0].Int(); got != 30 {
		t.Fatalf("Scale(3) = %d, want 30", got)
	}
}

func TestRuntimeSetCgoTracebackUnsupportedVersion(t *testing.T) {
	// Non-zero version must panic without mutating global traceback hooks.
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("SetCgoTraceback(1, nil, nil, nil) did not panic")
		}
	}()
	runtime.SetCgoTraceback(1, nil, nil, nil)
}
