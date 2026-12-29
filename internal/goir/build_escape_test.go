package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestSoundLocalEscapeAnalysis(t *testing.T) {
	src := `package escsound

type Box struct {
	P *int
	V int
}

var globalIntPtr *int
var globalBoxPtr *Box
var globalSlicePtr []*int

func LeakField(b *Box) {
	globalIntPtr = b.P
}

func MutateField(b *Box) {
	*b.P = 1
}

func ReturnField(b *Box) *int {
	return b.P
}

func LocalStructReturnVal(p *int) Box {
	var s Box
	s.P = p
	return s
}

func LocalStructLeakAddr(p *int) {
	var s Box
	s.P = p
	globalBoxPtr = &s
}

func LocalStructReturnPtr(p *int) *Box {
	var s Box
	s.P = p
	return &s
}

func LocalStructReadOnly(p *int) int {
	var s Box
	s.P = p
	return *s.P
}

func SliceOf(p *int) []*int {
	var arr [1]*int
	arr[0] = p
	return arr[:]
}

func SliceOfDeferredStore(p *int) []*int {
	var arr [1]*int
	s := arr[:]
	arr[0] = p
	return s
}

func SliceLeak(p *int) {
	var arr [1]*int
	arr[0] = p
	globalSlicePtr = arr[:]
}

func SliceElemAddrReturn(p *int) **int {
	var arr [1]*int
	arr[0] = p
	s := arr[:]
	return &s[0]
}
`
	pkg := buildFromSource(t, "example.com/escsound", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	if fs, _ := sum.Func("example.com/escsound.LeakField"); fs.Escape.NoEscapeParamMask != 0b1 || fs.Escape.ContentEscapeParamMask != 0b1 {
		t.Fatalf("LeakField (g = b.P) must keep b non-escaping with ContentEscapeParamMask=1: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.MutateField"); fs.Escape.ReadOnlyParamMask != 0 {
		t.Fatalf("MutateField (*b.P = 1) must clear ReadOnly on b: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.ReturnField"); fs.Escape.NoEscapeParamMask != 0b1 || fs.Escape.ContentEscapeParamMask != 0b1 {
		t.Fatalf("ReturnField (return b.P) must keep b non-escaping with ContentEscapeParamMask=1: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.LocalStructReturnVal"); fs.Escape.RetAliasParamMask != 0b1 || !slices.Equal(fs.Escape.RetSlotParamMasks, []uint64{0b1}) {
		t.Fatalf("LocalStructReturnVal (s.P = p; return s) must mark RetAlias on p: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.LocalStructLeakAddr"); fs.Escape.NoEscapeParamMask != 0 {
		t.Fatalf("LocalStructLeakAddr (s.P = p; g = &s) must mark p escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.LocalStructReturnPtr"); fs.Escape.RetAliasParamMask != 0b1 || !slices.Equal(fs.Escape.RetSlotParamMasks, []uint64{0b1}) {
		t.Fatalf("LocalStructReturnPtr (s.P = p; return &s) must mark RetAlias on p: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.LocalStructReadOnly"); fs.Escape.NoEscapeParamMask != 0b1 || fs.Escape.ReadOnlyParamMask != 0b1 || fs.Escape.RetAliasParamMask != 0 {
		t.Fatalf("LocalStructReadOnly should stay non-escaping & read-only: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.SliceOf"); fs.Escape.RetAliasParamMask != 0b1 || !slices.Equal(fs.Escape.RetSlotParamMasks, []uint64{0b1}) {
		t.Fatalf("SliceOf (arr[0] = p; return arr[:]) must mark RetAlias on p: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.SliceOfDeferredStore"); fs.Escape.RetAliasParamMask != 0b1 || !slices.Equal(fs.Escape.RetSlotParamMasks, []uint64{0b1}) {
		t.Fatalf("SliceOfDeferredStore (s := arr[:]; arr[0] = p; return s) must mark RetAlias on p: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.SliceLeak"); fs.Escape.NoEscapeParamMask != 0 {
		t.Fatalf("SliceLeak (arr[0] = p; g = arr[:]) must mark p escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escsound.SliceElemAddrReturn"); fs.Escape.RetAliasParamMask != 0b1 {
		t.Fatalf("SliceElemAddrReturn (&arr[:][0]) must mark RetAlias on p: %+v", fs.Escape)
	}

	// Direct GoIR verification for OpAtomic, OpIntrinsic, OpLLVMIntrinsic, and OpMakeTuple.
	p := goir.NewPackage("example.com/escop", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	pi64 := p.AddPointerType(i64)
	sig1 := p.AddFuncType([]goir.TypeID{pi64}, nil, directive.CallConvGo, false)
	sigRet := p.AddFuncType([]goir.TypeID{pi64}, []goir.TypeID{pi64}, directive.CallConvGo, false)

	addOpFunc := func(sym string, op goir.Op) {
		fb := p.NewFuncBuilder(sym, sig1)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		p0 := fb.Param(0)
		if op == goir.OpAtomic {
			c1 := b0.AddConstInt(i64, 1)
			_, _ = b0.AddMemOp(op, m0, 0, 0, 0, nil, p0, c1.ID())
		} else {
			_, _ = b0.AddMemOp(op, m0, 0, p.AddSymbol("ext.op"), 0, nil, p0)
		}
		b0.Set(goir.Ret())
		p.AddFunc(fb)
	}
	addOpFunc("example.com/escop.UseAtomic", goir.OpAtomic)
	addOpFunc("example.com/escop.UseIntrinsic", goir.OpIntrinsic)
	addOpFunc("example.com/escop.UseLLVMIntrinsic", goir.OpLLVMIntrinsic)

	// OpMakeTuple -> OpSelectN -> BlockRet must propagate RetAlias.
	fbTup := p.NewFuncBuilder("example.com/escop.UseTuple", sigRet)
	bt := fbTup.NewBlock()
	p0 := fbTup.Param(0)
	tupRes, _ := bt.AddMemOp(goir.OpMakeTuple, fbTup.InitMem(), 0, 0, 0, []goir.TypeID{pi64}, p0)
	bt.Set(goir.Ret(tupRes[0].ID()))
	p.AddFunc(fbTup)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze escop failed: %v", err)
	}
	opSum := goir.ComputeSummary(p)
	for _, sym := range []string{"example.com/escop.UseAtomic", "example.com/escop.UseIntrinsic", "example.com/escop.UseLLVMIntrinsic"} {
		fs, ok := opSum.Func(sym)
		if !ok || fs.Escape.NoEscapeParamMask != 0 || fs.Escape.ReadOnlyParamMask != 0 {
			t.Fatalf("%s must conservatively clear NoEscape and ReadOnly: %+v", sym, fs.Escape)
		}
	}
	if fs, ok := opSum.Func("example.com/escop.UseTuple"); !ok || fs.Escape.RetAliasParamMask != 0b1 {
		t.Fatalf("UseTuple must propagate RetAlias through OpMakeTuple+OpSelectN: %+v", fs.Escape)
	}
}

func TestCrossPackageUintptrEscapesKeepAlive(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	upFile, err := parser.ParseFile(fset, "sys.go", `package sys

//go:uintptrescapes
func Trap(p uintptr) uintptr { return p }
`, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	upTpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/sys", []*ast.File{upFile}, nil, nil)
	if err != nil {
		t.Fatalf("check sys failed: %v", err)
	}

	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/sys": upTpkg.ExportData(),
	}, nil)
	appSrc := `package app

import (
	"example.com/sys"
	"unsafe"
)

func Call(x *int) uintptr {
	return sys.Trap(uintptr(unsafe.Pointer(x)))
}
`
	appPkg := buildFromSource(t, "example.com/app", appSrc, spec, directive.ScopeUser, imp, nil)
	if got := countOp(appPkg.Func("example.com/app.Call"), goir.OpKeepAlive); got != 1 {
		t.Fatalf("cross-package //go:uintptrescapes call must emit OpKeepAlive, got %d:\n%s", got, appPkg.Func("example.com/app.Call").String())
	}
}

func TestVariadicUintptrKeepAlive(t *testing.T) {
	spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sysSrc := `package sys

import "unsafe"

//go:nosplit
//go:uintptrkeepalive
func SyscallN(trap uintptr, args ...uintptr) uintptr {
	if len(args) > 0 {
		return args[0]
	}
	return trap
}

func SamePkgCall(a *int, b *byte) uintptr {
	return SyscallN(1, uintptr(unsafe.Pointer(a)), 42, uintptr(unsafe.Pointer(b)))
}
`
	sysFile, err := parser.ParseFile(fset, "sys.go", sysSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	sysTpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.26",
		Scope:     directive.ScopeStdPatch,
	}).Check(fset, "example.com/sys", []*ast.File{sysFile}, nil, nil)
	if err != nil {
		t.Fatalf("check sys failed: %v", err)
	}
	sysPkg := buildFromSource(t, "example.com/sys", sysSrc, spec, directive.ScopeStdPatch, nil, nil)
	if !sysPkg.Func("example.com/sys.SyscallN").HasUintptrEscapes() {
		t.Fatal("//go:uintptrkeepalive must set PolicyUintptrEscapes on SyscallN")
	}
	if got := countOp(sysPkg.Func("example.com/sys.SamePkgCall"), goir.OpKeepAlive); got != 2 {
		t.Fatalf("same-package variadic //go:uintptrkeepalive call must emit 2 OpKeepAlive ops, got %d:\n%s",
			got, sysPkg.Func("example.com/sys.SamePkgCall").String())
	}

	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/sys": sysTpkg.ExportData(),
	}, nil)
	appSrc := `package app

import (
	"example.com/sys"
	"unsafe"
)

func CrossPkgCall(a *int, b *byte, c *uint16) uintptr {
	return sys.SyscallN(7, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)), 0, uintptr(unsafe.Pointer(c)))
}
`
	appPkg := buildFromSource(t, "example.com/app", appSrc, spec, directive.ScopeUser, imp, nil)
	if got := countOp(appPkg.Func("example.com/app.CrossPkgCall"), goir.OpKeepAlive); got != 3 {
		t.Fatalf("cross-package variadic //go:uintptrkeepalive call must emit 3 OpKeepAlive ops, got %d:\n%s",
			got, appPkg.Func("example.com/app.CrossPkgCall").String())
	}
}

func TestClosureEnvReturnAndPanicMarksEnvFieldEscaping(t *testing.T) {
	src := `package envret

func MakeReturner(p *int) func() *int {
	return func() *int { return p }
}

func MakePanicker(p *int) func() {
	return func() { panic(p) }
}

func MakeReader(p *int) func() int {
	return func() int { return *p }
}
`
	pkg := buildFromSource(t, "example.com/envret", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	retFS, ok := sum.Func("example.com/envret.MakeReturner$func1")
	if !ok {
		t.Fatal("missing MakeReturner$func1 summary")
	}
	if retFS.Escape.EnvFieldNoEscapeMask&1 != 0 {
		t.Fatalf("closure returning env capture must mark env field 0 escaping: %+v", retFS.Escape)
	}

	panicFS, ok := sum.Func("example.com/envret.MakePanicker$func1")
	if !ok {
		t.Fatal("missing MakePanicker$func1 summary")
	}
	if panicFS.Escape.EnvFieldNoEscapeMask&1 != 0 {
		t.Fatalf("closure panicking with env capture must mark env field 0 escaping: %+v", panicFS.Escape)
	}

	readFS, ok := sum.Func("example.com/envret.MakeReader$func1")
	if !ok {
		t.Fatal("missing MakeReader$func1 summary")
	}
	if readFS.Escape.EnvFieldNoEscapeMask&1 == 0 {
		t.Fatalf("closure only dereferencing env capture should keep env field 0 non-escaping: %+v", readFS.Escape)
	}
}

func TestPointerArithDeferReceiverAndContentEscapeSummary(t *testing.T) {
	src := `package escprec

import "unsafe"

type Dec struct {
	last int
}

var sinkPtr unsafe.Pointer
var sinkDec *Dec
var sinkInt *int

func SafePtrArith(p unsafe.Pointer, off uintptr) int {
	q := unsafe.Pointer(uintptr(p) + off)
	return *(*int)(q)
}

func LeakPtrArith(p unsafe.Pointer, off uintptr) {
	sinkPtr = unsafe.Pointer(uintptr(p) + off)
}

func ReturnRawUintptr(p unsafe.Pointer) uintptr {
	return uintptr(p) + 8
}

func (d *Dec) DeferSetField() {
	defer func() { d.last = 7 }()
	d.last = 1
}

func (d *Dec) DeferLeakReceiver() {
	defer func() { sinkDec = d }()
	d.last = 1
}

func LeakSliceElem(opts ...*int) {
	if len(opts) > 0 {
		sinkInt = opts[0]
	}
}

func ReadSliceElem(opts ...*int) int {
	if len(opts) > 0 && opts[0] != nil {
		return *opts[0]
	}
	return 0
}
`
	pkg := buildFromSource(t, "example.com/escprec", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	if fs, _ := sum.Func("example.com/escprec.SafePtrArith"); fs.Escape.NoEscapeParamMask&1 == 0 {
		t.Fatalf("SafePtrArith should keep p non-escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escprec.LeakPtrArith"); fs.Escape.NoEscapeParamMask&1 != 0 {
		t.Fatalf("LeakPtrArith must mark p escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escprec.ReturnRawUintptr"); fs.Escape.NoEscapeParamMask&1 != 0 {
		t.Fatalf("ReturnRawUintptr must mark p escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("(*example.com/escprec.Dec).DeferSetField"); fs.Escape.NoEscapeParamMask&1 == 0 {
		t.Fatalf("DeferSetField (non-escaping open-coded defer setting field) should keep receiver non-escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("(*example.com/escprec.Dec).DeferLeakReceiver"); fs.Escape.NoEscapeParamMask&1 != 0 {
		t.Fatalf("DeferLeakReceiver must mark receiver escaping: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escprec.LeakSliceElem"); fs.Escape.NoEscapeParamMask&1 == 0 || fs.Escape.ContentEscapeParamMask&1 == 0 {
		t.Fatalf("LeakSliceElem must keep slice header non-escaping with ContentEscapeParamMask=1: %+v", fs.Escape)
	}
	if fs, _ := sum.Func("example.com/escprec.ReadSliceElem"); fs.Escape.NoEscapeParamMask&1 == 0 || fs.Escape.ContentEscapeParamMask&1 != 0 {
		t.Fatalf("ReadSliceElem must keep slice header non-escaping with ContentEscapeParamMask=0: %+v", fs.Escape)
	}
}
