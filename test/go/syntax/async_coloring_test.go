package syntax_test

import (
	"reflect"
	"testing"
)

//go:noinline
func asyncRecvVal(ch <-chan int, base int) int {
	v := <-ch
	return v + base
}

//go:noinline
func asyncRecvValAlt(ch <-chan int, base int) int {
	v := <-ch
	return v + base*2
}

//go:noinline
func pureAddVal(x, base int) int {
	return x + base
}

//go:noinline
func pureSubVal(x, base int) int {
	return x - base
}

type asyncRuntimeWorkerA struct{ bias int }

//go:noinline
func (w *asyncRuntimeWorkerA) DoAsync(ch <-chan int, x int) int { return asyncRecvVal(ch, w.bias+x) }

//go:noinline
func (w *asyncRuntimeWorkerA) DoPure(x int) int { return pureAddVal(x, w.bias) }

type asyncRuntimeWorkerB struct{ bias int }

//go:noinline
func (w *asyncRuntimeWorkerB) DoAsync(ch <-chan int, x int) int { return asyncRecvVal(ch, w.bias*2+x) }

//go:noinline
func (w *asyncRuntimeWorkerB) DoPure(x int) int { return pureAddVal(x, w.bias*2) }

type asyncRuntimeWorkerC struct{ bias int }

//go:noinline
func (w *asyncRuntimeWorkerC) DoAsync(ch <-chan int, x int) int { return asyncRecvVal(ch, w.bias*3+x) }

//go:noinline
func (w *asyncRuntimeWorkerC) DoPure(x int) int { return pureAddVal(x, w.bias*3) }

type asyncRuntimeIface interface {
	DoAsync(<-chan int, int) int
}

type pureRuntimeIface interface {
	DoPure(int) int
}

//go:noinline
func callAsyncFuncVal(fn func(<-chan int, int) int, ch <-chan int, x int) int { return fn(ch, x) + 1 }

//go:noinline
func callPureFuncVal(fn func(int, int) int, x int) int { return fn(x, 2) + 1 }

//go:noinline
func callAsyncIface(a asyncRuntimeIface, ch <-chan int, x int) int { return a.DoAsync(ch, x) + 1 }

//go:noinline
func callPureIface(p pureRuntimeIface, x int) int { return p.DoPure(x) + 1 }

