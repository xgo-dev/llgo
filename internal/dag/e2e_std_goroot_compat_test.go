package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_StdGorootCompatWave3 verifies the Wave-3 stdlib & GOROOT compatibility
// fixes natively against stock Go:
//  1. abi.Type.Str Go-syntax formatting + Name/PkgPath (reflect, fmt %T, binary)
//  2. Go 1.26 new(expr) initializing heap allocations (net/url.URL.Clone)
//  3. Local named types inside instantiated generic functions (net doBlockingWithCtx)
//  4. Real runtime.Callers / Caller / CallersFrames / FuncForPC / Stack unwinding
//  5. Generic min/max NaN propagation, untyped float/complex shift counts,
//     embedded-field composite literals, interface-vs-bool switch, unsafe.Slice/String
//     runtime checks, slice-to-array panic messages, makechan/makeslice panics, and
//     runtime.PanicNilError on panic(nil).
func TestE2E_StdGorootCompatWave3(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/stdgorootw3\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"unsafe"
)

func doGenericLocal[T any](fn func() (T, error)) (T, error) {
	type result struct {
		res T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		var r result
		r.res, r.err = fn()
		ch <- r
	}()
	r := <-ch
	return r.res, r.err
}

func testReflectNames() string {
	type LocalThing struct{ V int }
	var items = []any{
		(*binary.ByteOrder)(nil),
		LocalThing{},
		[]byte(nil),
		map[string]*LocalThing(nil),
		(func(int, ...string) (int, error))(nil),
		struct{ A int; b string `+"`json:\"b\"`"+` }{},
		(*any)(nil),
		(*io.Reader)(nil),
	}
	var parts []string
	for _, x := range items {
		rt := reflect.TypeOf(x)
		parts = append(parts, fmt.Sprintf("%s|%s|%s", rt.String(), rt.Name(), rt.PkgPath()))
	}
	return strings.Join(parts, " ; ")
}

func testNewExprAndURLClone() string {
	u := &url.URL{
		Scheme:   "https",
		User:     url.UserPassword("alice", "secret"),
		Host:     "example.com",
		Path:     "/v1/items",
		RawQuery: "a=1&b=2",
	}
	c := u.Clone()
	if c == u || c.User == u.User {
		panic("clone aliased pointer")
	}
	c.Host = "other.test"
	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		panic(err)
	}
	_ = ln.Close()
	return fmt.Sprintf("orig=%s clone=%s listen=ok", u.String(), c.String())
}

func testGenericLocalType() string {
	s, err := doGenericLocal[[]int](func() ([]int, error) {
		return []int{10, 20, 30}, nil
	})
	return fmt.Sprintf("gen=%v:%v", s, err)
}

//go:noinline
func depthHelper(pc []uintptr) int {
	n := runtime.Callers(0, pc)
	frames := runtime.CallersFrames(pc[:n])
	d := 0
	for more := true; more; {
		_, more = frames.Next()
		d++
	}
	return d
}

//go:noinline
func depthWrapper(pc []uintptr) int {
	d := depthHelper(pc)
	return d + 100
}

func testCallersAndMultiFlatten() string {
	pc := make([]uintptr, 64)
	d1 := depthHelper(pc)
	d2 := depthWrapper(pc) - 100
	if d2 != d1+1 {
		panic(fmt.Sprintf("call depth mismatch: d1=%d d2=%d", d1, d2))
	}
	var mr io.Reader = io.MultiReader(strings.NewReader("hi"))
	for range 50 {
		mr = io.MultiReader(mr)
	}
	buf, err := io.ReadAll(mr)
	stk := debug.Stack()

	// Verify runtime.Stack strictly bounds writes to len(buf) even when cap(buf) >> len(buf).
	rawBuf := make([]byte, 4096)
	for i := range rawBuf {
		rawBuf[i] = 0xAA
	}
	nShort := runtime.Stack(rawBuf[:4], false)
	if nShort <= 0 || nShort > 4 {
		panic(fmt.Sprintf("Stack(buf[:4]) returned %d, want 1..4", nShort))
	}
	for i := 4; i < len(rawBuf); i++ {
		if rawBuf[i] != 0xAA {
			panic(fmt.Sprintf("Stack wrote past len(buf) at index %d: got 0x%x", i, rawBuf[i]))
		}
	}
	if runtime.Stack(nil, false) != 0 || runtime.Stack(rawBuf[:0], false) != 0 {
		panic("Stack on zero-len buffer returned non-zero")
	}

	// Verify runtime.Stack reports the spawned goroutine's ID (not hardcoded "goroutine 1").
	gStackCh := make(chan string, 1)
	go func() {
		b := make([]byte, 256)
		n := runtime.Stack(b, false)
		gStackCh <- string(b[:n])
	}()
	gStack := <-gStackCh
	if !strings.HasPrefix(gStack, "goroutine ") || strings.HasPrefix(gStack, "goroutine 1 ") {
		panic(fmt.Sprintf("spawned goroutine Stack header invalid: %q", gStack))
	}

	// Verify runtime.Caller returns valid PC + memoized FuncForPC and false on excessive skip.
	cpc, _, _, cok := runtime.Caller(0)
	if !cok || cpc == 0 {
		panic(fmt.Sprintf("Caller(0) failed: pc=%x ok=%v", cpc, cok))
	}
	fn1 := runtime.FuncForPC(cpc)
	fn2 := runtime.FuncForPC(cpc)
	if fn1 == nil || fn1.Entry() == 0 || fn1 != fn2 {
		panic(fmt.Sprintf("FuncForPC not memoized or empty: fn1=%v fn2=%v", fn1, fn2))
	}
	if badPC, _, _, badOK := runtime.Caller(10000); badOK || badPC != 0 {
		panic(fmt.Sprintf("Caller(10000) = (%x, %v), want (0, false)", badPC, badOK))
	}

	return fmt.Sprintf("depth_delta=%d multi=%q:%v has_stack=%t short=%d", d2-d1, string(buf), err, len(stk) > 0, nShort)
}

func catchPanicMsg(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				msg = e.Error()
			} else {
				msg = fmt.Sprint(r)
			}
		}
	}()
	fn()
	return "no-panic"
}

func testLanguageEdgeCases() string {
	// Untyped float/complex shifts.
	x := 1
	sh := (x << 1.) + (x << (1 + 0i)) + (x << (math.MaxUint + 0.))

	// Tagless switch on interface(bool).
	sw := "bad"
	switch b := any(true); {
	case b:
		sw = "good"
	}

	// NaN propagation and signed-zero semantics in builtin min/max (float64 & float32).
	nan := math.NaN()
	mn := slices.Min([]float64{1.0, nan, -2.0})
	mx := slices.Max([]float64{-2.0, nan, 1.0})
	pz64 := math.Copysign(0, 1)
	nz64 := math.Copysign(0, -1)
	pz32 := float32(pz64)
	nz32 := float32(nz64)
	nan32 := float32(nan)
	inf64 := math.Inf(1)
	ninf64 := math.Inf(-1)
	szSummary := fmt.Sprintf("f64min=%t/%t/%t/%t f64max=%t/%t/%t/%t f32min=%t/%t f32max=%t/%t f64tri=%t/%t f64nan=%t/%t/%t f32nan=%t/%t f64inf=%v/%v",
		math.Signbit(min(pz64, nz64)),
		math.Signbit(min(nz64, pz64)),
		math.Signbit(min(pz64, pz64)),
		math.Signbit(min(nz64, nz64)),
		math.Signbit(max(nz64, pz64)),
		math.Signbit(max(pz64, nz64)),
		math.Signbit(max(pz64, pz64)),
		math.Signbit(max(nz64, nz64)),
		math.Signbit(float64(min(pz32, nz32))),
		math.Signbit(float64(min(nz32, pz32))),
		math.Signbit(float64(max(nz32, pz32))),
		math.Signbit(float64(max(pz32, nz32))),
		math.Signbit(min(pz64, 5.0, nz64)),
		math.Signbit(max(nz64, -5.0, pz64)),
		math.IsNaN(min(nan, pz64, nz64)),
		math.IsNaN(min(pz64, nz64, nan)),
		math.IsNaN(max(nan, nz64, pz64)),
		math.IsNaN(float64(min(pz32, nan32))),
		math.IsNaN(float64(max(nan32, nz32))),
		min(ninf64, inf64, pz64),
		max(ninf64, inf64, nz64),
	)

	// Runtime checks: unsafe.Slice, slice->array, makechan, makeslice, panic(nil).
	neg := -1
	pUnsafe := catchPanicMsg(func() { _ = unsafe.Slice((*byte)(nil), 1) })
	pConv := catchPanicMsg(func() {
		s := make([]byte, 3)
		_ = [5]byte(s)
	})
	pChan := catchPanicMsg(func() { _ = make(chan int, neg) })
	pSlice := catchPanicMsg(func() { _ = make([]int, 0, neg) })
	var nilPanicOK bool
	var nilPanicMsg string
	func() {
		defer func() {
			var pne *runtime.PanicNilError
			if r := recover(); r != nil {
				if e, ok := r.(error); ok && errors.As(e, &pne) {
					nilPanicOK = true
					nilPanicMsg = pne.Error()
				}
			}
		}()
		panic(nil)
	}()

	return fmt.Sprintf("sh=%d sw=%s nan=%t/%t %s p1=%q p2=%q p3=%q p4=%q pnil=%t:%q",
		sh, sw, math.IsNaN(mn), math.IsNaN(mx), szSummary, pUnsafe, pConv, pChan, pSlice, nilPanicOK, nilPanicMsg)
}

func main() {
	fmt.Println(testReflectNames())
	fmt.Println(testNewExprAndURLClone())
	fmt.Println(testGenericLocalType())
	fmt.Println(testCallersAndMultiFlatten())
	fmt.Println(testLanguageEdgeCases())
}
`)

	want := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "stdgorootw3")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	got := runNativeBinaryRaw(t, res.OutputPath)
	if !bytes.Equal(got, want) {
		t.Fatalf("output mismatch:\ngot:\n%s\nwant:\n%s", string(got), string(want))
	}
}
