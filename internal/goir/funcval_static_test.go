package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestStaticFuncValGlobalsAndCompositeTables(t *testing.T) {
	const src = `package fvalstatic

type Handler func() int

type Counter struct {
	N int
}

func (c Counter) Val() int  { return c.N + 1 }
func (c *Counter) Ptr() int { return c.N + 2 }

type Outer struct {
	Counter
}

type Cfg struct {
	H     func() int
	Hooks []func() int
}

func f1() int     { return 10 }
func f2() int     { return 20 }
func deadFn() int { return 99 }

func id[T any](v T) T { return v }

var LiveSingle = f1
var LiveNamed = Handler(f2)
var LiveTable = [...]func() int{f1, f2}
var LiveSlice = []func() int{f1, f2}
var LiveCfg = &Cfg{
	H:     f1,
	Hooks: []func() int{f2, func() int { return f1() + 3 }},
}
var LiveMethodVal = Counter.Val
var LiveMethodPtr = (*Counter).Ptr
var LiveMethodAuto = (*Counter).Val
var LiveMethodPromoted = Outer.Val
var LiveGeneric = id[int]
var LiveLit = func() int { return f2() + 5 }
var DeadTable = [...]func() int{deadFn}
var DeadLit = func() int { return deadFn() + 1 }
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/fvalstatic", src)

	// 1. pkg.init must emit ZERO OpFuncAddr or OpStore for statically initialized func globals.
	if initFn := pkg.Func("example.com/fvalstatic.init"); initFn.Valid() && initFn.IsDefined() {
		for bi := range initFn.NumBlocks() {
			b := initFn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := initFn.Value(b.ValueID(vi))
				if v.Op() == goir.OpFuncAddr || v.Op() == goir.OpStore || v.Op() == goir.OpHeapAlloc || v.Op() == goir.OpSliceMake {
					t.Fatalf("expected static func globals to emit zero %s in init:\n%s", v.Op(), initFn.String())
				}
			}
		}
	}

	// 2. Reach.InitPure must remain true even though LiveLit/DeadLit call functions in their bodies.
	sum := pkg.Summary()
	if sum == nil || sum.Reach == nil {
		t.Fatal("missing RawSummary.Reach")
	}
	if !sum.Reach.InitPure {
		t.Fatalf("expected Reach.InitPure=true for static func/lit globals, got false (stmts=%+v)", sum.Reach.InitStmts)
	}

	// 3. Verify static relocs exist on LiveSingle, LiveNamed, LiveTable, LiveMethodVal, LiveMethodPtr, LiveMethodAuto, LiveMethodPromoted, LiveGeneric, LiveLit, DeadTable.
	for _, sym := range []string{
		"example.com/fvalstatic.LiveSingle",
		"example.com/fvalstatic.LiveNamed",
		"example.com/fvalstatic.LiveTable",
		"example.com/fvalstatic.LiveSlice",
		"example.com/fvalstatic.LiveCfg",
		"example.com/fvalstatic.LiveMethodVal",
		"example.com/fvalstatic.LiveMethodPtr",
		"example.com/fvalstatic.LiveMethodAuto",
		"example.com/fvalstatic.LiveMethodPromoted",
		"example.com/fvalstatic.LiveGeneric",
		"example.com/fvalstatic.LiveLit",
		"example.com/fvalstatic.DeadTable",
		"example.com/fvalstatic.DeadLit",
	} {
		g, ok := findGoIRGlobal(pkg, sym)
		if !ok || g.RelocsLen() == 0 {
			t.Fatalf("expected static reloc on %s, got ok=%v relocs=%+v", sym, ok, g.RelocsCopy())
		}
	}
}

func TestStaticFuncLitRollbackOnDynamicSibling(t *testing.T) {
	const src = `package fvalrollback

type Pair struct {
	Fn  func() int
	Dyn int
}

func compute() int { return 7 }

var Mixed = &Pair{
	Fn:  func() int { return 1 },
	Dyn: compute(),
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/fvalrollback", src)
	if pkg.NumGlobals() != 1 || pkg.Global(0).Sym != "example.com/fvalrollback.Mixed" {
		t.Fatalf("rollback leaked aux globals: count=%d", pkg.NumGlobals())
	}
	if pkg.Global(0).RelocsLen() != 0 {
		t.Fatalf("Mixed must remain zero-init for runtime init, got relocs=%+v", pkg.Global(0).RelocsCopy())
	}
	for i := range pkg.NumFuncs() {
		if sym := pkg.FuncAt(i).Sym(); sym == "example.com/fvalrollback.$initfunc0" {
			t.Fatalf("transactional rollback leaked static func literal %s", sym)
		}
	}
}

func TestStaticFuncValEdgeCasesValidationAndZeroSizedCaptures(t *testing.T) {
	// 1. Generic method expr, interface method expr, nil func cast, and FuncLit zero-sized captures.
	const src = `package fvaledges

type Runner interface {
	Run(int) int
}

type Box[T any] struct {
	V T
}

func (b Box[T]) Get() T { return b.V }

type ZWrap struct {
	Z struct{}
}

func (z *ZWrap) Touch() {}

func helper(x int) int          { return x + 1 }
func pair2[A, B any](a A, b B) A { return a }

var boxVal Box[int]
var IfaceExpr = Runner.Run
var GenMethodExpr = Box[int].Get
var GenPtrMethodExpr = (*Box[int]).Get
var GenPtrMethodExprDup = (*Box[int]).Get
var GenMultiArg = pair2[int, string]
var DynamicMethodVal = boxVal.Get
var DynamicFuncVar = IfaceExpr
var NilCast = (func(int) int)(nil)

func ZeroCaptureSkip() func() int {
	var z struct{}
	var a [0]int
	return func() int {
		_ = z
		_ = a
		return helper(1)
	}
}

func AddrTakenZeroCapture() func() *struct{} {
	var z struct{}
	var w ZWrap
	var arr [1]struct{}
	return func() *struct{} {
		w.Touch()
		_ = &w.Z
		_ = &arr[0]
		return &z
	}
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/fvaledges", src)
	for _, sym := range []string{
		"example.com/fvaledges.IfaceExpr",
		"example.com/fvaledges.GenMethodExpr",
		"example.com/fvaledges.GenPtrMethodExpr",
		"example.com/fvaledges.GenPtrMethodExprDup",
		"example.com/fvaledges.GenMultiArg",
	} {
		g, ok := findGoIRGlobal(pkg, sym)
		if !ok || g.RelocsLen() != 1 || g.Reloc(0).Kind != goir.GlobalRelocFuncVal {
			t.Fatalf("expected GlobalRelocFuncVal on %s, got ok=%v relocs=%+v", sym, ok, g.RelocsCopy())
		}
	}
	// MethodVal (boxVal.Get) and package var copy (DynamicFuncVar) must NOT statically fold.
	for _, sym := range []string{"example.com/fvaledges.DynamicMethodVal", "example.com/fvaledges.DynamicFuncVar"} {
		g, ok := findGoIRGlobal(pkg, sym)
		if !ok || g.RelocsLen() != 0 {
			t.Fatalf("dynamic %s must remain runtime-initialized, got ok=%v relocs=%+v", sym, ok, g.RelocsCopy())
		}
	}
	nilG, ok := findGoIRGlobal(pkg, "example.com/fvaledges.NilCast")
	if !ok || nilG.RelocsLen() != 0 {
		t.Fatalf("NilCast expected 0 relocs, got ok=%v relocs=%+v", ok, nilG.RelocsCopy())
	}

	// ZeroCaptureSkip must emit OpFuncAddr (zero OpMakeClosure) because z and a are non-address-taken zero-sized locals.
	fnSkip := pkg.Func("example.com/fvaledges.ZeroCaptureSkip")
	for bi := range fnSkip.NumBlocks() {
		b := fnSkip.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpMakeClosure {
				t.Fatalf("ZeroCaptureSkip unexpectedly emitted OpMakeClosure:\n%s", fnSkip.String())
			}
		}
	}
	// AddrTakenZeroCapture takes &z so it MUST keep OpMakeClosure to preserve pointer identity.
	fnAddr := pkg.Func("example.com/fvaledges.AddrTakenZeroCapture")
	sawMakeClo := false
	for bi := range fnAddr.NumBlocks() {
		b := fnAddr.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpMakeClosure {
				sawMakeClo = true
			}
		}
	}
	if !sawMakeClo {
		t.Fatalf("AddrTakenZeroCapture must keep OpMakeClosure for &z:\n%s", fnAddr.String())
	}

	// 2. RawSummary.Digest must incorporate GlobalFuncValSigs, and Summary() clone must isolate maps.
	sum1 := pkg.Summary()
	if sum1 == nil || sum1.Reach == nil || len(sum1.Reach.GlobalFuncValSigs) == 0 {
		t.Fatalf("expected GlobalFuncValSigs populated on summary, got %+v", sum1)
	}
	d1 := sum1.Digest()
	sum1.Reach.GlobalFuncValSigs["example.com/fvaledges.Extra"] = []goir.FuncSigTarget{
		{SigKey: "func()->()", TargetSym: "example.com/fvaledges.extra"},
	}
	d2 := sum1.Digest()
	if d1 == d2 {
		t.Fatal("RawSummary.Digest() must change when GlobalFuncValSigs changes")
	}
	sum2 := pkg.Summary()
	if _, leaked := sum2.Reach.GlobalFuncValSigs["example.com/fvaledges.Extra"]; leaked {
		t.Fatal("Summary() clone failed to isolate ReachSummary.GlobalFuncValSigs")
	}

	// 3. Verify() rejects invalid GlobalReloc.Kind and non-zero Addend on GlobalRelocFuncVal.
	pkgBadKind := goir.NewPackage("example.com/badkind", 8, 8)
	i64 := pkgBadKind.AddBasicType(goir.TypeInt64)
	gBadKind := goir.Global{Sym: "example.com/badkind.G", TypeID: i64}
	gBadKind.SetData(make([]byte, 8))
	gBadKind.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "example.com/badkind.F", Kind: goir.GlobalRelocKind(99)}})
	pkgBadKind.AddGlobal(gBadKind)
	if err := pkgBadKind.Verify(); err == nil {
		t.Fatal("expected Verify to reject invalid GlobalRelocKind")
	}

	pkgBadAdd := goir.NewPackage("example.com/badadd", 8, 8)
	i64 = pkgBadAdd.AddBasicType(goir.TypeInt64)
	gBadAdd := goir.Global{Sym: "example.com/badadd.G", TypeID: i64}
	gBadAdd.SetData(make([]byte, 8))
	gBadAdd.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "example.com/badadd.F", Addend: 4, Kind: goir.GlobalRelocFuncVal}})
	pkgBadAdd.AddGlobal(gBadAdd)
	if err := pkgBadAdd.Verify(); err == nil {
		t.Fatal("expected Verify to reject non-zero Addend on GlobalRelocFuncVal")
	}

	// 4. Imported package funcs, imported generics, Go 1.27 generic method expressions,
	//    //llgo:link pull-only native func guard, and zero-sized bound method thunk.
	const w4Src = `package fvalw4

import (
	"cmp"
	"math"
)

//llgo:link cSin C.sin
func cSin(x float64) float64 { return 0 }

type Empty struct{}
func (Empty) Ping() int { return 7 }

type Box[A any] struct{ V A }
func (b Box[A]) Map[B any](f func(A) B) Box[B] { return Box[B]{V: f(b.V)} }
func (b Box[A]) Pair[B, C any](x B, y C) (A, B, C) { return b.V, x, y }

var ImpAbs = math.Abs
var ImpLess = cmp.Less[int]
var GenMap = Box[int].Map[int64]
var GenAutoPair = (*Box[int]).Pair[int64, bool]
var NativeNotFolded func(float64) float64 = cSin

func BoundEmpty() func() int {
	var e Empty
	return e.Ping
}
`
	w4Pkg := buildWave4GoIR(t, "example.com/fvalw4", w4Src, nil)
	for _, sym := range []string{
		"example.com/fvalw4.ImpAbs",
		"example.com/fvalw4.ImpLess",
		"example.com/fvalw4.GenMap",
		"example.com/fvalw4.GenAutoPair",
	} {
		g, ok := findGoIRGlobal(w4Pkg, sym)
		if !ok || g.RelocsLen() != 1 || g.Reloc(0).Kind != goir.GlobalRelocFuncVal {
			t.Fatalf("expected GlobalRelocFuncVal on %s, got ok=%v relocs=%+v", sym, ok, g.RelocsCopy())
		}
	}
	if g, ok := findGoIRGlobal(w4Pkg, "example.com/fvalw4.NativeNotFolded"); !ok || g.RelocsLen() != 0 {
		t.Fatalf("pull-only C func must not fold into Go funcval reloc, got ok=%v relocs=%+v", ok, g.RelocsCopy())
	}
	if goir.IsZeroAllocClosure(goir.Value{}) {
		t.Fatal("IsZeroAllocClosure(invalid Value) must be false")
	}
	// Verify BoundEmpty's synthesized thunk omitted OpClosureEnv for zero-sized Empty receiver.
	thunk := w4Pkg.Func("example.com/fvalw4.BoundEmpty$mval1")
	if !thunk.Valid() {
		t.Fatal("missing BoundEmpty$mval1 thunk")
	}
	for bi := range thunk.NumBlocks() {
		b := thunk.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpClosureEnv {
				t.Fatalf("zero-sized bound method thunk must not emit OpClosureEnv:\n%s", thunk.String())
			}
		}
	}
}
