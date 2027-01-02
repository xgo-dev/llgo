package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

// TestTemplatedMapLitAndRunHoisting verifies contiguous-run uniform-shape
// table-driven map literal lowering ($mapfill), run-invariance hoisting of
// constant columns, mixed inline/templated run ordering, LinkOnce sharing for
// exported signatures vs local fallback for unexported types, top-level pkg
// init mutable-slice static map folding, and OpMemZero elision on non-zero
// zero-pad structs.
func TestTemplatedMapLitAndRunHoisting(t *testing.T) {
	src := `package maplit

type ExportedVal struct {
	Tag  string
	Code int64
}

type localVal struct {
	tag  string
	code int64
}

type paddedStruct struct {
	a byte
	b int64
}

//go:noinline
func MakeExported(tag string, code int64) ExportedVal {
	return ExportedVal{Tag: tag, Code: code}
}

//go:noinline
func makeLocal(tag string, code int64) localVal {
	return localVal{tag: tag, code: code}
}

// Top-level package var with mutable []int slice values: once-only pkg init
// folds into $mapinit with static backing tables instead of per-entry makeslice.
var PkgMutableMap = map[string][]int{
	"a": {1, 2},
	"b": {3, 4},
	"c": {5, 6},
	"d": {7, 8},
	"e": {9, 10},
	"f": {11, 12},
	"g": {13, 14},
	"h": {15, 16},
}

// Shared exported template (N >= 4) with run-invariant "untyped int" column
// hoisted out of the table into a scalar parameter and deduplicated via
// PolicyLinkOnce ("llgo.lit.$mapfill.<hash>").
func BuildSharedTemplated() map[string]ExportedVal {
	return map[string]ExportedVal{
		"k0": MakeExported("untyped int", 10),
		"k1": MakeExported("untyped int", 20),
		"k2": MakeExported("untyped int", 30),
		"k3": MakeExported("untyped int", 40),
		"k4": MakeExported("untyped int", 50),
	}
}

// Unexported types/callees stay package-local (no PolicyLinkOnce cross-pkg sym)
// and require minRun=8.
func BuildLocalTemplated() map[string]localVal {
	return map[string]localVal{
		"l0": makeLocal("x", 1),
		"l1": makeLocal("x", 2),
		"l2": makeLocal("x", 3),
		"l3": makeLocal("x", 4),
		"l4": makeLocal("x", 5),
		"l5": makeLocal("x", 6),
		"l6": makeLocal("x", 7),
		"l7": makeLocal("x", 8),
	}
}

// All-non-zero zero-pad struct elides redundant OpMemZero.
func ZeroElideNonZero(x int64) ExportedVal {
	return ExportedVal{Tag: "ok", Code: x}
}

// Struct with explicit zero field keeps OpMemZero.
func ZeroKeepWithZeroField(x int64) ExportedVal {
	return ExportedVal{Tag: "", Code: x}
}

// Struct with alignment padding keeps OpMemZero.
func ZeroKeepWithPadding(a byte, b int64) paddedStruct {
	return paddedStruct{a: a, b: b}
}
`
	pkg := buildFromSource(t, "example.com/maplit", src, nil, directive.ScopeUser, nil, nil)

	// 1. Shared templated map helper uses canonical LinkOnce symbol + hoisted scalar string param.
	var sharedFill goir.Func
	var localFill goir.Func
	var sharedInit goir.Func
	for i := range pkg.NumFuncs() {
		f := pkg.FuncAt(i)
		sym := f.Sym()
		switch {
		case strings.HasPrefix(sym, "llgo.lit.$mapfill."):
			sharedFill = f
		case strings.HasPrefix(sym, "example.com/maplit.$mapfill."):
			localFill = f
		case strings.HasPrefix(sym, "llgo.lit.$mapinit."):
			sharedInit = f
		}
	}
	if !sharedFill.Valid() {
		t.Fatal("expected canonical LinkOnce llgo.lit.$mapfill.* helper for exported template")
	}
	if !sharedFill.IsLinkOnce() {
		t.Fatalf("%s missing PolicyLinkOnce", sharedFill.Sym())
	}
	// Params: (m map, keys []string, h0 string [hoisted!], c1 []int64) -> 4 params, param 2 is string (not []string).
	if got := sharedFill.Sig().NumParams(); got != 4 {
		t.Fatalf("%s NumParams = %d, want 4 (m, keys, hoisted string, []int64)", sharedFill.Sym(), got)
	}
	if k := sharedFill.Sig().Param(2).Kind(); k != goir.TypeString {
		t.Fatalf("%s param 2 kind = %v, want TypeString (run-invariant column hoisted)", sharedFill.Sym(), k)
	}

	if !localFill.Valid() {
		t.Fatal("expected package-local example.com/maplit.$mapfill.* helper for unexported types")
	}
	if localFill.IsLinkOnce() {
		t.Fatalf("%s should NOT be PolicyLinkOnce for unexported types", localFill.Sym())
	}

	if !sharedInit.Valid() || !sharedInit.IsLinkOnce() {
		t.Fatal("expected top-level PkgMutableMap to fold into LinkOnce llgo.lit.$mapinit.*")
	}

	// 2. BuildSharedTemplated must call the $mapfill helper, NOT 5 inline OpMapAssigns.
	fnShared := pkg.Func("example.com/maplit.BuildSharedTemplated")
	if got := countOp(fnShared, goir.OpMapAssign); got != 0 {
		t.Fatalf("BuildSharedTemplated emitted %d inline OpMapAssigns, want 0", got)
	}

	// 3. OpMemZero elision soundness checks.
	if got := countOp(pkg.Func("example.com/maplit.ZeroElideNonZero"), goir.OpMemZero); got != 0 {
		t.Fatalf("ZeroElideNonZero emitted %d OpMemZero, want 0", got)
	}
	if got := countOp(pkg.Func("example.com/maplit.ZeroKeepWithZeroField"), goir.OpMemZero); got == 0 {
		t.Fatal("ZeroKeepWithZeroField must retain OpMemZero")
	}
	if got := countOp(pkg.Func("example.com/maplit.ZeroKeepWithPadding"), goir.OpMemZero); got == 0 {
		t.Fatal("ZeroKeepWithPadding must retain OpMemZero for alignment padding")
	}
}

