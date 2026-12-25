package goir_test

import (
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestBuildTargetABIStructsAlign64HostLayoutAndRecursiveTypes(t *testing.T) {
	atomicPkg := makeStubPkg("sync/atomic", "atomic", func(p *gotypes.Package) {
		a64TN := gotypes.NewTypeName(0, p, "align64", nil)
		a64Named := gotypes.NewNamed(a64TN, gotypes.NewStruct(nil, nil), nil)
		p.Scope().Insert(a64TN)

		i64TN := gotypes.NewTypeName(0, p, "Int64", nil)
		i64Struct := gotypes.NewStruct([]*gotypes.Var{
			gotypes.NewField(0, p, "_", a64Named, false),
			gotypes.NewField(0, p, "v", gotypes.Typ[gotypes.Int64], false),
		}, nil)
		gotypes.NewNamed(i64TN, i64Struct, nil)
		p.Scope().Insert(i64TN)
	})
	structsPkg := makeStubPkg("structs", "structs", func(p *gotypes.Package) {
		tn := gotypes.NewTypeName(0, p, "HostLayout", nil)
		gotypes.NewNamed(tn, gotypes.NewStruct(nil, nil), nil)
		p.Scope().Insert(tn)
	})
	imp := fakeImporter{pkgs: map[string]*gotypes.Package{
		"sync/atomic": atomicPkg,
		"structs":     structsPkg,
	}}

	t.Run("Linux386FuncValAndAlign64AndEmbeddedAndCycles", func(t *testing.T) {
		spec386, err := target.Resolve("linux", "386", "")
		if err != nil {
			t.Fatalf("target.Resolve(linux/386): %v", err)
		}
		src := `package abi386

import "sync/atomic"

type FuncAndByte struct {
	F func()
	B byte
}

type Aligned64 struct {
	B byte
	X atomic.Int64
}

type Base struct {
	V int32
}

func (b *Base) Value() int32 { return b.V }

type Derived struct {
	*Base
	Extra int32
}

type Node struct {
	Val  int32
	Next *Node
}

type CycleA struct {
	P *CycleB
}

type CycleB struct {
	A CycleA
}

type RecurFunc func(RecurFunc)

type SelfIface interface {
	Self() SelfIface
}

type AnonCycle struct {
	P *struct {
		X AnonCycle
	}
}

func Inspect(fb FuncAndByte, a Aligned64, d Derived, n *Node, ca CycleA, rf RecurFunc, si SelfIface, ac AnonCycle) int32 {
	if n != nil && n.Next != nil {
		return n.Val + n.Next.Val
	}
	if ca.P != nil {
		return int32(fb.B)
	}
	if rf != nil {
		rf(nil)
	}
	if si != nil {
		_ = si.Self()
	}
	if ac.P != nil {
		return d.V + d.Value() + d.Extra
	}
	return d.Extra
}
`
		pkg := buildFromSource(t, "example.com/abi386", src, spec386, directive.ScopeUser, imp, nil)
		if pkg.WordSize() != 4 || pkg.AddrSize() != 4 {
			t.Fatalf("expected 4/4 word/addr size on linux/386, got %d/%d", pkg.WordSize(), pkg.AddrSize())
		}

		fn := pkg.Func("example.com/abi386.Inspect")
		sig := fn.Sig()

		// Param 0: struct{ F func(); B byte } on linux/386 -> Size=8, Align=4, Offsets=[0,4], F.Size=4 (1-word *funcval!).
		fbT := sig.Param(0)
		if fbT.Size() != 8 || fbT.Align() != 4 || fbT.Field(0).Offset != 0 || fbT.Field(1).Offset != 4 || fbT.FieldType(0).Size() != 4 {
			t.Fatalf("FuncAndByte layout mismatch on linux/386: size=%d align=%d f0=(off=%d sz=%d) f1=(off=%d)",
				fbT.Size(), fbT.Align(), fbT.Field(0).Offset, fbT.FieldType(0).Size(), fbT.Field(1).Offset)
		}

		// Param 1: struct{ B byte; X atomic.Int64 } on linux/386 -> Align=8, Offsets=[0,8], Size=16.
		a64T := sig.Param(1)
		if a64T.Align() != 8 || a64T.Size() != 16 || a64T.Field(0).Offset != 0 || a64T.Field(1).Offset != 8 {
			t.Fatalf("Aligned64 layout mismatch on linux/386: size=%d align=%d offsets=[%d,%d]",
				a64T.Size(), a64T.Align(), a64T.Field(0).Offset, a64T.Field(1).Offset)
		}
		if xT := a64T.FieldType(1); xT.Align() != 8 || xT.Size() != 8 || xT.FieldType(0).Align() != 8 {
			t.Fatalf("sync/atomic.Int64/align64 layout mismatch on linux/386: Int64=(sz=%d al=%d) align64.al=%d",
				xT.Size(), xT.Align(), xT.FieldType(0).Align())
		}

		// Verify zero duplicate TypeIDs for identical named/basic types.
		seenNamed := make(map[string]goir.TypeID)
		for id := goir.TypeID(1); int(id) < pkg.NumTypes(); id++ {
			ty := pkg.Type(id)
			if ty.Name() != "" {
				if prev, dup := seenNamed[ty.Name()]; dup {
					t.Fatalf("duplicate TypeID for named type %q: %d and %d", ty.Name(), prev, id)
				}
				seenNamed[ty.Name()] = id
			}
		}
	})

	t.Run("Windows386HostLayout", func(t *testing.T) {
		specWin386, err := target.Resolve("windows", "386", "")
		if err != nil {
			t.Fatalf("target.Resolve(windows/386): %v", err)
		}
		src := `package winhost

import "structs"

type HostRecord struct {
	_ structs.HostLayout
	B byte
	X float64
}

type GoRecord struct {
	B byte
	X float64
}

func Use(h HostRecord, g GoRecord) float64 {
	return h.X + g.X + float64(h.B) + float64(g.B)
}
`
		pkg := buildFromSource(t, "example.com/winhost", src, specWin386, directive.ScopeUser, imp, nil)
		sig := pkg.Func("example.com/winhost.Use").Sig()
		hT := sig.Param(0)
		gT := sig.Param(1)

		// Windows/386: HostLayout aligns float64 to 8 (Size=16, X@8), while Go ABI aligns float64 to 4 (Size=12, X@4).
		if !hT.HasHostLayout() || hT.Align() != 8 || hT.Size() != 16 || hT.Field(2).Offset != 8 {
			t.Fatalf("HostRecord layout mismatch on windows/386: host=%v size=%d align=%d X.off=%d",
				hT.HasHostLayout(), hT.Size(), hT.Align(), hT.Field(2).Offset)
		}
		if gT.HasHostLayout() || gT.Align() != 4 || gT.Size() != 12 || gT.Field(1).Offset != 4 {
			t.Fatalf("GoRecord layout mismatch on windows/386: host=%v size=%d align=%d X.off=%d",
				gT.HasHostLayout(), gT.Size(), gT.Align(), gT.Field(1).Offset)
		}
	})
}

func TestBuildSlicesStringsMapsInterfacesClosuresBuiltinsAndGenerics(t *testing.T) {
	src := `package feat

import "unsafe"

type Adder interface {
	Add(int) int
}

type IntAdder struct {
	Base int
}

func (a *IntAdder) Add(x int) int {
	return a.Base + x
}

func NewAdder(base int) Adder {
	return &IntAdder{Base: base}
}

func CallAdder(a Adder, x int) int {
	return a.Add(x)
}

func TypeSwitchAndAssert(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int32, int64:
		if _, ok := x.(int32); ok {
			return 32
		}
		return 64
	case Adder:
		return x.Add(1)
	case nil:
		return 0
	default:
		return -1
	}
}

func SlicesStringsMaps() int {
	s := make([]int, 2, 4)
	s[0] = 10
	s[1] = 20
	s = append(s, 30, 40)
	s2 := []int{1: 5, 3: 7}
	s = append(s, s2...)
	sub := s[1:3:4]
	dst := make([]int, len(sub))
	n := copy(dst, sub)
	total := n + cap(sub)
	for i, v := range dst {
		total += i + v
	}
	clear(dst)

	str := "hello" + "!"
	b := []byte(str)
	str2 := string(b)
	total += len(str2) + int(str2[0]) + len(str2[1:3])
	for i, r := range str2 {
		total += i + int(r)
	}

	m := map[string]int{"a": 1, "b": 2}
	m["c"] = 3
	m["a"] += 10
	m["b"]++
	if v, ok := m["a"]; ok {
		total += v
	}
	for k, v := range m {
		total += len(k) + v
	}
	delete(m, "b")
	total += len(m)
	clear(m)

	for i := range 4 {
		total += i
	}
	return total
}

func ClosuresAndMethods(start int) int {
	acc := start
	inc := func(d int) int {
		inner := func() int {
			acc += d
			return acc
		}
		return inner()
	}
	r1 := inc(5)
	a := &IntAdder{Base: 10}
	mv := a.Add
	me := (*IntAdder).Add
	return r1 + mv(2) + me(a, 3)
}

func BuiltinsDemo(a, b int, x, y float64) int {
	p := new(int)
	*p = min(a, b, 100) + max(a, b, 0)
	c := complex(x, y)
	r := int(real(c) + imag(c))
	sl := []byte{1, 2, 3}
	dp := unsafe.SliceData(sl)
	_ = unsafe.Add(unsafe.Pointer(dp), 1)
	_ = unsafe.StringData("abc")
	println(r)
	return *p + r + int(unsafe.Sizeof(int64(0)))
}

func VariadicSum(prefix int, nums ...int) int {
	s := prefix
	for _, n := range nums {
		s += n
	}
	return s
}

func CallVariadic() int {
	xs := []int{1, 2, 3}
	return VariadicSum(10) + VariadicSum(10, 1, 2) + VariadicSum(10, xs...)
}

func Min[T ~int | ~float64](a, b T) T {
	if a < b {
		return a
	}
	return b
}

func Clamp[T ~int](v, lo, hi T) T {
	if v < lo {
		return lo
	}
	return Min(v, hi)
}

type Box[T any] struct {
	Val T
}

func (b *Box[T]) Get() T {
	return b.Val
}

func UseGenerics() int {
	bInt := &Box[int]{Val: 42}
	bStr := &Box[string]{Val: "ok"}
	return Clamp(bInt.Get(), 0, 100) + int(Min(3.5, 1.2)) + len(bStr.Get())
}
`
	pkg := buildFromSource(t, "example.com/feat", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	// Verify generic instantiations were emitted and verified!
	for _, wantSym := range []string{
		"example.com/feat.Min[int]",
		"example.com/feat.Min[float64]",
		"example.com/feat.Clamp[int]",
		"(*example.com/feat.Box[int]).Get",
		"(*example.com/feat.Box[string]).Get",
	} {
		if !pkg.Func(wantSym).IsDefined() {
			t.Fatalf("missing instantiated generic function %q", wantSym)
		}
	}

	// Verify FactoryReturnType detection on NewAdder!
	newAdderSum, ok := sum.Func("example.com/feat.NewAdder")
	if !ok || newAdderSum.FactoryReturnType != "*example.com/feat.IntAdder" {
		t.Fatalf("expected NewAdder FactoryReturnType=*example.com/feat.IntAdder, got %+v", newAdderSum)
	}

	// Verify CallAdder IfaceCallSlots matches RawSummary.BoxedImpls with identical structural slot key!
	callAdderSum, ok := sum.Func("example.com/feat.CallAdder")
	if !ok || len(callAdderSum.IfaceCallSlots) != 1 {
		t.Fatalf("expected 1 IfaceCallSlot on CallAdder, got %+v", callAdderSum.IfaceCallSlots)
	}
	wantSlot := callAdderSum.IfaceCallSlots[0]
	foundMatch := false
	for _, bi := range sum.BoxedImpls {
		if bi.SlotKey == wantSlot && bi.ConcreteMethod == "(*example.com/feat.IntAdder).Add" {
			foundMatch = true
			break
		}
	}
	if !foundMatch {
		t.Fatalf("BoxedImpls %+v missing matching slot %q -> (*example.com/feat.IntAdder).Add", sum.BoxedImpls, wantSlot)
	}

	// Verify TypeSwitchAndAssert marks UsesDynamicIfaceAssert (due to `case Adder:`)!
	tsSum, ok := sum.Func("example.com/feat.TypeSwitchAndAssert")
	if !ok || !tsSum.UsesDynamicIfaceAssert {
		t.Fatalf("expected TypeSwitchAndAssert.UsesDynamicIfaceAssert == true: %+v", tsSum)
	}

	// Verify nested closures emit OpMakeClosure and OpClosureEnv!
	fnClos := pkg.Func("example.com/feat.ClosuresAndMethods")
	if countOp(fnClos, goir.OpMakeClosure) == 0 {
		t.Fatalf("expected OpMakeClosure in ClosuresAndMethods:\n%s", fnClos.String())
	}
	fnInner := pkg.Func("example.com/feat.ClosuresAndMethods$func1$func1")
	if !fnInner.IsDefined() || countOp(fnInner, goir.OpClosureEnv) != 1 {
		t.Fatalf("expected nested closure body with OpClosureEnv:\n%s", fnInner.String())
	}
}

func TestBuildMultiFileInitOrderEmbedCgoFlagsAndEdgeCases(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	srcA := `package multi

/*
#cgo nocallback fast_c_op
#cgo noescape fast_c_op
*/
import "C"

// File A defines depA depending on baseB declared in File B.
var depA = baseB + 10
var multiX, multiY = makePair()
var _ = sideEffect()

//go:embed hello.txt
var embeddedHello string

//llgo:link cPrintf C.printf
func cPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link fastCOp C.fast_c_op
func fastCOp(p *byte) int32 { return 0 }

func init() {
	depA += 1
}

func UseCAndForward(p *byte) int32 {
	_ = cPrintf(p)
	_ = cPrintf(p, int32(42), int64(99))
	return fastCOp(p) + int32(consumePair(makePair())) + int32(vsum(twoInts()))
}
`
	srcB := `package multi

type MyInt int
type MySlice []byte
type MyMap map[string]MyInt
type MyChan chan MyInt
type MyArr [3]MyInt

type Reader interface {
	Read([]byte) int
}

var baseB = 5
var pkgStruct = struct{ X int }{X: 7}
var pkgSlice = []int{1, 2, 3}
var pkgMap = map[string]int{"k": 1}

func init() {
	baseB += 2
}

func makePair() (int, string) { return 1, "ok" }
func consumePair(a int, b string) int { return a + len(b) }
func twoInts() (int, int) { return 3, 4 }
func vsum(first int, rest ...int) int {
	s := first
	for _, r := range rest {
		s += r
	}
	return s
}
func sideEffect() int { return baseB }

func NamedTypesAndEdgeCases(r Reader, anyVal any, ch MyChan, m MyMap, a [3]MyInt) (int, string) {
	var eq bool = r == anyVal
	_ = eq
	var mi MyInt = 65
	s := string(rune(mi))
	sl := MySlice(s)
	_ = string(sl)
	var arr MyArr = a
	sum := 0
	for range arr {
		sum++
	}
	for range &arr {
		sum++
	}
	sum += int(m["x"])
	select {
	case <-ch:
		sum++
	default:
	}
	imm := func(x int) int { return x * 2 }(sum)
	_ = imm
	return makePair()
}

func AlwaysPanics() int {
	panic("fatal")
}

func InfiniteLoop() int {
	for {
	}
}
`
	fileA, err := parser.ParseFile(fset, "a.go", srcA, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse a.go: %v", err)
	}
	fileB, err := parser.ParseFile(fset, "b.go", srcB, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse b.go: %v", err)
	}
	files := []*ast.File{fileA, fileB}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/multi", files, nil, info)
	if err != nil {
		t.Fatalf("types.Check failed: %v", err)
	}

	embedPayload := []byte("hello embedded world")
	// Test BuildConfig with Dirs: nil (auto-parsing directives inside BuildPackage).
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		EmbedFiles:   map[string][]byte{"hello.txt": embedPayload},
	}, tpkg, fset, files, info)
	if err != nil {
		t.Fatalf("BuildPackage failed: %v", err)
	}

	// Verify both source init() functions and synthesized pkg.init exist.
	for _, sym := range []string{"example.com/multi.init", "example.com/multi.init#1", "example.com/multi.init#2"} {
		if !pkg.Func(sym).IsDefined() {
			t.Fatalf("missing %s", sym)
		}
	}
	if pkg.NumInitSyms() != 1 || pkg.Symbol(pkg.InitSym(0)) != "example.com/multi.init" {
		t.Fatalf("unexpected InitSyms: count=%d", pkg.NumInitSyms())
	}

	// Verify //go:embed blob registered with exact SHA-256.
	if pkg.NumEmbeds() != 1 || pkg.Embed(0).SHA256() != sha256.Sum256(embedPayload) {
		t.Fatalf("unexpected embed blob: count=%d", pkg.NumEmbeds())
	}

	// Verify C variadic printf decl has 1 fixed param + variadic=true.
	printfDecl := pkg.Func("printf")
	if !printfDecl.IsDecl() || !printfDecl.Sig().IsVariadic() || printfDecl.Sig().NumParams() != 1 {
		t.Fatalf("unexpected printf decl sig: params=%d variadic=%v", printfDecl.Sig().NumParams(), printfDecl.Sig().IsVariadic())
	}

	// Verify #cgo nocallback + #cgo noescape applied to fast_c_op!
	fastDecl := pkg.Func("fast_c_op")
	if !fastDecl.IsDecl() || fastDecl.Policy()&goir.PolicyNoEscape == 0 {
		t.Fatalf("expected PolicyNoEscape on fast_c_op decl, got %#x", fastDecl.Policy())
	}
	useFn := pkg.Func("example.com/multi.UseCAndForward")
	foundNoCFence := false
	for bi := range useFn.NumBlocks() {
		b := useFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := useFn.Value(b.ValueID(vi))
			if v.Op() == goir.OpForeignCall && v.SymName() == "fast_c_op" && v.HasFlag(goir.FlagNoCFence) {
				foundNoCFence = true
			}
		}
	}
	if !foundNoCFence {
		t.Fatalf("expected FlagNoCFence on OpForeignCall [fast_c_op]:\n%s", useFn.String())
	}

	// Verify error handling on invalid inputs.
	if _, err := goir.BuildPackage(goir.BuildConfig{}, nil, fset, files, info); err == nil {
		t.Fatal("expected error when tpkg is nil")
	}
	if _, err := goir.BuildPackage(goir.BuildConfig{}, tpkg, fset, files, nil); err == nil {
		t.Fatal("expected error when info is nil")
	}
}

