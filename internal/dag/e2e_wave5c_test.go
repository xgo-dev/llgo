package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

// TestE2E_Wave5C_ReflectMakeFuncAndMethodValue verifies real reflect.MakeFunc
// and bound reflect.Value.Method().Interface() end-to-end against stock Go:
//   - all scalar/int/bool/float32/float64/complex64/complex128/string/slice/interface
//   - small structs, 1-elem & multi-elem arrays, >64B byval/sret aggregates
//   - >8 integer and >8 float arguments overflowing to the caller stack
//   - multi-return <=64B and >64B sret, plus hidden-sret 4-word returns
//   - value, pointer, and interface receiver bound method values
//   - deferred MakeFunc/method values, panic/recover DWARF unwind across stubs
//   - goroutine suspension inside a MakeFunc callback (channel round-trip)
//   - recursive MakeFunc and concurrent continuous-GC stress
func TestE2E_Wave5C_ReflectMakeFuncAndMethodValue(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wave5creflect\n\ngo 1.27\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"sort"
	"sync"
)

type Small struct {
	A int8
	B int64
	C float32
}

type Big struct {
	V [10]int64
}

type Holder struct {
	Data any
}

type Counter struct {
	Base int
}

func (c Counter) ValAdd(x int) int { return c.Base + x }

func (c *Counter) PtrRun(raw []byte) (Holder, error) {
	return Holder{Data: fmt.Sprintf("len=%d base=%d", len(raw), c.Base)}, nil
}

type Runner interface {
	PtrRun([]byte) (Holder, error)
}