// TestDictionaryFreeGenericShapingAndSoundness verifies dictionary-free
// shaping of pointer, interface, slice, and named-basic generic calls, while
// ensuring unsound patterns (local types, interface boxing, interface ==,
// unsafe.Sizeof, func values) are never shaped and shaped higher-order
// callbacks keep IPA ParamCallEdges intact.
func TestDictionaryFreeGenericShapingAndSoundness(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package shape

import "unsafe"

type Alpha struct{ A int }
type Beta struct{ B string }
type MyInt int

type ReaderA interface{ ReadA() int }
type ReaderB interface{ ReadB() int }

type MySlice[E any] []E

//go:noinline
func SortLike[S ~[]E, E any](s S, cmp func(a, b E) int) {
	if len(s) >= 2 && cmp(s[0], s[1]) > 0 {
		s[0], s[1] = s[1], s[0]
	}
}

//go:noinline
func Identity[T any](x T) T { return x }

//go:noinline
func OrderedMax[T ~int](a, b T) T {
	if a > b {
		return a
	}
	return b
}

// Negative 1: local type inside generic body must NOT be shaped.
//go:noinline
func WithLocalType[T any](x T) any {
	type localBox struct{ V T }
	return localBox{V: x}
}

// Negative 2: boxing T into any must NOT be shaped (dynamic RTTI depends on T).
//go:noinline
func BoxAny[T any](x T) any { return x }

// Negative 3: == on interface T must NOT collapse non-empty iface to any.
//go:noinline
func EqualCmp[T comparable](a, b T) bool { return a == b }

// Negative 4: unsafe.Sizeof(x) depends on T.
//go:noinline
func SizeOfT[T any](x T) uintptr { return unsafe.Sizeof(x) }

//go:noinline
func cmpAlpha(a, b *Alpha) int { return a.A - b.A }

//go:noinline
func cmpBeta(a, b *Beta) int { return len(a.B) - len(b.B) }

//go:noinline
func cmpRA(a, b ReaderA) int { return a.ReadA() - b.ReadA() }

//go:noinline
func cmpRB(a, b ReaderB) int { return a.ReadB() - b.ReadB() }

//go:noinline
func cmpSliceA(a, b []Alpha) int { return len(a) - len(b) }

//go:noinline
func cmpSliceB(a, b []Beta) int { return len(a) - len(b) }

func UseAll(
	as []*Alpha, bs []*Beta,
	ras []ReaderA, rbs []ReaderB,
	sas [][]Alpha, sbs [][]Beta,
	ms MySlice[*Alpha],
	mi MyInt,
	ra ReaderA, rb ReaderB,
) (uintptr, bool) {
	// Pointer shaping: []*Alpha and []*Beta both collapse to []*uint8.
	SortLike(as, cmpAlpha)
	SortLike(bs, cmpBeta)
	SortLike(ms, cmpAlpha)

	// Interface shaping: []ReaderA and []ReaderB both collapse to []any.
	SortLike(ras, cmpRA)
	SortLike(rbs, cmpRB)

	// Slice shaping: [][]Alpha and [][]Beta both collapse to [][]uint8.
	SortLike(sas, cmpSliceA)
	SortLike(sbs, cmpSliceB)

	// Named basic shaping: MyInt -> int.
	_ = OrderedMax(mi, mi+1)

	// Negative soundness cases: must stay distinct!
	_ = WithLocalType(as[0])
	_ = WithLocalType(bs[0])
	_ = BoxAny(as[0])
	_ = BoxAny(bs[0])
	eq := EqualCmp(ra, ra) && EqualCmp(rb, rb)
	sz := SizeOfT(as[0]) + SizeOfT(bs[0])

	// Taking a function value of a generic instantiation is NOT shaped.
	fnVal := Identity[*Alpha]
	_ = fnVal(as[0])

	return sz, eq
}
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/shape", src, nil)
	pkg, _, _ := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, nil)

	// Verify canonical shaped instantiations exist and redundant unshaped ones do NOT.
	wantPresent := []string{
		"example.com/shape.SortLike[[]*uint8,*uint8]",
		"example.com/shape.SortLike[[]any,any]",
		"example.com/shape.SortLike[[][]uint8,[]uint8]",
		"example.com/shape.OrderedMax[int]",
		// Negative cases stay unshaped:
		"example.com/shape.WithLocalType[*example.com/shape.Alpha]",
		"example.com/shape.WithLocalType[*example.com/shape.Beta]",
		"example.com/shape.BoxAny[*example.com/shape.Alpha]",
		"example.com/shape.BoxAny[*example.com/shape.Beta]",
		"example.com/shape.EqualCmp[example.com/shape.ReaderA]",
		"example.com/shape.EqualCmp[example.com/shape.ReaderB]",
		"example.com/shape.SizeOfT[*example.com/shape.Alpha]",
		"example.com/shape.SizeOfT[*example.com/shape.Beta]",
		"example.com/shape.Identity[*example.com/shape.Alpha]",
	}
	for _, sym := range wantPresent {
		if !pkg.Func(sym).Valid() {
			t.Errorf("missing expected instantiation %q", sym)
		}
	}

	wantAbsent := []string{
		"example.com/shape.SortLike[[]*example.com/shape.Alpha,*example.com/shape.Alpha]",
		"example.com/shape.SortLike[[]*example.com/shape.Beta,*example.com/shape.Beta]",
		"example.com/shape.SortLike[[]example.com/shape.ReaderA,example.com/shape.ReaderA]",
		"example.com/shape.SortLike[[]example.com/shape.ReaderB,example.com/shape.ReaderB]",
		"example.com/shape.SortLike[[][]example.com/shape.Alpha,[]example.com/shape.Alpha]",
		"example.com/shape.SortLike[[][]example.com/shape.Beta,[]example.com/shape.Beta]",
		"example.com/shape.OrderedMax[example.com/shape.MyInt]",
	}
	for _, sym := range wantAbsent {
		if pkg.Func(sym).Valid() {
			t.Errorf("unexpected unshaped instantiation %q (should have been shaped)", sym)
		}
	}

	// Verify IPA summary preserves scoped ParamCallEdges through OpConvert on
	// shaped higher-order callbacks (cmpAlpha/cmpBeta -> SortLike param 1).
	sum := pkg.Summary()
	useFS, ok := sum.Func("example.com/shape.UseAll")
	if !ok {
		t.Fatal("missing UseAll in package summary")
	}
	foundCmpAlpha := false
	for _, edge := range useFS.ParamCallEdges {
		if edge.Callee != "example.com/shape.SortLike[[]*uint8,*uint8]" {
			continue
		}
		for _, sa := range edge.StaticArgs {
			if sa.ParamIdx == 1 && sa.TargetSym == "example.com/shape.cmpAlpha" {
				foundCmpAlpha = true
				break
			}
		}
	}
	if !foundCmpAlpha {
		t.Errorf("UseAll missing scoped ParamCallEdge for shaped callback cmpAlpha: %+v", useFS.ParamCallEdges)
	}
}

