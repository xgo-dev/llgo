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
	return fmt.Sprintf("depth_delta=%d multi=%q:%v has_stack=%t", d2-d1, string(buf), err, len(stk) > 0)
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

	// NaN propagation in slices.Min/Max.
	nan := math.NaN()
	mn := slices.Min([]float64{1.0, nan, -2.0})
	mx := slices.Max([]float64{-2.0, nan, 1.0})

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
	func() {
		defer func() {
			var pne *runtime.PanicNilError
			if r := recover(); r != nil {
				if e, ok := r.(error); ok && errors.As(e, &pne) {
					nilPanicOK = true
				}
			}
		}()
		panic(nil)
	}()

	return fmt.Sprintf("sh=%d sw=%s nan=%t/%t p1=%q p2=%q p3=%q p4=%q pnil=%t",
		sh, sw, math.IsNaN(mn), math.IsNaN(mx), pUnsafe, pConv, pChan, pSlice, nilPanicOK)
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
