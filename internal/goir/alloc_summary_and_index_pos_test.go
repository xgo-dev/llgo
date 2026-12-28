package goir_test

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildTestGoIRPkg(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parser.ParseFile: %v", err)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tcfg := &types.Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
		Importer:  types.ImporterFromExportData(nil, nil),
	}
	tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func TestAllocSummaryEscapingAndOversizedOpAlloc(t *testing.T) {
	const src = `package main

import "unsafe"

type T struct {
	a, b, c int64
}

func escapeRet() *T {
	t := T{a: 1, b: 2, c: 3}
	return &t
}

func oversizedLocal() byte {
	var buf [70000]byte
	buf[0] = 7
	return buf[0]
}

func stackOnly() int64 {
	var x int64
	p := &x
	*p = 42
	return *p
}

func loopCarriedAddr() bool {
	var prev *int
	for i := 0; i < 2; i++ {
		x := i
		if prev == &x {
			return true
		}
		prev = &x
	}
	return false
}

func ptrPhiAmbiguousStore(choose bool) *int {
	var p, q *int
	dst := &p
	if choose {
		dst = &q
	}
	x := 13
	*dst = &x
	return p
}

func mixedLocalNonLocalPhi(dst **int, b bool) {
	var tmp *int
	if b {
		dst = &tmp
	}
	x := 3
	*dst = &x
}

type ptrBox struct {
	p **int
}

var globalEscapeTarget *int

//go:noinline
func pickPtrOrGlobal(p **int, b bool) **int {
	if b {
		return p
	}
	return &globalEscapeTarget
}

func callResultNonParamOrigin(b bool) {
	var tmp *int
	x := 5
	*pickPtrOrGlobal(&tmp, b) = &x
}

func localStructFieldAddr() int {
	var p *int
	var b ptrBox
	b.p = &p
	x := 7
	*b.p = &x
	return *p
}

//go:noinline
func mutateIndirectAlias(a ****int) {
	**a = &globalEscapeTarget
}

func indirectAliasCallMutation(cond bool) {
	var tmp *int
	p := &tmp
	q := &p
	if cond {
		mutateIndirectAlias(&q)
	}
	x := 9
	*p = &x
}

type mixedScalarPtrStruct struct {
	n   int
	ptr ***int
}

//go:noinline
func incScalarField(p *int) {
	*p++
}

//go:noinline
func incScalarFieldWrap(p *int) {
	if p != nil {
		incScalarField(p)
	}
}

func scalarFieldCallDoesNotTaintSiblingPtr() int {
	var tmp *int
	p := &tmp
	s := mixedScalarPtrStruct{n: 1, ptr: &p}
	incScalarField(&s.n)
	x := 11
	**s.ptr = &x
	return s.n + *tmp
}

func scalarFieldWrapCallDoesNotTaintSiblingPtr() int {
	var tmp *int
	p := &tmp
	s := mixedScalarPtrStruct{n: 1, ptr: &p}
	incScalarFieldWrap(&s.n)
	x := 12
	**s.ptr = &x
	return s.n + *tmp
}

type unsafeSiblingStruct struct {
	n int
	p **int
}

//go:noinline
func mutateSiblingViaUnsafe(p *int) {
	sibling := (***int)(unsafe.Add(unsafe.Pointer(p), unsafe.Offsetof(unsafeSiblingStruct{}.p)))
	*sibling = &globalEscapeTarget
}

func unsafeScalarFieldCallMutatesSiblingPtr() int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	mutateSiblingViaUnsafe(&s.n)
	x := 17
	*s.p = &x
	return s.n + *tmp
}

//go:noinline
func helperDerefPtrPtr(q **int) {
	mutateSiblingViaUnsafe(*q)
}

//go:noinline
func passLocalSlotAddrToHelper(p *int) {
	lp := p
	helperDerefPtrPtr(&lp)
}

func unsafeViaPtrToPtrHelper() int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	passLocalSlotAddrToHelper(&s.n)
	x := 21
	*s.p = &x
	return s.n + *tmp
}

//go:noinline
func twoLevelLocalSlotMutate(p *int) {
	s1 := p
	s2 := &s1
	s3 := &s2
	mutateSiblingViaUnsafe(**s3)
}

func unsafeViaTwoLevelLocalSlot() int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	twoLevelLocalSlotMutate(&s.n)
	x := 22
	*s.p = &x
	return s.n + *tmp
}

//go:noinline
func phiLocalSlotMutate(p *int, b bool) {
	var a, c *int
	dst := &a
	if b {
		dst = &c
	}
	*dst = p
	mutateSiblingViaUnsafe(*dst)
}

func unsafeViaPhiLocalSlots(b bool) int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	phiLocalSlotMutate(&s.n, b)
	x := 23
	*s.p = &x
	return s.n + *tmp
}

type ptrHolder struct {
	p *int
}

//go:noinline
func structCopySelectMutate(p *int) {
	var b ptrHolder
	b.p = p
	q := b
	mutateSiblingViaUnsafe(q.p)
}

func unsafeViaStructCopySelect() int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	structCopySelectMutate(&s.n)
	x := 24
	*s.p = &x
	return s.n + *tmp
}

//go:linkname abiNoEscapePtr internal/abi.NoEscape
func abiNoEscapePtr(p *int) *int

//go:noinline
func abiNoEscapeMutate(p *int) {
	q := abiNoEscapePtr(p)
	mutateSiblingViaUnsafe(q)
}

func unsafeViaABINoEscapeAlias() int {
	var tmp *int
	s := unsafeSiblingStruct{n: 1, p: &tmp}
	abiNoEscapeMutate(&s.n)
	x := 25
	*s.p = &x
	return s.n + *tmp
}

func swappedLoopLocalPtrs() int {
	var a, b int
	p, q := &a, &b
	for i := 0; i < 3; i++ {
		p, q = q, p
	}
	*p = 1
	*q = 2
	return a + b
}

func main() {
	_ = escapeRet()
	_ = oversizedLocal()
	_ = stackOnly()
	_ = loopCarriedAddr()
	_ = ptrPhiAmbiguousStore(false)
	var out *int
	mixedLocalNonLocalPhi(&out, false)
	callResultNonParamOrigin(false)
	indirectAliasCallMutation(false)
	_ = localStructFieldAddr()
	_ = scalarFieldCallDoesNotTaintSiblingPtr()
	_ = scalarFieldWrapCallDoesNotTaintSiblingPtr()
	_ = unsafeScalarFieldCallMutatesSiblingPtr()
	_ = unsafeViaPtrToPtrHelper()
	_ = unsafeViaTwoLevelLocalSlot()
	_ = unsafeViaPhiLocalSlots(false)
	_ = unsafeViaStructCopySelect()
	_ = unsafeViaABINoEscapeAlias()
	_ = swappedLoopLocalPtrs()
}
`
	pkg := buildTestGoIRPkg(t, "main", src)
	raw := goir.ComputeSummary(pkg)
	bySym := make(map[string]goir.FuncSummary, len(raw.Funcs))
	for _, fs := range raw.Funcs {
		bySym[fs.Sym] = fs
	}

	for _, sym := range []string{
		"main.escapeRet",
		"main.oversizedLocal",
		"main.loopCarriedAddr",
		"main.ptrPhiAmbiguousStore",
		"main.mixedLocalNonLocalPhi",
		"main.callResultNonParamOrigin",
		"main.indirectAliasCallMutation",
		"main.unsafeScalarFieldCallMutatesSiblingPtr",
		"main.unsafeViaPtrToPtrHelper",
		"main.unsafeViaTwoLevelLocalSlot",
		"main.unsafeViaPhiLocalSlots",
		"main.unsafeViaStructCopySelect",
		"main.unsafeViaABINoEscapeAlias",
	} {
		fs, ok := bySym[sym]
		if !ok {
			t.Fatalf("missing summary for %s", sym)
		}
		if fs.RuntimeInit&goir.UsesAlloc == 0 || !fs.LocalAlloc || !fs.LocalSafepoint {
			t.Fatalf("%s summary = (UsesAlloc=%v, LocalAlloc=%v, LocalSafepoint=%v), want all true",
				sym, fs.RuntimeInit&goir.UsesAlloc != 0, fs.LocalAlloc, fs.LocalSafepoint)
		}
	}

	for _, sym := range []string{
		"main.stackOnly",
		"main.localStructFieldAddr",
		"main.scalarFieldCallDoesNotTaintSiblingPtr",
		"main.scalarFieldWrapCallDoesNotTaintSiblingPtr",
		"main.swappedLoopLocalPtrs",
	} {
		fs, ok := bySym[sym]
		if !ok {
			t.Fatalf("missing summary for %s", sym)
		}
		if fs.RuntimeInit&goir.UsesAlloc != 0 || fs.LocalAlloc || fs.LocalSafepoint {
			t.Fatalf("%s must remain stack-only (no alloc/safepoint), got RuntimeInit=%#x LocalAlloc=%v LocalSafepoint=%v",
				sym, fs.RuntimeInit, fs.LocalAlloc, fs.LocalSafepoint)
		}
	}
}

