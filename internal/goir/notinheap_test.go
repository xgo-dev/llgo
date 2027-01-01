package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type nihTestImporter map[string]*gotypes.Package

func (m nihTestImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "missing package " + path}
}

func buildPkgWithSysAndCgoNIH(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	checkDep := func(path, code string, imp gotypes.Importer) *gotypes.Package {
		t.Helper()
		fs := token.NewFileSet()
		af, err := parser.ParseFile(fs, "dep.go", code, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		tp, err := (&types.Config{
			Target:    spec,
			Scope:     directive.ScopeStdPatch,
			GoVersion: "go1.27",
			Importer:  imp,
		}).Check(fs, path, []*ast.File{af}, nil, nil)
		if err != nil {
			t.Fatalf("check %s: %v", path, err)
		}
		return tp.GoPackage()
	}
	sysPkg := checkDep("internal/runtime/sys", "package sys\ntype nih struct{}\ntype NotInHeap struct{ _ nih }\n", nil)
	cgoPkg := checkDep("runtime/cgo", "package cgo\nimport \"internal/runtime/sys\"\ntype Incomplete struct{ _ sys.NotInHeap }\n",
		nihTestImporter{"internal/runtime/sys": sysPkg})

	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
		Importer: nihTestImporter{
			"internal/runtime/sys": sysPkg,
			"runtime/cgo":          cgoPkg,
			"unsafe":               gotypes.Unsafe,
		},
	}).Check(fset, pkgPath, []*ast.File{af}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", pkgPath, err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{af}, info)
	if err != nil {
		t.Fatalf("BuildPackage(%s): %v", pkgPath, err)
	}
	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(%s): %v", pkgPath, err)
	}
	return pkg
}

