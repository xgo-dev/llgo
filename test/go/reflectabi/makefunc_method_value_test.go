package reflectabi

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"sort"
	"sync"
	"testing"
)

type mfSmall struct {
	A int8
	B int64
	C float32
}

type mfBig struct {
	V [10]int64
}

type mfHolder struct {
	Data any
}

type mfCounter struct {
	Base int
}

func (c mfCounter) ValAdd(x int) int { return c.Base + x }

func (c *mfCounter) PtrRun(raw []byte) (mfHolder, error) {
	return mfHolder{Data: fmt.Sprintf("len=%d base=%d", len(raw), c.Base)}, nil
}

type mfRunner interface {
	PtrRun([]byte) (mfHolder, error)
}

func TestReflectMakeFuncAndMethodValue(t *testing.T) {
	// 1. Mixed scalars, strings, slices, floats, complex, bools.
	type mixFn func(bool, int8, int16, int32, int64, float32, float64, complex64, complex128, string, []int) (bool, int64, float32, float64, complex128, string)
	mf := reflect.MakeFunc(reflect.TypeOf((mixFn)(nil)), func(args []reflect.Value) []reflect.Value {
		b := !args[0].Bool()
		sum := args[1].Int() + args[2].Int() + args[3].Int() + args[4].Int()
		sl := args[10].Interface().([]int)
		for _, v := range sl {
			sum += int64(v)
		}
		f32 := float32(args[5].Float()) * 2
		f64 := args[6].Float() + 1.25
		c64 := args[7].Complex()
		c128 := args[8].Complex() + c64
		s := args[9].String() + "!"
		return []reflect.Value{
			reflect.ValueOf(b),
			reflect.ValueOf(sum),
			reflect.ValueOf(f32),
			reflect.ValueOf(f64),
			reflect.ValueOf(c128),
			reflect.ValueOf(s),
		}
	}).Interface().(mixFn)
	rb, rsum, rf32, rf64, rc128, rs := mf(false, -3, 10, -20, 100, 1.5, 2.5, complex(float32(1), float32(2)), complex(3, 4), "ok", []int{5, 7})
	if !rb || rsum != 99 || rf32 != 3.0 || rf64 != 3.75 || rc128 != complex(4, 6) || rs != "ok!" {
		t.Fatalf("mix = (%t,%d,%v,%v,%v,%q)", rb, rsum, rf32, rf64, rc128, rs)
	}

	// 2. Stack-overflow >8 int args + >8 float args + small struct + [2]int array.
	type manyFn func(int, int, int, int, int, int, int, int, int, int8, int64, mfSmall, [2]int) (int64, mfSmall)
	many := reflect.MakeFunc(reflect.TypeOf((manyFn)(nil)), func(args []reflect.Value) []reflect.Value {
		var tot int64
		for i := range 11 {
			tot += args[i].Int()
		}
		sm := args[11].Interface().(mfSmall)
		arr := args[12].Interface().([2]int)
		tot += int64(sm.A) + sm.B + int64(arr[0]+arr[1])
		sm.B += 5
		return []reflect.Value{reflect.ValueOf(tot), reflect.ValueOf(sm)}
	}).Interface().(manyFn)
	mtot, msm := many(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, mfSmall{A: 2, B: 30, C: 0.5}, [2]int{4, 6})
	if mtot != 108 || msm.A != 2 || msm.B != 35 || msm.C != 0.5 {
		t.Fatalf("many = (%d, %+v), want (108, {A:2 B:35 C:0.5})", mtot, msm)
	}

	type manyFloatFn func(float64, float64, float64, float64, float64, float64, float64, float64, float32, float64) float64
	mfF := reflect.MakeFunc(reflect.TypeOf((manyFloatFn)(nil)), func(args []reflect.Value) []reflect.Value {
		sum := 0.0
		for _, a := range args {
			sum += a.Float()
		}
		return []reflect.Value{reflect.ValueOf(sum)}
	}).Interface().(manyFloatFn)
	if got := mfF(1, 2, 3, 4, 5, 6, 7, 8, 9.5, 10.5); got != 56.0 {
		t.Fatalf("mfloat = %v, want 56.0", got)
	}

	// 3. Large >64B byval param and >64B sret return + multi-return sret.
	type bigFn func(mfBig, int64) (mfBig, string)
	bf := reflect.MakeFunc(reflect.TypeOf((bigFn)(nil)), func(args []reflect.Value) []reflect.Value {
		b := args[0].Interface().(mfBig)
		delta := args[1].Int()
		for i := range b.V {
			b.V[i] += delta
		}
		return []reflect.Value{reflect.ValueOf(b), reflect.ValueOf("big-ok")}
	}).Interface().(bigFn)
	inBig := mfBig{V: [10]int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}}
	outBig, outTag := bf(inBig, 100)
	if outBig.V[0] != 101 || outBig.V[9] != 110 || outTag != "big-ok" {
		t.Fatalf("big = (%d, %d, %q), want (101, 110, big-ok)", outBig.V[0], outBig.V[9], outTag)
	}

	// 4. Value, pointer, and interface receiver bound method values.
	c := &mfCounter{Base: 40}
	valMV := reflect.ValueOf(*c).MethodByName("ValAdd").Interface().(func(int) int)
	ptrMV := reflect.ValueOf(c).MethodByName("PtrRun").Interface().(func([]byte) (mfHolder, error))
	var r mfRunner = c
	ifaceMV := reflect.ValueOf(&r).Elem().MethodByName("PtrRun").Interface().(func([]byte) (mfHolder, error))
	h1, e1 := ptrMV([]byte("abc"))
	h2, e2 := ifaceMV([]byte("hello"))
	if valMV(2) != 42 || e1 != nil || h1.Data != "len=3 base=40" || e2 != nil || h2.Data != "len=5 base=40" {
		t.Fatalf("method values mismatch: val=%d h1=(%v,%v) h2=(%v,%v)", valMV(2), h1.Data, e1, h2.Data, e2)
	}

	// 5. Panic/recover unwind across makeFuncStub.
	var caught string
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				caught = fmt.Sprint(rec)
			}
		}()
		bad := reflect.MakeFunc(reflect.TypeOf((func() error)(nil)), func([]reflect.Value) []reflect.Value {
			panic(errors.New("boom-makefunc"))
		}).Interface().(func() error)
		_ = bad()
	}()
	if caught != "boom-makefunc" {
		t.Fatalf("recover = %q, want boom-makefunc", caught)
	}

	// 6. Deferred MakeFunc and bound method value.
	var defOrder []int
	func() {
		d1 := reflect.MakeFunc(reflect.TypeOf((func())(nil)), func([]reflect.Value) []reflect.Value {
			defOrder = append(defOrder, 1)
			return nil
		}).Interface().(func())
		d2 := reflect.ValueOf(mfCounter{Base: 7}).MethodByName("ValAdd").Interface().(func(int) int)
		defer d1()
		defer func() { defOrder = append(defOrder, d2(3)) }()
	}()
	if len(defOrder) != 2 || defOrder[0] != 10 || defOrder[1] != 1 {
		t.Fatalf("defer order = %v, want [10 1]", defOrder)
	}

	// 7. Coroutine suspension inside MakeFunc returning single & multi values.
	ch := make(chan string)
	susp := reflect.MakeFunc(reflect.TypeOf((func(int) (string, int))(nil)), func(args []reflect.Value) []reflect.Value {
		msg := <-ch
		return []reflect.Value{reflect.ValueOf(msg), reflect.ValueOf(int(args[0].Int()) + 1)}
	}).Interface().(func(int) (string, int))
	done := make(chan string)
	go func() {
		s, n := susp(41)
		done <- fmt.Sprintf("%s:%d", s, n)
	}()
	ch <- "resumed"
	if got := <-done; got != "resumed:42" {
		t.Fatalf("susp = %q, want resumed:42", got)
	}

	// 8. sort.SliceStable with MakeFunc comparator + concurrent GC stress.
	nums := []int{9, 3, 7, 1, 5, 2, 8, 4, 6}
	less := reflect.MakeFunc(reflect.TypeOf((func(int, int) bool)(nil)), func(args []reflect.Value) []reflect.Value {
		i, j := int(args[0].Int()), int(args[1].Int())
		return []reflect.Value{reflect.ValueOf(nums[i] < nums[j])}
	}).Interface().(func(int, int) bool)
	sort.SliceStable(nums, less)
	for i := range nums {
		if nums[i] != i+1 {
			t.Fatalf("sorted = %v, want [1..9]", nums)
		}
	}

	prevGC := debug.SetGCPercent(1)
	defer debug.SetGCPercent(prevGC)
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				h, err := ptrMV([]byte("gc"))
				if err != nil || h.Data != "len=2 base=40" {
					panic("unexpected method value result under GC")
				}
			}
		}()
	}
	wg.Wait()
}