// TestAsyncColoringAllPortableForms exercises colored/suspending async calls
// (blocking on an unbuffered channel fed by another goroutine) alongside pure
// non-suspending controls across all 9 portable Go invocation forms:
//  1. direct call
//  2. funcval
//  3. closure
//  4. method value
//  5. method expression
//  6. dynamic polymorphic interface (3 concrete implementations)
//  7. reflect.Value.Call
//  8. reflect.Value.MethodByName.Call
//  9. reflect.MakeFunc
func TestAsyncColoringAllPortableForms(t *testing.T) {
	sendAsync := func(val int) <-chan int {
		ch := make(chan int)
		go func() {
			ch <- val
		}()
		return ch
	}

	wa := &asyncRuntimeWorkerA{bias: 1}
	wb := &asyncRuntimeWorkerB{bias: 2}
	wc := &asyncRuntimeWorkerC{bias: 3}

	t.Run("direct", func(t *testing.T) {
		if got := asyncRecvVal(sendAsync(10), 5) + 1; got != 16 {
			t.Fatalf("async direct = %d, want 16", got)
		}
		if got := pureAddVal(5, 1) + 1; got != 7 {
			t.Fatalf("pure direct = %d, want 7", got)
		}
	})

	t.Run("funcval", func(t *testing.T) {
		if got := callAsyncFuncVal(asyncRecvVal, sendAsync(20), 3); got != 24 {
			t.Fatalf("async funcval = %d, want 24", got)
		}
		if got := callAsyncFuncVal(asyncRecvValAlt, sendAsync(20), 3); got != 27 {
			t.Fatalf("async funcval alt = %d, want 27", got)
		}
		if got := callPureFuncVal(pureAddVal, 10); got != 13 {
			t.Fatalf("pure funcval add = %d, want 13", got)
		}
		if got := callPureFuncVal(pureSubVal, 10); got != 9 {
			t.Fatalf("pure funcval sub = %d, want 9", got)
		}
	})

	t.Run("closure", func(t *testing.T) {
		ch := sendAsync(30)
		delta := 4
		clAsync := func(k int) int { return asyncRecvVal(ch, delta+k) }
		if got := clAsync(5) + 1; got != 40 {
			t.Fatalf("async closure = %d, want 40", got)
		}
		clPure := func(k int) int { return pureAddVal(10, delta+k) }
		if got := clPure(5) + 1; got != 20 {
			t.Fatalf("pure closure = %d, want 20", got)
		}
	})

	t.Run("method_value", func(t *testing.T) {
		mvAsync := wa.DoAsync
		if got := mvAsync(sendAsync(40), 6) + 1; got != 48 {
			t.Fatalf("async method value = %d, want 48", got)
		}
		mvPure := wa.DoPure
		if got := mvPure(6) + 1; got != 8 {
			t.Fatalf("pure method value = %d, want 8", got)
		}
	})

	t.Run("method_expr", func(t *testing.T) {
		meAsync := (*asyncRuntimeWorkerA).DoAsync
		if got := meAsync(wa, sendAsync(50), 7) + 1; got != 59 {
			t.Fatalf("async method expr = %d, want 59", got)
		}
		mePure := (*asyncRuntimeWorkerA).DoPure
		if got := mePure(wa, 7) + 1; got != 9 {
			t.Fatalf("pure method expr = %d, want 9", got)
		}
	})

	t.Run("dynamic_interface", func(t *testing.T) {
		if g1, g2, g3 := callAsyncIface(wa, sendAsync(60), 2), callAsyncIface(wb, sendAsync(60), 2), callAsyncIface(wc, sendAsync(60), 2); g1 != 64 || g2 != 67 || g3 != 72 {
			t.Fatalf("async dynamic iface = (%d,%d,%d), want (64,67,72)", g1, g2, g3)
		}
		if g1, g2, g3 := callPureIface(wa, 2), callPureIface(wb, 2), callPureIface(wc, 2); g1 != 4 || g2 != 7 || g3 != 12 {
			t.Fatalf("pure dynamic iface = (%d,%d,%d), want (4,7,12)", g1, g2, g3)
		}
	})

	t.Run("reflect_call", func(t *testing.T) {
		outA := reflect.ValueOf(asyncRecvVal).Call([]reflect.Value{reflect.ValueOf(sendAsync(70)), reflect.ValueOf(8)})
		if got := int(outA[0].Int()) + 1; got != 79 {
			t.Fatalf("async reflect.Call = %d, want 79", got)
		}
		outP := reflect.ValueOf(pureAddVal).Call([]reflect.Value{reflect.ValueOf(8), reflect.ValueOf(2)})
		if got := int(outP[0].Int()) + 1; got != 11 {
			t.Fatalf("pure reflect.Call = %d, want 11", got)
		}
	})

	t.Run("reflect_method_by_name", func(t *testing.T) {
		outA := reflect.ValueOf(wa).MethodByName("DoAsync").Call([]reflect.Value{reflect.ValueOf(sendAsync(80)), reflect.ValueOf(9)})
		if got := int(outA[0].Int()) + 1; got != 91 {
			t.Fatalf("async reflect.MethodByName = %d, want 91", got)
		}
		outP := reflect.ValueOf(wa).MethodByName("DoPure").Call([]reflect.Value{reflect.ValueOf(9)})
		if got := int(outP[0].Int()) + 1; got != 11 {
			t.Fatalf("pure reflect.MethodByName = %d, want 11", got)
		}
	})

	t.Run("reflect_makefunc", func(t *testing.T) {
		ftA := reflect.TypeOf((func(<-chan int, int) int)(nil))
		mkA := reflect.MakeFunc(ftA, func(args []reflect.Value) []reflect.Value {
			c := args[0].Interface().(<-chan int)
			v := asyncRecvVal(c, int(args[1].Int()))
			return []reflect.Value{reflect.ValueOf(v)}
		})
		fnA := mkA.Interface().(func(<-chan int, int) int)
		if got := fnA(sendAsync(90), 5) + 1; got != 96 {
			t.Fatalf("async reflect.MakeFunc = %d, want 96", got)
		}

		ftP := reflect.TypeOf((func(int32, int32) int32)(nil))
		mkP := reflect.MakeFunc(ftP, func(args []reflect.Value) []reflect.Value {
			v := pureAddVal(int(args[0].Int()), int(args[1].Int()))
			return []reflect.Value{reflect.ValueOf(int32(v))}
		})
		fnP := mkP.Interface().(func(int32, int32) int32)
		if got := fnP(11, 4) + 1; got != 16 {
			t.Fatalf("pure reflect.MakeFunc = %d, want 16", got)
		}
	})
}