func TestNotInHeapTwoDirectionPointerSemanticsAndPlumbing(t *testing.T) {
	src := `package demo

import (
	"internal/runtime/sys"
	"runtime/cgo"
	"unsafe"
)

type PureNIH struct {
	_    sys.NotInHeap
	link *PureNIH
	val  uint64
}

type MixedNIH struct {
	_    sys.NotInHeap
	link *MixedNIH
	ptr  *int
	buf  []byte
	cb   func()
	raw  unsafe.Pointer
}

type WrapArr [2]PureNIH
type WrapStruct struct{ inner PureNIH }
type Opaque cgo.Incomplete

var (
	gPurePtr    *PureNIH
	gPurePtrPtr **PureNIH
	gPurePtrSl  []*PureNIH
	gPureValSl  []PureNIH
	gMixedVal   MixedNIH
	gMixedPtr   *MixedNIH
	gWrapArrPtr *WrapArr
	gWrapStPtr  *WrapStruct
	gOpaquePtr  *Opaque
	gUnsafePtr  unsafe.Pointer
)

func Step(p *PureNIH, m *MixedNIH) *PureNIH {
	if m != nil && p != nil {
		p.link = gPurePtr
		m.link = gMixedPtr
	}
	return p
}
`
	pkg := buildPkgWithSysAndCgoNIH(t, "example.com/demo", src)

	globalType := func(sym string) goir.Type {
		t.Helper()
		for i := range pkg.NumGlobals() {
			if g := pkg.Global(i); g.Sym == sym {
				return pkg.Type(g.TypeID)
			}
		}
		t.Fatalf("missing global %s", sym)
		return goir.Type{}
	}

	// Direction 1: *NotInHeap (including forward recursive link *PureNIH and defined
	// types over cgo.Incomplete) has HasPointers()==false, HasAnyPointer()==true, IsDirectIface()==false.
	purePtr := globalType("example.com/demo.gPurePtr")
	if purePtr.HasPointers() || !purePtr.HasAnyPointer() || purePtr.IsNotInHeap() || goir.IsDirectIface(purePtr) {
		t.Fatalf("*PureNIH unexpected flags: ptrs=%v anyPtr=%v nih=%v direct=%v",
			purePtr.HasPointers(), purePtr.HasAnyPointer(), purePtr.IsNotInHeap(), goir.IsDirectIface(purePtr))
	}
	if !purePtr.Elem().IsNotInHeap() || purePtr.Elem().HasPointers() {
		t.Fatalf("PureNIH unexpected flags: nih=%v ptrs=%v", purePtr.Elem().IsNotInHeap(), purePtr.Elem().HasPointers())
	}
	if !globalType("example.com/demo.gPurePtrPtr").HasPointers() || !goir.IsDirectIface(globalType("example.com/demo.gPurePtrPtr")) {
		t.Fatal("**PureNIH must have HasPointers()==true and IsDirectIface()==true")
	}
	ptrSl := globalType("example.com/demo.gPurePtrSl")
	if !ptrSl.HasPointers() || ptrSl.Elem().HasPointers() {
		t.Fatalf("[]*PureNIH: header=%v elem=%v, want true/false", ptrSl.HasPointers(), ptrSl.Elem().HasPointers())
	}
	if globalType("example.com/demo.gPureValSl").HasPointers() || !globalType("example.com/demo.gUnsafePtr").HasPointers() {
		t.Fatal("[]PureNIH must be pointer-free and unsafe.Pointer must remain pointer-bearing")
	}
	for _, sym := range []string{"example.com/demo.gWrapArrPtr", "example.com/demo.gWrapStPtr", "example.com/demo.gOpaquePtr"} {
		pt := globalType(sym)
		if !pt.Elem().IsNotInHeap() || pt.HasPointers() || !pt.HasAnyPointer() || goir.IsDirectIface(pt) {
			t.Fatalf("%s: elemNIH=%v ptrs=%v anyPtr=%v direct=%v", sym, pt.Elem().IsNotInHeap(), pt.HasPointers(), pt.HasAnyPointer(), goir.IsDirectIface(pt))
		}
	}

	// Direction 2: MixedNIH keeps HasPointers()==true while *MixedNIH has HasPointers()==false.
	mixedVal := globalType("example.com/demo.gMixedVal")
	if !mixedVal.IsNotInHeap() || !mixedVal.HasPointers() || globalType("example.com/demo.gMixedPtr").HasPointers() {
		t.Fatalf("MixedNIH direction-2 mismatch: nih=%v ptrs=%v ptrHasPtrs=%v",
			mixedVal.IsNotInHeap(), mixedVal.HasPointers(), globalType("example.com/demo.gMixedPtr").HasPointers())
	}

	// Export and full-package snapshot round-trips preserve IsNotInHeap, HasPointers, HasAnyPointer, and FuncBodyHash.
	raw, err := goir.EncodeExportedBodies(pkg, map[string]bool{"example.com/demo.Step": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	decStep := dec.Func("example.com/demo.Step")
	if decStep.Sig().Param(0).HasPointers() || !decStep.Sig().Param(0).HasAnyPointer() || !decStep.Sig().Param(0).Elem().IsNotInHeap() {
		t.Fatal("exported *PureNIH lost NotInHeap/HasAnyPointer flags")
	}
	if decStep.Sig().Param(1).HasPointers() || !decStep.Sig().Param(1).Elem().HasPointers() {
		t.Fatal("exported *MixedNIH lost two-direction pointer flags")
	}
	if goir.FuncBodyHash(pkg.Func("example.com/demo.Step")) != goir.FuncBodyHash(decStep) {
		t.Fatal("FuncBodyHash mismatch after export round-trip")
	}
	snap, err := goir.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	decPkg, err := goir.DecodePackage(snap)
	if err != nil {
		t.Fatalf("DecodePackage: %v", err)
	}
	if decPkg.Func("example.com/demo.Step").Sig().Param(0).HasPointers() || !decPkg.Func("example.com/demo.Step").Sig().Param(0).Elem().IsNotInHeap() {
		t.Fatal("package snapshot lost NotInHeap flags")
	}
}

func TestNotInHeapIdentityTypeMapperAndDeepHasAnyPointer(t *testing.T) {
	mkPkg := func(markNIH bool) (*goir.Package, goir.TypeID, goir.TypeID) {
		p := goir.NewPackage("example.com/p", 8, 8)
		u64 := p.AddBasicType(goir.TypeUint64)
		stID := p.DeclareNamedType("example.com/p.Cell")
		if markNIH {
			p.MarkTypeNotInHeap(stID)
		}
		p.CompleteStructType(stID, []goir.FieldDesc{{Name: "V", TypeID: u64}})
		ptrID := p.AddPointerType(stID)
		// Wrap *Cell in 80 nested structs (arbitrary depth > 64) to verify O(1) precomputed HasAnyPointer.
		deep := ptrID
		for range 80 {
			deep = p.AddStructType("", []goir.FieldDesc{{Name: "F", TypeID: deep}})
		}
		sig := p.AddFuncType([]goir.TypeID{deep}, []goir.TypeID{deep}, 0, false)
		fb := p.NewFuncBuilder("example.com/p.Id", sig)
		b0 := fb.NewBlock()
		b0.Set(goir.Ret(fb.Param(0)))
		p.AddFunc(fb)
		p.Freeze()
		return p, stID, ptrID
	}

	pReg, regSt, _ := mkPkg(false)
	pNIH, nihSt, nihPtr := mkPkg(true)
	if pReg.Type(regSt).Identical(pNIH.Type(nihSt)) {
		t.Fatal("regular struct and NotInHeap struct must not compare Identical")
	}
	if goir.FuncBodyHash(pReg.Func("example.com/p.Id")) == goir.FuncBodyHash(pNIH.Func("example.com/p.Id")) {
		t.Fatal("FuncBodyHash must distinguish NotInHeap vs regular struct")
	}
	deepParam := pNIH.Func("example.com/p.Id").Sig().Param(0)
	if !deepParam.HasAnyPointer() || deepParam.HasPointers() {
		t.Fatalf("80-deep *NIH struct: HasAnyPointer=%v HasPointers=%v, want true/false", deepParam.HasAnyPointer(), deepParam.HasPointers())
	}

	dst := goir.NewPackage("example.com/dst", 8, 8)
	tm := goir.NewTypeMapper(dst)
	mappedSt, err := tm.MapType(pNIH.Type(nihSt), true, nil)
	if err != nil || !dst.Type(mappedSt).IsNotInHeap() {
		t.Fatalf("TypeMapper.MapType(nihSt): err=%v nih=%v", err, dst.Type(mappedSt).IsNotInHeap())
	}
	mappedPtr, err := tm.MapType(pNIH.Type(nihPtr), true, nil)
	if err != nil || dst.Type(mappedPtr).HasPointers() || !dst.Type(mappedPtr).HasAnyPointer() {
		t.Fatalf("TypeMapper.MapType(nihPtr): err=%v ptrs=%v anyPtr=%v", err, dst.Type(mappedPtr).HasPointers(), dst.Type(mappedPtr).HasAnyPointer())
	}
}
