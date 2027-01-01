package gotest

import (
	"errors"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

type ehLocalErr struct{ code int }

func ehLocalFail(code int) {
	panic(ehLocalErr{code: code})
}

//go:noinline
func ehLocalDirect(x int) (res int, err error) {
	res = 10
	defer func() {
		if r := recover(); r != nil {
			if le, ok := r.(ehLocalErr); ok {
				res += le.code
				err = errors.New("caught")
			} else {
				panic(r)
			}
		}
	}()
	if x < 0 {
		panic(ehLocalErr{code: -x})
	}
	return x, nil
}

//go:noinline
func ehLocalHelper(x int) (res int, err error) {
	res = 5
	defer func() {
		if r := recover(); r != nil {
			if le, ok := r.(ehLocalErr); ok {
				res += le.code
				err = errors.New("helper")
			} else {
				panic(r)
			}
		}
	}()
	if x < 0 {
		ehLocalFail(-x)
	}
	return x, nil
}

//go:noinline
func ehLocalPanicNilStatic() (got any) {
	defer func() {
		got = recover()
	}()
	panic(nil)
}

//go:noinline
func ehLocalPanicNilDynamic(v any) (got any) {
	defer func() {
		got = recover()
	}()
	panic(v)
}

//go:noinline
func ehLocalUnnamedZero(doPanic bool) int {
	defer func() {
		_ = recover()
	}()
	if doPanic {
		panic("ignored")
	}
	return 42
}

//go:noinline
func ehLocalRepanicInner(v any, log *[]string) (caught bool) {
	defer func() {
		*log = append(*log, "outer-defer")
	}()
	defer func() {
		*log = append(*log, "rec-defer")
		if r := recover(); r != nil {
			if _, ok := r.(ehLocalErr); ok {
				caught = true
			} else {
				panic(r)
			}
		}
	}()
	panic(v)
}

//go:noinline
func ehLocalMultiLIFO(doPanic bool, log *[]string) (recovered int) {
	defer func() { *log = append(*log, "outer") }()
	defer func() {
		*log = append(*log, "rec")
		if r := recover(); r != nil {
			recovered = r.(int)
		}
	}()
	defer func() { *log = append(*log, "inner1") }()
	defer func() { *log = append(*log, "inner2") }()
	if doPanic {
		panic(77)
	}
	return 11
}

//go:noinline
func ehLocalExternalAndLocal(extPanic bool) (got any) {
	defer func() {
		got = recover()
	}()
	if extPanic {
		ehLocalExternalBoom()
	}
	panic("local-side")
}

//go:noinline
func ehLocalExternalBoom() {
	panic("external-side")
}

//go:noinline
func ehLocalMultiRecover() (first, second any) {
	defer func() {
		first = recover()
		second = recover()
	}()
	panic("once")
}

//go:noinline
func ehLocalSuspending(ch <-chan int, mode int) (res int, err error) {
	res = 1
	defer func() {
		if r := recover(); r != nil {
			if le, ok := r.(ehLocalErr); ok {
				res += le.code
				err = errors.New("susp-local")
			} else {
				panic(r)
			}
		}
	}()
	v := <-ch
	if mode == 1 {
		ehLocalFail(v)
	}
	if mode == 2 {
		ehLocalExternalBoom()
	}
	if mode == 3 {
		panic("susp-repanic")
	}
	return v + 100, nil
}

func TestEHLocalSemantics(t *testing.T) {
	t.Run("DirectAndHelperNamedReturn", func(t *testing.T) {
		if r, err := ehLocalDirect(-7); err == nil || r != 17 {
			t.Fatalf("ehLocalDirect(-7) = (%d, %v), want (17, err)", r, err)
		}
		if r, err := ehLocalDirect(9); err != nil || r != 9 {
			t.Fatalf("ehLocalDirect(9) = (%d, %v), want (9, nil)", r, err)
		}
		if r, err := ehLocalHelper(-4); err == nil || r != 9 {
			t.Fatalf("ehLocalHelper(-4) = (%d, %v), want (9, err)", r, err)
		}
		if got := ehLocalUnnamedZero(true); got != 0 {
			t.Fatalf("ehLocalUnnamedZero(true) = %d, want 0", got)
		}
		if got := ehLocalUnnamedZero(false); got != 42 {
			t.Fatalf("ehLocalUnnamedZero(false) = %d, want 42", got)
		}
	})

	t.Run("PanicNilSemantics", func(t *testing.T) {
		r1 := ehLocalPanicNilStatic()
		if _, ok := r1.(*runtime.PanicNilError); !ok {
			t.Fatalf("static panic(nil) recovered %T(%v), want *runtime.PanicNilError", r1, r1)
		}
		var nilAny any
		r2 := ehLocalPanicNilDynamic(nilAny)
		if _, ok := r2.(*runtime.PanicNilError); !ok {
			t.Fatalf("dynamic panic(nil) recovered %T(%v), want *runtime.PanicNilError", r2, r2)
		}
		var typedNil *int
		r3 := ehLocalPanicNilDynamic(typedNil)
		if p, ok := r3.(*int); !ok || p != nil {
			t.Fatalf("typed nil panic recovered %T(%v), want (*int)(nil)", r3, r3)
		}
	})

	t.Run("GoexitNotRecovered", func(t *testing.T) {
		done := make(chan any, 1)
		go func() {
			var got any = "sentinel"
			defer func() {
				got = recover()
				done <- got
			}()
			runtime.Goexit()
			done <- "unreachable"
		}()
		if got := <-done; got != nil {
			t.Fatalf("recover during Goexit = %v, want nil", got)
		}
	})

	t.Run("RepanicAndOuterDeferNoDoubleRun", func(t *testing.T) {
		var log []string
		var outer any
		func() {
			defer func() { outer = recover() }()
			ehLocalRepanicInner("not-local", &log)
		}()
		if outer != "not-local" {
			t.Fatalf("outer recover = %v, want not-local", outer)
		}
		want := []string{"rec-defer", "outer-defer"}
		if !reflect.DeepEqual(log, want) {
			t.Fatalf("repanic defer order = %v, want %v", log, want)
		}
	})

	t.Run("MultiDeferLIFO", func(t *testing.T) {
		var log []string
		got := ehLocalMultiLIFO(true, &log)
		if got != 77 {
			t.Fatalf("multi LIFO recovered = %d, want 77", got)
		}
		want := []string{"inner2", "inner1", "rec", "outer"}
		if !reflect.DeepEqual(log, want) {
			t.Fatalf("multi LIFO order = %v, want %v", log, want)
		}
		log = nil
		got = ehLocalMultiLIFO(false, &log)
		if got != 11 || !reflect.DeepEqual(log, want) {
			t.Fatalf("multi LIFO normal = (%d, %v), want (11, %v)", got, log, want)
		}
	})

	t.Run("ExternalCalleeStillCaught", func(t *testing.T) {
		if got := ehLocalExternalAndLocal(true); got != "external-side" {
			t.Fatalf("external panic = %v, want external-side", got)
		}
		if got := ehLocalExternalAndLocal(false); got != "local-side" {
			t.Fatalf("local panic = %v, want local-side", got)
		}
	})

	t.Run("MultipleRecoverSecondIsNil", func(t *testing.T) {
		f, s := ehLocalMultiRecover()
		if f != "once" || s != nil {
			t.Fatalf("multi recover = (%v, %v), want (once, nil)", f, s)
		}
	})

	t.Run("RuntimeCallerAndDebugStackBailout", func(t *testing.T) {
		var sawStack bool
		func() {
			defer func() {
				if recover() != nil {
					if pc, _, _, ok := runtime.Caller(0); ok && pc != 0 {
						sawStack = strings.Contains(string(debug.Stack()), "TestEHLocalSemantics")
					}
				}
			}()
			panic("inspect-me")
		}()
		if !sawStack {
			t.Fatal("debug.Stack() inside recovering defer missed TestEHLocalSemantics")
		}
	})

	t.Run("SuspendingLocalPanicAndRepanic", func(t *testing.T) {
		send := func(v int) chan int {
			ch := make(chan int)
			go func() { ch <- v }()
			return ch
		}
		if r, err := ehLocalSuspending(send(8), 1); err == nil || r != 9 {
			t.Fatalf("suspending local panic = (%d, %v), want (9, err)", r, err)
		}
		if r, err := ehLocalSuspending(send(8), 0); err != nil || r != 108 {
			t.Fatalf("suspending normal = (%d, %v), want (108, nil)", r, err)
		}
		var ext any
		func() {
			defer func() { ext = recover() }()
			_, _ = ehLocalSuspending(send(8), 2)
		}()
		if ext != "external-side" {
			t.Fatalf("suspending external panic = %v, want external-side", ext)
		}
		var rep any
		func() {
			defer func() { rep = recover() }()
			_, _ = ehLocalSuspending(send(8), 3)
		}()
		if rep != "susp-repanic" {
			t.Fatalf("suspending repanic = %v, want susp-repanic", rep)
		}
	})
}
