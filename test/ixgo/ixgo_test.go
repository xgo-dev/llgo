//go:build llgo

package ixgo

import (
	"fmt"
	"io"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestCoreScenarios(t *testing.T) {
	RunCoreScenarios(t)
}

func TestInteropScenarios(t *testing.T) {
	RunInteropScenarios(t)
}

func TestDirectIfaceDynamicMethods(t *testing.T) {
	RunDirectIfaceScenarios(t)
}

func TestConcurrencyAndSuspension(t *testing.T) {
	// 1. Concurrent goroutines constructing distinct dynamic types/itabs and
	//    invoking dynamic methods simultaneously (verifies lock safety and
	//    per-M tls.closureCtx isolation).
	const workers = 12
	const iters = 200
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := reflect.StructOf([]reflect.StructField{{Name: "Base", Type: tInt}})
			nt := NamedOf("example.com/ixgo", fmt.Sprintf("ConcType%d", w), st, []MethodSpec{
				{
					Name:    "Eval",
					Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
					Pointer: true,
					Func: func(args []reflect.Value) []reflect.Value {
						base := int(args[0].Elem().Field(0).Int())
						return []reflect.Value{reflect.ValueOf(base*1000 + int(args[1].Int()))}
					},
				},
			})
			inst := reflect.New(nt)
			inst.Elem().Field(0).SetInt(int64(w + 1))
			ev := inst.Interface().(Evaluator)
			for i := 0; i < iters; i++ {
				if i%50 == 0 {
					runtime.Gosched()
				}
				want := (w+1)*1000 + i
				if got := ev.Eval(i); got != want {
					errCh <- fmt.Errorf("worker %d iter %d: got %d, want %d", w, i, got, want)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 2. Coroutine suspension (MaySuspend): dynamic io.Reader blocking on chan,
	//    sync.Mutex, and time.Sleep invoked through compiled io.ReadAll across
	//    multiple goroutines!
	chunks := []string{"chan-", "mutex-", "sleep-", "done"}
	ch := make(chan string, 1)
	var mu sync.Mutex
	mu.Lock()

	st := reflect.StructOf([]reflect.StructField{{Name: "Step", Type: tInt}})
	suspReaderT := NamedOf("example.com/ixgo", "DynSuspendReader", st, []MethodSpec{
		{
			Name:    "Read",
			Type:    reflect.FuncOf([]reflect.Type{tBytes}, []reflect.Type{tInt, tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				el := args[0].Elem()
				step := int(el.Field(0).Int())
				p := args[1].Bytes()
				var s string
				switch step {
				case 0:
					s = <-ch
				case 1:
					mu.Lock()
					s = chunks[1]
					mu.Unlock()
				case 2:
					time.Sleep(5 * time.Millisecond)
					s = chunks[2]
				case 3:
					s = chunks[3]
				default:
					return []reflect.Value{reflect.ValueOf(0), errVal(io.EOF)}
				}
				el.Field(0).SetInt(int64(step + 1))
				n := copy(p, s)
				return []reflect.Value{reflect.ValueOf(n), zeroErrVal()}
			},
		},
	})

	doneCh := make(chan string, 1)
	go func() {
		inst := reflect.New(suspReaderT)
		data, err := io.ReadAll(inst.Interface().(io.Reader))
		if err != nil {
			doneCh <- "ERR:" + err.Error()
			return
		}
		doneCh <- string(data)
	}()

	time.Sleep(5 * time.Millisecond)
	ch <- chunks[0]
	time.Sleep(5 * time.Millisecond)
	mu.Unlock()

	if got := <-doneCh; got != "chan-mutex-sleep-done" {
		t.Fatalf("suspending io.ReadAll = %q, want chan-mutex-sleep-done", got)
	}
}

func compiledPanicFunc(msg string) {
	panic(msg)
}

func TestDeferPanicRecover(t *testing.T) {
	// 1. defer dynCloser.Close() on BOTH normal return AND panic unwind
	closed := 0
	st := reflect.StructOf([]reflect.StructField{{Name: "Tag", Type: tStr}})
	closerT := NamedOf("example.com/ixgo", "DynDeferCloser", st, []MethodSpec{
		{
			Name:    "Close",
			Type:    reflect.FuncOf(nil, []reflect.Type{tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				closed++
				return []reflect.Value{zeroErrVal()}
			},
		},
	})
	cl := reflect.New(closerT).Interface().(io.Closer)

	normalDefer := func() {
		defer cl.Close()
	}
	normalDefer()
	if closed != 1 {
		t.Fatalf("normal defer dynCloser.Close count = %d, want 1", closed)
	}

	var unwindCaught any
	func() {
		defer func() { unwindCaught = recover() }()
		defer cl.Close()
		panic("unwind-me")
	}()
	if unwindCaught != "unwind-me" || closed != 2 {
		t.Fatalf("panic unwind defer = (%v, closed=%d), want (unwind-me, 2)", unwindCaught, closed)
	}

	// 2. panic inside dynamic method recovered by compiled caller
	type panicker interface{ Boom(msg string) string }
	panicT := NamedOf("example.com/ixgo", "DynPanicker", st, []MethodSpec{
		{
			Name:    "Boom",
			Type:    reflect.FuncOf([]reflect.Type{tStr}, []reflect.Type{tStr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				panic("dyn-boom:" + args[1].String())
			},
		},
	})
	pk := reflect.New(panicT).Interface().(panicker)
	var gotPanic any
	func() {
		defer func() { gotPanic = recover() }()
		_ = pk.Boom("x")
	}()
	if gotPanic != "dyn-boom:x" {
		t.Fatalf("recovered panic from dynamic method = %v, want dyn-boom:x", gotPanic)
	}

	// 3. panic inside compiled callee invoked from dynamic method, recovered
	//    inside the dynamic method itself
	recT := NamedOf("example.com/ixgo", "DynRecoverer", st, []MethodSpec{
		{
			Name:    "Boom",
			Type:    reflect.FuncOf([]reflect.Type{tStr}, []reflect.Type{tStr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) (ret []reflect.Value) {
				defer func() {
					if r := recover(); r != nil {
						ret = []reflect.Value{reflect.ValueOf(fmt.Sprintf("caught:%v", r))}
					}
				}()
				compiledPanicFunc("inner:" + args[1].String())
				return []reflect.Value{reflect.ValueOf("unreachable")}
			},
		},
	})
	rec := reflect.New(recT).Interface().(panicker)
	if got := rec.Boom("ok"); got != "caught:inner:ok" {
		t.Fatalf("dynamic recover of compiled panic = %q, want caught:inner:ok", got)
	}
}