// TestGenericShapingRejectsImplicitBoxingAndCycles verifies that every implicit
// interface-boxing site (==/!= against interface, switch case against interface,
// composite literal element/key/field, FuncLit return, range-assign into any,
// multi-value tuple forwarding) and mutual recursion cycles stay unshaped.
func TestGenericShapingRejectsImplicitBoxingAndCycles(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package shapebox

type A struct{ V int }
type B struct{ S string }

//go:noinline
func EqAny[T comparable](a any, x T) bool { return a == x }

//go:noinline
func SwitchAny[T comparable](a any, x T) bool {
	switch a {
	case x:
		return true
	}
	return false
}

//go:noinline
func SliceLitAny[T any](x T) []any { return []any{x} }

//go:noinline
func StructLitAny[T any](x T) any {
	s := struct{ v any }{v: x}
	return s.v
}

//go:noinline
func FuncLitRetAny[T any](x T) any {
	g := func() any { return x }
	return g()
}

//go:noinline
func RangeAssignAny[T any](s []T) any {
	var v any
	for _, v = range s {
	}
	return v
}

//go:noinline
func TypeSwitchCase[T any](i any) bool {
	switch i.(type) {
	case T:
		return true
	}
	return false
}

//go:noinline
func pair[T any](x T) (T, int) { return x, 1 }

//go:noinline
func RetTupleAny[T any](x T) (any, int) { return pair(x) }

//go:noinline
func mutA[T any](x T, n int) any {
	if n > 0 {
		return mutB(x, n-1)
	}
	return x
}

//go:noinline
func mutB[T any](x T, n int) any {
	if n > 0 {
		return mutA(x, n-1)
	}
	return nil
}

func UseAll(a *A, b *B, as []*A, bs []*B) {
	_ = EqAny(any(a), a)
	_ = EqAny(any(b), b)
	_ = SwitchAny(any(a), a)
	_ = SwitchAny(any(b), b)
	_ = SliceLitAny(a)
	_ = SliceLitAny(b)
	_ = StructLitAny(a)
	_ = StructLitAny(b)
	_ = FuncLitRetAny(a)
	_ = FuncLitRetAny(b)
	_ = RangeAssignAny(as)
	_ = RangeAssignAny(bs)
	_ = TypeSwitchCase[*A](a)
	_ = TypeSwitchCase[*B](b)
	_, _ = RetTupleAny(a)
	_, _ = RetTupleAny(b)
	_ = mutB(a, 1)
	_ = mutB(b, 1)
}
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/shapebox", src, nil)
	pkg, _, _ := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, nil)

	for _, name := range []string{
		"EqAny",
		"SwitchAny",
		"SliceLitAny",
		"StructLitAny",
		"FuncLitRetAny",
		"RangeAssignAny",
		"TypeSwitchCase",
		"RetTupleAny",
		"mutB",
	} {
		symA := "example.com/shapebox." + name + "[*example.com/shapebox.A]"
		symB := "example.com/shapebox." + name + "[*example.com/shapebox.B]"
		symShaped := "example.com/shapebox." + name + "[*uint8]"
		if !pkg.Func(symA).Valid() || !pkg.Func(symB).Valid() {
			t.Errorf("%s must keep distinct instantiations (%q and %q)", name, symA, symB)
		}
		if pkg.Func(symShaped).Valid() {
			t.Errorf("%s must NOT be shaped to %q", name, symShaped)
		}
	}
}

