package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Wave5E3 verifies all Wave-5E3 compatibility fixes natively
// end-to-end against stock `go run .`:
//   - Bucket 10: TypeAssertionError.Error() formatting ("different scopes",
//     "different packages", "missing method", nil non-empty interface type).
//   - Bucket 17: Cross-package embedded types with unexported methods
//     (*pkgp.S pointer embed and pkgp.Fer interface embed).
//   - Bucket 25: Exported-only struct AssignableTo, nil-receiver value-method
//     panicwrap message (both devirtualized and polymorphic), struct equality
//     field ordering (deferred string body memequal), trailing zero-sized
//     struct field ABI, and unsafe.Pointer(reflect.Value.Pointer()) GC root.
func TestE2E_Wave5E3(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("ParityWithStockGo", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/wave5e3\n\ngo 1.24\n")

		writeTestFile(t, modDir, "pkgp/p.go", `package pkgp

type S struct {
	v int
}

func NewS(v int) *S { return &S{v: v} }
func (s *S) get() int { return s.v }

type otherS struct {
	v int
}

func (s *otherS) get() int { return s.v }
func NewOtherI(v int) I    { return &otherS{v: v} }

type I interface {
	get() int
}

//go:noinline
func CallI(i I) int { return i.get() }

type Fer interface {
	f() int
}

type fImpl int

func (x fImpl) f() int { return int(x) * 3 }

func NewFer(n int) Fer { return fImpl(n) }

func CallFer(x Fer) int { return x.f() }

type ExportedS struct {
	X, Y int
}
`)

		writeTestFile(t, modDir, "pkga/a.go", `package pkga

func MakeHidden() any {
	return struct{ x int }{x: 7}
}

type HiddenNamed struct {
	x int
}

func MakeHiddenNamed() HiddenNamed {
	return HiddenNamed{x: 9}
}
`)

		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"syscall"
	"unsafe"

	"example.com/wave5e3/pkga"
	"example.com/wave5e3/pkgp"
)

func catchError(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				msg = err.Error()
			} else {
				msg = fmt.Sprint(r)
			}
		}
	}()
	fn()
	return "<no panic>"
}

// --- Bucket 10: TypeAssertionError.Error() ---

func scopeA() any {
	type T struct{}
	return T{}
}

func scopeB(x any) {
	type T struct{}
	_ = x.(T)
}

type hasM interface {
	m()
}

type genI[T any] interface {
	T() T
}

type genImpl struct{}

func (genImpl) T() genImpl { return genImpl{} }

func testBucket10() string {
	// 1. Different scopes (issue26094)
	eScope := catchError(func() { scopeB(scopeA()) })

	// 2. Different packages (issue18911)
	ePkg := catchError(func() {
		_ = pkga.MakeHidden().(struct{ x int })
	})

	// 3. Missing method (recover3)
	eMiss := catchError(func() {
		var x any = 1
		_ = x.(hasM)
	})

	// 4. Nil non-empty interface -> concrete target (typeparam/mdempsky/16)
	eNilIfaceToConcrete := catchError(func() {
		var g genI[genImpl]
		_ = g.(genImpl)
	})

	// 5. Nil empty interface -> concrete target
	eNilAnyToConcrete := catchError(func() {
		var x any
		_ = x.(int)
	})

	// 6. Nil empty interface -> interface target (Go prints "interface is nil, not ...")
	eNilAnyToIface := catchError(func() {
		var x any
		_ = x.(hasM)
	})

	// 7. Nil non-empty interface -> interface target (Go prints "interface is nil, not ...")
	eNilIfaceToIface := catchError(func() {
		var g genI[genImpl]
		_ = g.(hasM)
	})

	return fmt.Sprintf("b10=%q|%q|%q|%q|%q|%q|%q",
		eScope, ePkg, eMiss, eNilIfaceToConcrete, eNilAnyToConcrete, eNilAnyToIface, eNilIfaceToIface)
}

// --- Bucket 17: Embedded foreign unexported methods ---

type WrapPtr struct {
	*pkgp.S
}

type WrapIface struct {
	pkgp.Fer
}

type localGetI interface {
	get() int
}

func testBucket17() string {
	// bug367: embedded *pkgp.S with unexported get()
	_ = pkgp.CallI(pkgp.NewOtherI(1))
	_ = pkgp.CallI(pkgp.NewS(1))
	w := WrapPtr{S: pkgp.NewS(42)}
	gotDirect := pkgp.CallI(w)
	var x any = w
	_, wrongPkg := x.(localGetI)
	got1 := pkgp.CallI(x.(pkgp.I))
	var xp any = &WrapPtr{S: pkgp.NewS(55)}
	got2 := pkgp.CallI(xp.(pkgp.I))

	// bug414: embedded pkgp.Fer with unexported f()
	var y any = WrapIface{Fer: pkgp.NewFer(7)}
	got3 := pkgp.CallFer(y.(pkgp.Fer))
	var yp any = &WrapIface{Fer: pkgp.NewFer(9)}
	got4 := pkgp.CallFer(yp.(pkgp.Fer))

	return fmt.Sprintf("b17=%d,%t,%d,%d,%d,%d", gotDirect, wrongPkg, got1, got2, got3, got4)
}

// --- Bucket 25: RTTI / Equality / ABI ---

type SingleVal struct {
	N int
}

func (v SingleVal) SingleF() int { return v.N + 1 }

type SingleFer interface {
	SingleF() int
}

var gSingle SingleFer = (*SingleVal)(nil)

