package coro

import (
	"reflect"
	"runtime"
	"sync"
	"testing"
)

type mfNamedOp func(int) int

type mfBox struct {
	F func(int) int
}

type mfUnboxedTag struct {
	Val int
}

type mfIterRecv struct {
	Items []int
}

//go:noinline
func (r *mfIterRecv) All(yield func(int) bool) {
	for _, v := range r.Items {
		if !yield(v) {
			return
		}
	}
}

//go:noinline
func mfIterStandalone(yield func(int) bool) {
	for _, v := range []int{10, 20, 30} {
		if !yield(v) {
			return
		}
	}
}

//go:noinline
func mfApplyDynamic(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func mfApplyStatic(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func mfPureAdd(x int) int {
	return x + 100
}

var mfUnboxedHook = func(t mfUnboxedTag) int { return t.Val * 3 }

//go:noinline
func mfCallUnboxed(t mfUnboxedTag) int {
	return mfUnboxedHook(t)
}

//go:noinline
func mfCallInterfaceAndApply(ch <-chan int, mu *sync.Mutex, x int) int {
	ft := reflect.TypeOf((func(int) int)(nil))
	rf := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		delta := <-ch
		mu.Lock()
		res := int(args[0].Int()) + delta
		mu.Unlock()
		return []reflect.Value{reflect.ValueOf(res)}
	})
	fn := rf.Interface().(func(int) int)
	a := fn(x)
	b := mfApplyDynamic(fn, x+1)
	return a + b
}

//go:noinline
func mfCallViaSetVarAndField(ch <-chan int, x int) int {
	ft := reflect.TypeOf((func(int) int)(nil))
	rf := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		delta := <-ch
		return []reflect.Value{reflect.ValueOf(int(args[0].Int()) + delta)}
	})

	var dst func(int) int
	reflect.ValueOf(&dst).Elem().Set(rf)

	var box mfBox
	reflect.ValueOf(&box).Elem().FieldByName("F").Set(rf)

	namedFT := reflect.TypeFor[mfNamedOp]()
	namedRF := reflect.MakeFunc(namedFT, func(args []reflect.Value) []reflect.Value {
		delta := <-ch
		return []reflect.Value{reflect.ValueOf(int(args[0].Int()) + delta)}
	})
	var op mfNamedOp
	reflect.ValueOf(&op).Elem().Set(namedRF)

	return dst(x) + box.F(x+1) + op(x+2)
}

//go:noinline
func mfCallSeqSuspend(ch <-chan int) int {
	total := 0
	for v := range reflect.ValueOf(mfIterStandalone).Seq() {
		total += int(v.Int()) + <-ch
	}
	recv := &mfIterRecv{Items: []int{1, 2, 3}}
	for v := range reflect.ValueOf(recv).MethodByName("All").Seq() {
		total += int(v.Int()) + <-ch
	}
	return total
}

func runMakeFuncCoroSoundness(t *testing.T, procs int) {
	t.Helper()
	prev := runtime.GOMAXPROCS(procs)
	defer runtime.GOMAXPROCS(prev)

	// 1. MakeFunc.Interface().(func(int) int) + parametric helper mfApplyDynamic
	//    with real unbuffered channel and contended sync.Mutex suspension.
	{
		ch := make(chan int)
		var mu sync.Mutex
		mu.Lock()
		done := make(chan int)
		go func() {
			done <- mfCallInterfaceAndApply(ch, &mu, 5)
		}()
		ch <- 10
		runtime.Gosched()
		mu.Unlock()
		ch <- 20
		if got, want := <-done, (5+10)+(6+20); got != want {
			t.Fatalf("procs=%d mfCallInterfaceAndApply = %d, want %d", procs, got, want)
		}
	}

	// 2. MakeFunc stored via reflect.Value.Set into var, struct field, and named func type.
	{
		ch := make(chan int)
		done := make(chan int)
		go func() {
			done <- mfCallViaSetVarAndField(ch, 3)
		}()
		ch <- 10
		ch <- 20
		ch <- 30
		if got, want := <-done, (3+10)+(4+20)+(5+30); got != want {
			t.Fatalf("procs=%d mfCallViaSetVarAndField = %d, want %d", procs, got, want)
		}
	}

	// 3. MakeFunc passed via reflect.Value.Call([]reflect.Value{rf}) in Value.Seq
	//    on both standalone func and struct method with channel suspension inside yield.
	{
		ch := make(chan int)
		done := make(chan int)
		go func() {
			done <- mfCallSeqSuspend(ch)
		}()
		for range 6 {
			ch <- 1
		}
		if got, want := <-done, (10+20+30)+(1+2+3)+6; got != want {
			t.Fatalf("procs=%d mfCallSeqSuspend = %d, want %d", procs, got, want)
		}
	}

	// 4. Unrelated static helper and unrelated unboxed indirect signature in same binary.
	if got := mfApplyStatic(mfPureAdd, 7) + mfCallUnboxed(mfUnboxedTag{Val: 9}); got != 107+27 {
		t.Fatalf("procs=%d pure controls = %d, want %d", procs, got, 134)
	}
}

func TestCoroReflectMakeFuncSoundness(t *testing.T) {
	t.Run("GOMAXPROCS=1", func(t *testing.T) {
		runMakeFuncCoroSoundness(t, 1)
	})
	t.Run("GOMAXPROCS=4", func(t *testing.T) {
		runMakeFuncCoroSoundness(t, 4)
	})
}