func TestIndexAssignBoundsCheckUsesLbrackPos(t *testing.T) {
	const testSrc = `package main

type box struct {
	s []int
	a [2]int
	p *[2]int
}

func writeSlice(b *box, i int) {
	b.
		s[
		i] = 1
}

func writeArray(b *box, i int) {
	b.
		a[
		i] = 2
}

func writePtrArray(b *box, i int) {
	b.
		p[
		i] = 3
}
`
	pkg := buildTestGoIRPkg(t, "main", testSrc)
	wantLines := map[string]uint32{
		"main.writeSlice":    11,
		"main.writeArray":    17,
		"main.writePtrArray": 23,
	}
	for sym, wantLine := range wantLines {
		fn := pkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing func %s", sym)
		}
		found := false
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				if v.Op() == goir.OpBoundsCheck {
					found = true
					gotLine := v.Loc().Line
					if gotLine != wantLine {
						t.Errorf("%s OpBoundsCheck line = %d, want %d (Lbrack)", sym, gotLine, wantLine)
					}
				}
			}
		}
		if !found {
			t.Fatalf("%s missing OpBoundsCheck", sym)
		}
	}
}

func TestStaticInitDoesNotFoldRuntimeGTLSReloc(t *testing.T) {
	const src = `package main

import _ "unsafe"

//go:linkname gtlsWords runtime.gTLS
var gtlsWords [8]uintptr

var gtlsPtr = &gtlsWords

func main() {
	if gtlsPtr == nil {
		panic("nil")
	}
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parser.ParseFile: %v", err)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tcfg := &types.Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
		Importer:  types.ImporterFromExportData(nil, nil),
	}
	tpkg, err := tcfg.Check(fset, "main", []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	found := false
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if g.Sym != "main.gtlsPtr" {
			continue
		}
		found = true
		if g.RelocsLen() != 0 {
			t.Fatalf("main.gtlsPtr must not fold &runtime.gTLS into static relocs, got %d relocs", g.RelocsLen())
		}
	}
	if !found {
		t.Fatal("missing main.gtlsPtr global")
	}
}

func TestNoUnsafeParamMaskTypeBudgetAndDirectOpSelectN(t *testing.T) {
	// 1. Exponential empty-struct DAG (T0 -> T1 -> ... -> T8, 16 fields each =
	// 16^8 paths) must stay bounded by typeMayHoldPointer's work budget and
	// finish instantaneously instead of hanging in exponential traversal.
	dagPkg := goir.NewPackage("example.com/typedag", 8, 8)
	curT := dagPkg.AddStructType("example.com/typedag.T0", nil)
	for lvl := 1; lvl <= 8; lvl++ {
		fields := make([]goir.FieldDesc, 16)
		for fi := range fields {
			fields[fi] = goir.FieldDesc{Name: fmt.Sprintf("F%d", fi), TypeID: curT}
		}
		curT = dagPkg.AddStructType(fmt.Sprintf("example.com/typedag.T%d", lvl), fields)
	}
	ptrT8 := dagPkg.AddPointerType(curT)
	sigDAG := dagPkg.AddFuncType([]goir.TypeID{ptrT8}, nil, directive.CallConvGo, false)
	fbDAG := dagPkg.NewFuncBuilder("example.com/typedag.Use", sigDAG)
	bDAG := fbDAG.NewBlock()
	bDAG.Set(goir.Ret())
	dagPkg.AddFunc(fbDAG)
	dagPkg.Freeze()

	start := time.Now()
	if sum := goir.ComputeSummary(dagPkg); sum == nil || len(sum.Funcs) != 1 {
		t.Fatalf("unexpected ComputeSummary(dagPkg): %+v", sum)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("ComputeSummary() on 16^8 empty-struct DAG took %v, want bounded (< 200ms)", elapsed)
	}

	// 2. Direct GoIR test where OpSelectN from a tainted tuple is the SOLE path
	// from param p to an unsafe callee (no OpFieldAddr or OpStore in viaSelectN).
	pkg := goir.NewPackage("example.com/seln", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	pi64T := pkg.AddPointerType(i64T)
	ppi64T := pkg.AddPointerType(pi64T)
	pppi64T := pkg.AddPointerType(ppi64T)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	memT := pkg.MemType()
	sT := pkg.AddStructType("example.com/seln.S", []goir.FieldDesc{
		{Name: "n", TypeID: i64T, Offset: 0},
		{Name: "p", TypeID: ppi64T, Offset: 8},
	})
	psT := pkg.AddPointerType(sT)
	sigMut := pkg.AddFuncType([]goir.TypeID{pi64T}, nil, directive.CallConvGo, false)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	// mutate(p *int64) converts p to unsafe.Pointer -> noUnsafeMask = 0.
	fbMut := pkg.NewFuncBuilder("example.com/seln.mutate", sigMut)
	bMut := fbMut.NewBlock()
	_ = bMut.AddOp(goir.OpConvert, uptrT, ssa.NoValue, 0, 0, 0, fbMut.Param(0))
	bMut.Set(goir.Ret())
	pkg.AddFunc(fbMut)

	// viaSelectN(p *int64): ONLY OpMakeTuple + OpSelectN + OpCall(mutate, q).
	mutSym := pkg.InternSymbol("example.com/seln.mutate")
	fbSel := pkg.NewFuncBuilder("example.com/seln.viaSelectN", sigMut)
	bSel := fbSel.NewBlock()
	c0 := bSel.AddConstInt(i64T, 0)
	tupRes, selMem := bSel.AddMemOp(goir.OpMakeTuple, fbSel.InitMem(), 0, 0, 0, []goir.TypeID{pi64T, i64T}, fbSel.Param(0), c0.ID())
	_, _ = bSel.AddMemOp(goir.OpCall, selMem.ID(), 0, mutSym, 0, nil, tupRes[0].ID())
	bSel.Set(goir.Ret())
	pkg.AddFunc(fbSel)

	// caller(): s := S{p: &tmp}; viaSelectN(&s.n); *s.p = &x -> MUST report alloc/safepoint.
	selSym := pkg.InternSymbol("example.com/seln.viaSelectN")
	fbCall := pkg.NewFuncBuilder("example.com/seln.caller", sigVoid)
	bCall := fbCall.NewBlock()
	aS, m1 := bCall.AddMemOp(goir.OpAlloc, fbCall.InitMem(), 0, 0, sT, []goir.TypeID{psT})
	aTmp, m2 := bCall.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, pi64T, []goir.TypeID{ppi64T})
	spAddr := bCall.AddOp(goir.OpFieldAddr, pppi64T, ssa.NoValue, 1, 0, 0, aS[0].ID())
	m3 := bCall.AddOp(goir.OpStore, memT, m2.ID(), 0, 0, 0, spAddr.ID(), aTmp[0].ID())
	snAddr := bCall.AddOp(goir.OpFieldAddr, pi64T, ssa.NoValue, 0, 0, 0, aS[0].ID())
	_, m4 := bCall.AddMemOp(goir.OpCall, m3.ID(), 0, selSym, 0, nil, snAddr.ID())
	aX, m5 := bCall.AddMemOp(goir.OpAlloc, m4.ID(), 0, 0, i64T, []goir.TypeID{pi64T})
	ldP := bCall.AddOp(goir.OpLoad, ppi64T, m5.ID(), 0, 0, 0, spAddr.ID())
	_ = bCall.AddOp(goir.OpStore, memT, m5.ID(), 0, 0, 0, ldP.ID(), aX[0].ID())
	bCall.Set(goir.Ret())
	pkg.AddFunc(fbCall)
	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	raw := goir.ComputeSummary(pkg)
	foundCaller := false
	for _, fs := range raw.Funcs {
		if fs.Sym != "example.com/seln.caller" {
			continue
		}
		foundCaller = true
		if fs.RuntimeInit&goir.UsesAlloc == 0 || !fs.LocalAlloc || !fs.LocalSafepoint {
			t.Fatalf("caller via direct OpSelectN taint = (UsesAlloc=%v, LocalAlloc=%v, LocalSafepoint=%v), want all true",
				fs.RuntimeInit&goir.UsesAlloc != 0, fs.LocalAlloc, fs.LocalSafepoint)
		}
	}
	if !foundCaller {
		t.Fatal("missing summary for example.com/seln.caller")
	}
}