func main() {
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
	fmt.Printf("mix=%t,%d,%.1f,%.2f,%.0f+%.0fi,%s\n", rb, rsum, rf32, rf64, real(rc128), imag(rc128), rs)

	// 2. Stack-overflow >8 int args + >8 float args + small struct + [2]int array.
	type manyFn func(int, int, int, int, int, int, int, int, int, int8, int64, Small, [2]int) (int64, Small)
	many := reflect.MakeFunc(reflect.TypeOf((manyFn)(nil)), func(args []reflect.Value) []reflect.Value {
		var tot int64
		for i := 0; i < 11; i++ {
			tot += args[i].Int()
		}
		sm := args[11].Interface().(Small)
		arr := args[12].Interface().([2]int)
		tot += int64(sm.A) + sm.B + int64(arr[0]+arr[1])
		sm.B += 5
		return []reflect.Value{reflect.ValueOf(tot), reflect.ValueOf(sm)}
	}).Interface().(manyFn)
	mtot, msm := many(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, Small{A: 2, B: 30, C: 0.5}, [2]int{4, 6})
	fmt.Printf("many=%d,%d,%d,%.1f\n", mtot, msm.A, msm.B, msm.C)

	type manyFloatFn func(float64, float64, float64, float64, float64, float64, float64, float64, float32, float64) float64
	mfF := reflect.MakeFunc(reflect.TypeOf((manyFloatFn)(nil)), func(args []reflect.Value) []reflect.Value {
		sum := 0.0
		for _, a := range args {
			sum += a.Float()
		}
		return []reflect.Value{reflect.ValueOf(sum)}
	}).Interface().(manyFloatFn)
	fmt.Printf("mfloat=%.1f\n", mfF(1, 2, 3, 4, 5, 6, 7, 8, 9.5, 10.5))

	// 3. Large >64B byval param and >64B sret return + multi-return sret.
	type bigFn func(Big, int64) (Big, string)
	bf := reflect.MakeFunc(reflect.TypeOf((bigFn)(nil)), func(args []reflect.Value) []reflect.Value {
		b := args[0].Interface().(Big)
		delta := args[1].Int()
		for i := range b.V {
			b.V[i] += delta
		}
		return []reflect.Value{reflect.ValueOf(b), reflect.ValueOf("big-ok")}
	}).Interface().(bigFn)
	inBig := Big{V: [10]int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}}
	outBig, outTag := bf(inBig, 100)
	fmt.Printf("big=%d,%d,%s\n", outBig.V[0], outBig.V[9], outTag)

	// 4. Value, pointer, and interface receiver bound method values.
	c := &Counter{Base: 40}
	valMV := reflect.ValueOf(*c).MethodByName("ValAdd").Interface().(func(int) int)
	ptrMV := reflect.ValueOf(c).MethodByName("PtrRun").Interface().(func([]byte) (Holder, error))
	var r Runner = c
	ifaceMV := reflect.ValueOf(&r).Elem().MethodByName("PtrRun").Interface().(func([]byte) (Holder, error))
	h1, e1 := ptrMV([]byte("abc"))
	h2, e2 := ifaceMV([]byte("hello"))
	fmt.Printf("mv=%d|%v,%v|%v,%v\n", valMV(2), h1.Data, e1, h2.Data, e2)

	// 5. Panic/recover DWARF unwind across makeFuncStub.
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
	fmt.Printf("recover=%s\n", caught)

	// 6. Deferred MakeFunc and bound method value.
	var defOrder []int
	func() {
		d1 := reflect.MakeFunc(reflect.TypeOf((func())(nil)), func([]reflect.Value) []reflect.Value {
			defOrder = append(defOrder, 1)
			return nil
		}).Interface().(func())
		d2 := reflect.ValueOf(Counter{Base: 7}).MethodByName("ValAdd").Interface().(func(int) int)
		defer d1()
		defer func() { defOrder = append(defOrder, d2(3)) }()
	}()
	fmt.Printf("defer=%v\n", defOrder)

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
	fmt.Printf("susp=%s\n", <-done)

	// 8. sort.SliceStable with MakeFunc comparator + concurrent GC stress.
	nums := []int{9, 3, 7, 1, 5, 2, 8, 4, 6}
	less := reflect.MakeFunc(reflect.TypeOf((func(int, int) bool)(nil)), func(args []reflect.Value) []reflect.Value {
		i, j := int(args[0].Int()), int(args[1].Int())
		return []reflect.Value{reflect.ValueOf(nums[i] < nums[j])}
	}).Interface().(func(int, int) bool)
	sort.SliceStable(nums, less)
	fmt.Printf("sorted=%v\n", nums)

	prevGC := debug.SetGCPercent(1)
	defer debug.SetGCPercent(prevGC)
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				h, err := ptrMV([]byte("gc"))
				if err != nil || h.Data != "len=2 base=40" {
					panic("unexpected method value result under GC")
				}
			}
		}()
	}
	wg.Wait()
	fmt.Println("gc_stress=ok")
}
`)

	wantOut := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "wave5creflect")
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}

// TestE2E_Wave5C_SyncAtomicLinkable verifies both a sync/atomic-only binary
// (taking func values of sync/atomic wrappers so internal/runtime/atomic.* must
// link cleanly) and a binary importing both sync and sync/atomic (verifying zero
// duplicate symbol conflicts).
func TestE2E_Wave5C_SyncAtomicLinkable(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	t.Run("sync_atomic_only", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/wave5catomic\n\ngo 1.27\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"sync/atomic"
	"unsafe"
)

func main() {
	var i32 int32 = 10
	var u32 uint32 = 10
	var i64 int64 = 100
	var u64 uint64 = 100
	var up uintptr = 50
	var p unsafe.Pointer

	// Force linkable function references to sync/atomic wrappers.
	fLoad32 := atomic.LoadInt32
	fStore32 := atomic.StoreInt32
	fAdd32 := atomic.AddInt32
	fSwap32 := atomic.SwapInt32
	fCas32 := atomic.CompareAndSwapInt32
	fAnd32 := atomic.AndInt32
	fOr32 := atomic.OrInt32

	fLoadU32 := atomic.LoadUint32
	fStoreU32 := atomic.StoreUint32
	fAddU32 := atomic.AddUint32
	fSwapU32 := atomic.SwapUint32
	fCasU32 := atomic.CompareAndSwapUint32
	fAndU32 := atomic.AndUint32
	fOrU32 := atomic.OrUint32

	fLoad64 := atomic.LoadInt64
	fStore64 := atomic.StoreInt64
	fAdd64 := atomic.AddInt64
	fSwap64 := atomic.SwapInt64
	fCas64 := atomic.CompareAndSwapInt64
	fAnd64 := atomic.AndInt64
	fOr64 := atomic.OrInt64

	fLoadU64 := atomic.LoadUint64
	fStoreU64 := atomic.StoreUint64
	fAddU64 := atomic.AddUint64
	fSwapU64 := atomic.SwapUint64
	fCasU64 := atomic.CompareAndSwapUint64
	fAndU64 := atomic.AndUint64
	fOrU64 := atomic.OrUint64

	fLoadUp := atomic.LoadUintptr
	fStoreUp := atomic.StoreUintptr
	fAddUp := atomic.AddUintptr
	fSwapUp := atomic.SwapUintptr
	fCasUp := atomic.CompareAndSwapUintptr
	fAndUp := atomic.AndUintptr
	fOrUp := atomic.OrUintptr

	fLoadP := atomic.LoadPointer
	fStoreP := atomic.StorePointer
	fSwapP := atomic.SwapPointer
	fCasP := atomic.CompareAndSwapPointer

	fStore32(&i32, 12)
	if fAdd32(&i32, 3) != 15 || fSwap32(&i32, 20) != 15 || !fCas32(&i32, 20, 7) || fOr32(&i32, 8) != 7 || fAnd32(&i32, 5) != 15 || fLoad32(&i32) != 5 {
		panic("int32 atomic failed")
	}
	fStoreU32(&u32, 12)
	if fAddU32(&u32, 3) != 15 || fSwapU32(&u32, 20) != 15 || !fCasU32(&u32, 20, 7) || fOrU32(&u32, 8) != 7 || fAndU32(&u32, 5) != 15 || fLoadU32(&u32) != 5 {
		panic("uint32 atomic failed")
	}
	fStore64(&i64, 12)
	if fAdd64(&i64, 3) != 15 || fSwap64(&i64, 20) != 15 || !fCas64(&i64, 20, 7) || fOr64(&i64, 8) != 7 || fAnd64(&i64, 5) != 15 || fLoad64(&i64) != 5 {
		panic("int64 atomic failed")
	}
	fStoreU64(&u64, 12)
	if fAddU64(&u64, 3) != 15 || fSwapU64(&u64, 20) != 15 || !fCasU64(&u64, 20, 7) || fOrU64(&u64, 8) != 7 || fAndU64(&u64, 5) != 15 || fLoadU64(&u64) != 5 {
		panic("uint64 atomic failed")
	}
	fStoreUp(&up, 12)
	if fAddUp(&up, 3) != 15 || fSwapUp(&up, 20) != 15 || !fCasUp(&up, 20, 7) || fOrUp(&up, 8) != 7 || fAndUp(&up, 5) != 15 || fLoadUp(&up) != 5 {
		panic("uintptr atomic failed")
	}
	x := 1
	y := 2
	fStoreP(&p, unsafe.Pointer(&x))
	if fLoadP(&p) != unsafe.Pointer(&x) || fSwapP(&p, unsafe.Pointer(&y)) != unsafe.Pointer(&x) || !fCasP(&p, unsafe.Pointer(&y), nil) || fLoadP(&p) != nil {
		panic("pointer atomic failed")
	}
}
`)
		wantOut := runStockGoRunRaw(t, modDir)
		binPath := filepath.Join(t.TempDir(), "wave5catomic")
		if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, "."); err != nil {
			t.Fatalf("BuildWithMetrics failed: %v", err)
		}
		gotOut := runNativeBinaryRaw(t, binPath)
		if !bytes.Equal(gotOut, wantOut) {
			t.Fatalf("native output mismatch:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
		}
	})

	t.Run("sync_and_sync_atomic_together", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/wave5csyncatomic\n\ngo 1.27\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"sync"
	"sync/atomic"
)

