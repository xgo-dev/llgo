package gotest

import (
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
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
		defer close(done)
		defer counter.Add(-2)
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

	deadline := time.Now().Add(5 * time.Second)
	for yields := 0; goDone.Load() != 60 || counter.Load() != 6; yields++ {
		if time.Now().After(deadline) {
			break
		}
		if yields < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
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

type reflectRegBig struct {
	A, B, C, D, E, F, G, H, I int64   // 72 B (fits Go 9 int regs)
	X0, X1, X2, X3, X4        float64 // +40 B
	X5, X6, X7, X8, X9        float64 // +40 B
	X10, X11, X12, X13, X14   float64 // +40 B = 192 B total (> 160 B Win64 inline scratch)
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

	// reflect.MakeFunc with [4096]byte argument: direct call AND reflect.Value.Call.
	mkV := reflect.MakeFunc(reflect.TypeOf(hugeFn), func(args []reflect.Value) []reflect.Value {
		b := args[0].Interface().([4096]byte)
		extra := int(args[1].Int())
		return []reflect.Value{reflect.ValueOf(int(b[0]) + int(b[4095]) + extra)}
	})
	mk := mkV.Interface().(func([4096]byte, int) int)
	if got := mk(buf, 6); got != 60 {
		t.Fatalf("wide MakeFunc([4096]byte) direct = %d, want 60", got)
	}
	res = mkV.Call([]reflect.Value{reflect.ValueOf(buf), reflect.ValueOf(6)})
	if got := res[0].Int(); got != 60 {
		t.Fatalf("wide MakeFunc([4096]byte) Call = %d, want 60", got)
	}

	// Tier 4: [8192]byte and [16384]byte arguments.
	var buf8k [8192]byte
	buf8k[0] = 5
	buf8k[4096] = 9
	buf8k[8191] = 13
	huge8kFn := func(b [8192]byte, extra int) int {
		return int(b[0]) + int(b[4096]) + int(b[8191]) + extra
	}
	res = reflect.ValueOf(huge8kFn).Call([]reflect.Value{
		reflect.ValueOf(buf8k), reflect.ValueOf(3),
	})
	if got := res[0].Int(); got != 30 {
		t.Fatalf("wide [8192]byte Call = %d, want 30", got)
	}

	var buf16k [16384]byte
	buf16k[0] = 3
	buf16k[8192] = 7
	buf16k[16383] = 11
	huge16kFn := func(b [16384]byte, extra int) int {
		return int(b[0]) + int(b[8192]) + int(b[16383]) + extra
	}
	res = reflect.ValueOf(huge16kFn).Call([]reflect.Value{
		reflect.ValueOf(buf16k), reflect.ValueOf(19),
	})
	if got := res[0].Int(); got != 40 {
		t.Fatalf("wide tier-4 [16384]byte Call = %d, want 40", got)
	}

	// Register-assigned >160B struct (exercises dynamic Win64 winScratchDyn + non-Win64 byval copy).
	regBig := reflectRegBig{
		A: 1, B: 2, C: 3, D: 4, E: 5, F: 6, G: 7, H: 8, I: 9,
		X0: 10, X14: 20,
	}
	regBigFn := func(x reflectRegBig, tail int) int64 {
		return x.A + x.I + int64(x.X0) + int64(x.X14) + int64(tail)
	}
	res = reflect.ValueOf(regBigFn).Call([]reflect.Value{
		reflect.ValueOf(regBig), reflect.ValueOf(5),
	})
	if got := res[0].Int(); got != 45 {
		t.Fatalf("reg-assigned 192B struct Call = %d, want 45", got)
	}

	// Many scalar arguments (> 16 stack words on all targets including Win64/arm64/amd64/386/arm).
	manyArgsFn := func(
		a0, a1, a2, a3, a4, a5, a6, a7, a8, a9,
		a10, a11, a12, a13, a14, a15, a16, a17, a18, a19,
		a20, a21, a22, a23, a24, a25 int,
	) int {
		return a0 + a7 + a15 + a20 + a25
	}
	manyIn := make([]reflect.Value, 26)
	for i := range manyIn {
		manyIn[i] = reflect.ValueOf(i + 1)
	}
	res = reflect.ValueOf(manyArgsFn).Call(manyIn)
	if got := res[0].Int(); got != 1+8+16+21+26 {
		t.Fatalf("26-arg scalar Call = %d, want %d", got, 1+8+16+21+26)
	}

	// Large sret return: zero-arg -> [4096]byte.
	prod4k := func() [4096]byte {
		var out [4096]byte
		out[0] = 21
		out[2048] = 34
		out[4095] = 55
		return out
	}
	res = reflect.ValueOf(prod4k).Call(nil)
	got4k := res[0].Interface().([4096]byte)
	if got4k[0] != 21 || got4k[2048] != 34 || got4k[4095] != 55 {
		t.Fatalf("large sret [4096]byte Call = (%d,%d,%d), want (21,34,55)", got4k[0], got4k[2048], got4k[4095])
	}

	// Combined wide arg + large multi-return sret: ([4096]byte, byte) -> ([4096]byte, int).
	xform4k := func(in [4096]byte, delta byte) ([4096]byte, int) {
		out := in
		out[0] += delta
		out[4095] += delta
		return out, int(out[0]) + int(out[2048]) + int(out[4095])
	}
	res = reflect.ValueOf(xform4k).Call([]reflect.Value{
		reflect.ValueOf(buf), reflect.ValueOf(byte(5)),
	})
	got4k = res[0].Interface().([4096]byte)
	if got4k[0] != 18 || got4k[2048] != 29 || got4k[4095] != 46 || res[1].Int() != 93 {
		t.Fatalf("wide arg+sret ([4096]byte,int) = (%d,%d,%d,%d), want (18,29,46,93)", got4k[0], got4k[2048], got4k[4095], res[1].Int())
	}

	// reflect.MakeFunc with [4096]byte arg AND [4096]byte return (direct + Call).
	mkRetV := reflect.MakeFunc(reflect.TypeOf(xform4k), func(args []reflect.Value) []reflect.Value {
		in := args[0].Interface().([4096]byte)
		delta := byte(args[1].Uint())
		in[0] += delta
		in[4095] += delta
		sum := int(in[0]) + int(in[2048]) + int(in[4095])
		return []reflect.Value{reflect.ValueOf(in), reflect.ValueOf(sum)}
	})
	mkRet := mkRetV.Interface().(func([4096]byte, byte) ([4096]byte, int))
	got4k, gotSum := mkRet(buf, 2)
	if got4k[0] != 15 || got4k[4095] != 43 || gotSum != 87 {
		t.Fatalf("MakeFunc [4096]byte->([4096]byte,int) direct = (%d,%d,%d), want (15,43,87)", got4k[0], got4k[4095], gotSum)
	}
	res = mkRetV.Call([]reflect.Value{reflect.ValueOf(buf), reflect.ValueOf(byte(2))})
	got4k = res[0].Interface().([4096]byte)
	if got4k[0] != 15 || got4k[4095] != 43 || res[1].Int() != 87 {
		t.Fatalf("MakeFunc [4096]byte->([4096]byte,int) Call = (%d,%d,%d), want (15,43,87)", got4k[0], got4k[4095], res[1].Int())
	}

	// Large sret tier 2: [8192]byte and [16384]byte returns.
	prod8k := func(seed byte) [8192]byte {
		var out [8192]byte
		out[0] = seed
		out[4096] = seed + 3
		out[8191] = seed + 6
		return out
	}
	res = reflect.ValueOf(prod8k).Call([]reflect.Value{reflect.ValueOf(byte(30))})
	got8k := res[0].Interface().([8192]byte)
	if got8k[0] != 30 || got8k[4096] != 33 || got8k[8191] != 36 {
		t.Fatalf("large sret [8192]byte Call = (%d,%d,%d), want (30,33,36)", got8k[0], got8k[4096], got8k[8191])
	}

	prod16k := func(seed byte) [16384]byte {
		var out [16384]byte
		out[0] = seed
		out[8192] = seed + 1
		out[16383] = seed + 2
		return out
	}
	res = reflect.ValueOf(prod16k).Call([]reflect.Value{reflect.ValueOf(byte(70))})
	got16k := res[0].Interface().([16384]byte)
	if got16k[0] != 70 || got16k[8192] != 71 || got16k[16383] != 72 {
		t.Fatalf("large sret [16384]byte Call = (%d,%d,%d), want (70,71,72)", got16k[0], got16k[8192], got16k[16383])
	}

	// Suspending callee invoked across wide-stack reflect.Value.Call (int return + [4096]byte return).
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

	suspSRetCh := make(chan byte, 1)
	suspRetFn := func(b [4096]byte) [4096]byte {
		v := <-suspSRetCh
		b[0] += v
		b[4095] += v
		return b
	}
	go func() {
		suspSRetCh <- 9
	}()
	res = reflect.ValueOf(suspRetFn).Call([]reflect.Value{reflect.ValueOf(buf)})
	got4k = res[0].Interface().([4096]byte)
	if got4k[0] != 22 || got4k[2048] != 29 || got4k[4095] != 50 {
		t.Fatalf("wide suspending Call([4096]byte)->[4096]byte = (%d,%d,%d), want (22,29,50)", got4k[0], got4k[2048], got4k[4095])
	}

	// Fail closed on oversized sret (> 16 KiB) rather than overflowing stack memory.
	overRetFn := func() [32768]byte {
		var out [32768]byte
		out[0] = 1
		out[32767] = 2
		return out
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("oversized [32768]byte sret Call did not panic")
			}
		}()
		reflect.ValueOf(overRetFn).Call(nil)
	}()

	// Fail closed on oversized stack argument (> 16 KiB) on non-Win64 targets
	// (Win64 passes > 64 B aggregates via 1-word hidden pointers).
	if !(runtime.GOOS == "windows" && runtime.GOARCH == "amd64") {
		var overArg [32768]byte
		overArg[0] = 1
		overArgFn := func(b [32768]byte) byte { return b[0] }
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatal("oversized [32768]byte arg Call did not panic")
				}
			}()
			reflect.ValueOf(overArgFn).Call([]reflect.Value{reflect.ValueOf(overArg)})
		}()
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