func TestBuildStage2ToStage3IPAIntegration(t *testing.T) {
	libSrc := `package lib

func Double(x int) int {
	return x + x
}

func ReadFirst(b []byte) byte {
	return b[0]
}
`
	libPkg := buildFromSource(t, "example.com/lib", libSrc, nil, directive.ScopeUser, nil, nil)

	// Build app package importing lib via go/types package from libSrc.
	spec, _ := target.Resolve("linux", "amd64", "")
	fset := token.NewFileSet()
	libFile, _ := parser.ParseFile(fset, "lib.go", libSrc, parser.ParseComments)
	libInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	libTpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24"}).Check(fset, "example.com/lib", []*ast.File{libFile}, nil, libInfo)
	if err != nil {
		t.Fatalf("check lib: %v", err)
	}
	imp := fakeImporter{pkgs: map[string]*gotypes.Package{"example.com/lib": libTpkg.GoPackage()}}

	appSrc := `package main

import "example.com/lib"

func main() {
	buf := []byte{1, 2, 3}
	_ = lib.Double(int(lib.ReadFirst(buf)))
}
`
	appPkg := buildFromSource(t, "main", appSrc, spec, directive.ScopeUser, imp, nil)

	// Feed both Stage 2 RawSummaries into Stage 3 ipa.NewFactsFromSummaries.
	var salt [32]byte
	salt[0] = 0x7a
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{libPkg.Summary(), appPkg.Summary()}, salt)

	if facts.SliceHash("example.com/lib") == ([32]byte{}) || facts.SliceHash("main") == ([32]byte{}) {
		t.Fatal("expected non-zero IPA SliceHash for both packages")
	}
	if !facts.Func("example.com/lib.Double").IsPureLeaf() {
		t.Fatal("expected lib.Double to be classified as pure leaf in IPA")
	}
	cand, ok := facts.InlineCandidate("example.com/lib.Double")
	if !ok || cand.InlineBodyHash != goir.FuncBodyHash(libPkg.Func("example.com/lib.Double")) {
		t.Fatalf("expected matching IPA InlineCandidate for lib.Double, got ok=%v", ok)
	}
	if !facts.Func("example.com/lib.ReadFirst").Escape().ParamReadOnly(0) {
		t.Fatal("expected IPA to preserve ReadOnlyParamMask for lib.ReadFirst")
	}
}

func TestBuildSingleValueVsCommaOkChanRecv(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	const src = `package chanopt

func RecvSingle(ch chan int64) int64 {
	return <-ch
}

func RecvCommaOk(ch chan int64) (int64, bool) {
	v, ok := <-ch
	return v, ok
}
`
	pkg := buildFromSource(t, "chanopt", src, spec, directive.ScopeUser, nil, nil)
	for _, tc := range []struct {
		sym  string
		want int
	}{
		{"chanopt.RecvSingle", 1},
		{"chanopt.RecvCommaOk", 2},
	} {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing %s", tc.sym)
		}
		found := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() == goir.OpChanRecv {
					found++
					if got := v.Type().NumTupleElems() - 1; got != tc.want {
						t.Fatalf("%s OpChanRecv data results = %d, want %d", tc.sym, got, tc.want)
					}
				}
			}
		}
		if found != 1 {
			t.Fatalf("%s expected 1 OpChanRecv, got %d", tc.sym, found)
		}
	}
}