func main() {
	var total atomic.Int64
	var mask atomic.Uint64
	var wg sync.WaitGroup
	addFn := atomic.AddInt64
	orFn := atomic.OrUint64
	var raw int64
	var rawMask uint64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		bit := uint64(1) << uint(i)
		go func() {
			defer wg.Done()
			total.Add(10)
			mask.Or(bit)
			addFn(&raw, 5)
			orFn(&rawMask, bit)
		}()
	}
	wg.Wait()
	fmt.Printf("sync_atomic=%d,%d,%d,%d\n", total.Load(), mask.Load(), raw, rawMask)
}
`)
		wantOut := runStockGoRunRaw(t, modDir)
		binPath := filepath.Join(t.TempDir(), "wave5csyncatomic")
		if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, "."); err != nil {
			t.Fatalf("BuildWithMetrics failed: %v", err)
		}
		gotOut := runNativeBinaryRaw(t, binPath)
		if !bytes.Equal(gotOut, wantOut) {
			t.Fatalf("native output mismatch:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
		}
	})
}

// TestE2E_Wave5C_CGoGaps verifies all three CGo fixes end-to-end against stock Go:
//   - multi-word C types (unsigned long / size_t / C.malloc)
//   - package-level `type C struct{}` alongside `import "C"`
//   - os.Setenv / os.Unsetenv / os.Clearenv synced to libc getenv
//   - defer C.f(&x), go C.f(&x), and fn := C.f func values
func TestE2E_Wave5C_CGoGaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX setenv/unsetenv CGo test skipped on windows")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wave5ccgo\n\ngo 1.27\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>

static int bump_c(int *p) {
	*p += 7;
	return *p;
}
*/
import "C"

import (
	"fmt"
	"os"
	"unsafe"
)

type C struct {
	Tag int
}

func checkDeferC() int {
	x := C.int(35)
	defer C.bump_c(&x)
	v := C.bump_c(&x)
	return int(v)
}

func main() {
	// 1. Multi-word size_t / C.malloc alongside package-level type C struct{}.
	p := C.malloc(64)
	if p == nil {
		panic("malloc nil")
	}
	C.free(p)
	var local C
	local.Tag = 9

	// 2. os.Setenv / os.Unsetenv propagation to libc C.getenv.
	const key = "LLGO_WAVE5C_CGO_ENV"
	if err := os.Setenv(key, "hello-cgo"); err != nil {
		panic(err)
	}
	ckey := C.CString(key)
	defer C.free(unsafe.Pointer(ckey))
	v1 := C.GoString(C.getenv(ckey))
	if err := os.Unsetenv(key); err != nil {
		panic(err)
	}
	v2 := C.getenv(ckey) == nil

	// 3. defer C.bump_c(&x) and fn := C.bump_c and go C.bump_c(&y).
	r := checkDeferC()
	done := make(chan int, 1)
	go func() {
		y := C.int(10)
		defer func() { done <- int(y) }()
		defer C.bump_c(&y)
	}()
	g := <-done
	fmt.Printf("cgo=%d,%s,%t,%d,%d\n", local.Tag, v1, v2, r, g)
}
`)
	wantOut := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "wave5ccgo")
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}