type ValRec struct {
	N int
}

func (v ValRec) F() int { return v.N + 1 }

type OtherValRec struct {
	N int
}

func (v OtherValRec) F() int { return v.N + 2 }

type FerVal interface {
	F() int
}

//go:noinline
func callPoly(f FerVal) int {
	return f.F()
}

type Empty struct{}

type TrailingZero struct {
	A uint64
	Z Empty
}

//go:noinline
func checkTrailingZero(p0 TrailingZero, p1 uint64, p2 TrailingZero, p3 uint64) uint64 {
	return p0.A*1000 + p1*100 + p2.A*10 + p3
}

type methSlice []int

//go:noinline
func allocMethSlice(tag int) reflect.Value {
	s := make(methSlice, 2)
	s[0] = tag
	s[1] = tag + 1
	return reflect.ValueOf(s)
}

func testBucket25() string {
	// 1. bug468: bidirectional AssignableTo for exported-only structs
	tNamed := reflect.TypeOf(pkgp.ExportedS{})
	tUnnamed := reflect.TypeOf(struct{ X, Y int }{})
	a1 := tNamed.AssignableTo(tUnnamed)
	a2 := tUnnamed.AssignableTo(tNamed)
	tHiddenNamed := reflect.TypeOf(pkga.MakeHiddenNamed())
	tHiddenMain := reflect.TypeOf(struct{ x int }{})
	a3 := tHiddenNamed.AssignableTo(tHiddenMain)

	// 2. issue19040: panicwrap on devirtualized, polymorphic, and anonymous promoted nil pointer
	eDevirt := catchError(func() {
		_ = gSingle.SingleF()
	})
	_ = callPoly(OtherValRec{N: 1})
	ePoly := catchError(func() {
		var f FerVal = (*ValRec)(nil)
		_ = callPoly(f)
	})
	type anonWrap = struct{ *pkgp.S }
	eAnonWrap := catchError(func() {
		var w any = (*anonWrap)(nil)
		_ = pkgp.CallI(w.(pkgp.I))
	})

	// 3. issue8606b: struct equality compares scalar fields before string body
	pagesize := syscall.Getpagesize()
	mem, err := syscall.Mmap(-1, 0, pagesize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	if err := syscall.Mprotect(mem, syscall.PROT_NONE); err != nil {
		panic(err)
	}
	badStr := unsafe.String(&mem[0], 4)
	type StrThenInt struct {
		s string
		i int
	}
	eqDiffInt := StrThenInt{s: badStr, i: 1} == StrThenInt{s: "abcd", i: 2}
	eqDiffLen := StrThenInt{s: badStr, i: 1} == StrThenInt{s: "ab", i: 1}
	eqSamePtr := StrThenInt{s: badStr, i: 1} == StrThenInt{s: badStr, i: 1}

	type StrThenAny struct {
		s string
		a any
	}
	var eqAnySink bool
	eqAnyPanic := catchError(func() {
		eqAnySink = StrThenAny{s: "ab", a: []int{1}} == StrThenAny{s: "ab", a: []int{1}}
	})
	eqAnyNoPanic := StrThenAny{s: "ab", a: []int{1}} == StrThenAny{s: "cd", a: []int{1}}
	if eqAnySink {
		panic("unexpected equal")
	}

	// 4. abi/fuzz_trailing_zero_field: trailing zero-sized struct field ABI
	tzSum := checkTrailingZero(TrailingZero{A: 3}, 4, TrailingZero{A: 5}, 6)

	// 5. issue15329: unsafe.Pointer(reflect.Value.Pointer()) GC root liveness
	p := unsafe.Pointer(allocMethSlice(17).Pointer())
	runtime.GC()
	gotElem0 := *(*int)(p)
	gotElem1 := *(*int)(unsafe.Add(p, unsafe.Sizeof(int(0))))

	return fmt.Sprintf("b25=%t,%t,%t|%q|%q|%q|%t,%t,%t,%t,%t|%d|%d,%d",
		a1, a2, a3,
		eDevirt, ePoly, eAnonWrap,
		eqDiffInt, eqDiffLen, eqSamePtr,
		eqAnyPanic != "<no panic>", eqAnyNoPanic,
		tzSum, gotElem0, gotElem1)
}

func main() {
	fmt.Println(testBucket10())
	fmt.Println(testBucket17())
	fmt.Println(testBucket25())
}
`)

		wantOut := runStockGoRunRaw(t, modDir)

		binPath := filepath.Join(t.TempDir(), "wave5e3_parity")
		cfg := build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}
		if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
			t.Fatalf("BuildWithMetrics failed: %v", err)
		}
		gotOut := runNativeBinaryRaw(t, binPath)
		if !bytes.Equal(gotOut, wantOut) {
			t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
		}
	})

	t.Run("MinimalTypeAssertionErrorRecovery", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/wave5e3_min\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "runtime"

type needFoo interface {
	Foo()
}

func main() {
	defer func() {
		r := recover()
		tae, ok := r.(*runtime.TypeAssertionError)
		if !ok {
			panic("expected *runtime.TypeAssertionError")
		}
		println(tae.Error())
	}()
	var x any = 1
	_ = x.(needFoo)
}
`)
		outBin := filepath.Join(t.TempDir(), "wave5e3_min")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		got := runNativeBinary(t, outBin)
		if !strings.Contains(got, "interface conversion:") || !strings.Contains(got, "missing method Foo") {
			t.Fatalf("unexpected TypeAssertionError output: %q", got)
		}
	})
}