// TestTemplatedMapLitPreservesLivePkgVarMutation verifies that reads of mutable
// package variables inside templated map literals with runtime calls are never
// folded into .rodata columns or hoisted across mutating calls.
func TestTemplatedMapLitPreservesLivePkgVarMutation(t *testing.T) {
	src := `package mapmut

var Counter = 10

//go:noinline
func Bump(cur int) int {
	Counter++
	return cur * 2
}

var MutMap = map[int]int{
	1: Bump(Counter),
	2: Bump(Counter),
	3: Bump(Counter),
	4: Bump(Counter),
	5: Bump(Counter),
	6: Bump(Counter),
}
`
	pkg := buildFromSource(t, "example.com/mapmut", src, nil, directive.ScopeUser, nil, nil)

	for i := range pkg.NumFuncs() {
		sym := pkg.FuncAt(i).Sym()
		if strings.Contains(sym, ".$mapfill.") || strings.Contains(sym, ".$mapinit.") {
			t.Fatalf("mutable pkg var read across Bump() must not fold into table helper %q", sym)
		}
	}
	initFn := pkg.Func("example.com/mapmut.init")
	if !initFn.Valid() {
		t.Fatal("missing example.com/mapmut.init")
	}
	if got := countOp(initFn, goir.OpMapAssign); got != 6 {
		t.Fatalf("init emitted %d OpMapAssign, want 6 inline assignments", got)
	}
	if got := countOp(initFn, goir.OpLoad); got < 6 {
		t.Fatalf("init emitted %d OpLoad, want >= 6 live loads of Counter", got)
	}
}