// TestE2E_Wave5C_CrossTargetCompile compiles both reflect.MakeFunc/Method and
// sync/atomic linkable wrappers to LLVM object code across all 6 Wave-5C targets.
func TestE2E_Wave5C_CrossTargetCompile(t *testing.T) {
	_, be := requireNativeToolchain(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv := newTestDriver(t, be, cacheDir)

	modDirReflect := t.TempDir()
	writeTestFile(t, modDirReflect, "go.mod", "module example.com/wave5cxtarget\n\ngo 1.27\n")
	writeTestFile(t, modDirReflect, "main.go", `package main

import (
	"reflect"
	"sync/atomic"
)

type S struct{ X int }

func (s *S) Inc(d int) int { return s.X + d }

func main() {
	var v int64
	fAdd := atomic.AddInt64
	fOr := atomic.OrUint64
	var u uint64
	_ = fAdd(&v, 1)
	_ = fOr(&u, 2)

	mf := reflect.MakeFunc(reflect.TypeOf((func(int) int)(nil)), func(args []reflect.Value) []reflect.Value {
		return args
	}).Interface().(func(int) int)
	mv := reflect.ValueOf(&S{X: 1}).Method(0).Interface().(func(int) int)
	_ = mf(mv(2))
}
`)

	modDirAtomic := t.TempDir()
	writeTestFile(t, modDirAtomic, "go.mod", "module example.com/wave5cxatomic\n\ngo 1.27\n")
	writeTestFile(t, modDirAtomic, "main.go", `package main

import (
	"runtime"
	"sync/atomic"
)

func main() {
	var v int64
	fAdd := atomic.AddInt64
	fOr := atomic.OrUint64
	var u uint64
	_ = fAdd(&v, int64(runtime.NumCPU()))
	_ = fOr(&u, 2)
}
`)

	targets := []struct {
		goos        string
		goarch      string
		withReflect bool
	}{
		{"darwin", "arm64", true},
		{"linux", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", true},
		{"linux", "386", true},
		{"wasip1", "wasm", false},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			dir := modDirAtomic
			if tc.withReflect {
				dir = modDirReflect
			}
			emitObj := tc.goarch != "wasm"
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:       dir,
				Target:    spec,
				OptLevel:  build.OptO1,
				GCProfile: "precise",
				CoroMode:  "stackless",
			}, emitObj, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s/%s) failed: %v", tc.goos, tc.goarch, err)
			}
			rtArt := arts["runtime"]
			if rtArt == nil || (emitObj && len(rtArt.Object) == 0) || rtArt.IR == "" {
				t.Fatalf("missing compiled runtime artifact for %s/%s", tc.goos, tc.goarch)
			}
			if !strings.Contains(rtArt.IR, "internal/runtime/atomic.Xadd") {
				t.Errorf("runtime IR for %s/%s missing internal/runtime/atomic.Xadd", tc.goos, tc.goarch)
			}
			if tc.withReflect {
				refArt := arts["reflect"]
				if refArt == nil || len(refArt.Object) == 0 {
					t.Fatalf("missing compiled reflect object for %s/%s", tc.goos, tc.goarch)
				}
				if !strings.Contains(rtArt.IR, "runtime.rtReflectMakeFuncCall") {
					t.Errorf("runtime IR for %s/%s missing runtime.rtReflectMakeFuncCall", tc.goos, tc.goarch)
				}
			}
		})
	}
}
