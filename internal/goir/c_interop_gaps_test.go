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

func buildTwoPkgGoIR(t *testing.T, depPath, depSrc, mainSrc string, spec *target.Spec) (*goir.Package, *goir.Package) {
	t.Helper()
	checkPkg := func(pkgPath, src string, imp gotypes.Importer) (*types.Package, *token.FileSet, *ast.File, *directive.FileDirectives, *gotypes.Info) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "pkg.go", src, parser.ParseComments)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", pkgPath, err)
		}
		fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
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
			Importer:  imp,
		}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
		if err != nil {
			t.Fatalf("types.Check(%s): %v", pkgPath, err)
		}
		return tpkg, fset, file, fd, info
	}

	depTpkg, depFset, depFile, depFD, depInfo := checkPkg(depPath, depSrc, nil)
	depGoIR, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{depFD},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, depTpkg, depFset, []*ast.File{depFile}, depInfo)
	if err != nil {
		t.Fatalf("BuildPackage(%s): %v", depPath, err)
	}

	imp := types.ImporterFromExportData(map[string][]byte{depPath: depTpkg.ExportData()}, nil)
	mainTpkg, mainFset, mainFile, mainFD, mainInfo := checkPkg("main", mainSrc, imp)
	mainGoIR, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{mainFD},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, mainTpkg, mainFset, []*ast.File{mainFile}, mainInfo)
	if err != nil {
		t.Fatalf("BuildPackage(main): %v", err)
	}
	return depGoIR, mainGoIR
}

func TestCrossPackageVariadicForeignCallAndNativeFuncAnyBox(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const depPath = "example.com/cdep"
	const depSrc = `package cdep

type Quad struct {
	X, Y, Z, K int32
}

//go:linkname MyPrintf C.my_printf
func MyPrintf(format *byte, __llgo_va_list ...any) int32

//go:linkname Demo1 C.demo1
func Demo1(q Quad) int32
`
	const mainSrc = `package main

import (
	"unsafe"
	"example.com/cdep"
)

//go:linkname localDemo C.local_demo
func localDemo(q cdep.Quad) int32

func takeAny(fn any) unsafe.Pointer {
	if fn == nil {
		return nil
	}
	return nil
}

func CallCrossVar(fmt *byte, n int32, f32 float32, f64 float64) int32 {
	return cdep.MyPrintf(fmt, n, f32, f64)
}

func ExtractRawPtrs() (unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) {
	return takeAny(localDemo), takeAny(cdep.Demo1), takeAny(cdep.MyPrintf)
}

func UseGoFuncVals() (func(cdep.Quad) int32, func(cdep.Quad) int32) {
	f1 := localDemo
	f2 := cdep.Demo1
	return f1, f2
}
`
	_, mainPkg := buildTwoPkgGoIR(t, depPath, depSrc, mainSrc, spec)

	// 1. Caller package must have a bodyless native variadic declaration for my_printf.
	decl := mainPkg.Func("my_printf")
	if !decl.Valid() || !decl.IsDecl() {
		t.Fatalf("caller package missing bodyless decl my_printf")
	}
	if !decl.Sig().IsNativeFunc() || !decl.Sig().IsVariadic() || decl.Sig().NumParams() != 1 {
		t.Fatalf("my_printf decl sig: native=%v variadic=%v nFixed=%d, want (true, true, 1)",
			decl.Sig().IsNativeFunc(), decl.Sig().IsVariadic(), decl.Sig().NumParams())
	}

	// 2. OpForeignCall for cdep.MyPrintf must encode nFixed+1 == 2 in AuxInt.
	callFn := mainPkg.Func("main.CallCrossVar")
	foundCall := false
	for bi := range callFn.NumBlocks() {
		b := callFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpForeignCall && v.SymName() == "my_printf" {
				foundCall = true
				if v.AuxInt() != 2 {
					t.Fatalf("OpForeignCall[my_printf].AuxInt = %d, want 2 (nFixed=1)", v.AuxInt())
				}
			}
		}
	}
	if !foundCall {
		t.Fatalf("CallCrossVar missing OpForeignCall[my_printf]:\n%s", callFn.String())
	}

	// 3. Boxing localDemo, cdep.Demo1, cdep.MyPrintf into any must emit NativeFunc OpFuncAddr.
	extFn := mainPkg.Func("main.ExtractRawPtrs")
	nativeAddrs := make(map[string]bool)
	for bi := range extFn.NumBlocks() {
		b := extFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpFuncAddr {
				if !v.Type().IsNativeFunc() {
					t.Fatalf("ExtractRawPtrs OpFuncAddr[%s] has non-native type %s", v.SymName(), v.Type())
				}
				nativeAddrs[v.SymName()] = true
			}
		}
	}
	for _, want := range []string{"local_demo", "demo1", "my_printf"} {
		if !nativeAddrs[want] {
			t.Fatalf("ExtractRawPtrs missing native OpFuncAddr[%s], got %v", want, nativeAddrs)
		}
	}

	// 4. Assigning localDemo and cdep.Demo1 to Go func vars must emit Go-ABI OpFuncAddr
	//    AND ensure bodyless native decl demo1 exists in caller package for $gowrap.
	if d := mainPkg.Func("demo1"); !d.Valid() || !d.IsDecl() || !d.Sig().IsNativeFunc() {
		t.Fatalf("caller package missing bodyless native decl demo1")
	}
	goFn := mainPkg.Func("main.UseGoFuncVals")
	goAddrs := make(map[string]bool)
	for bi := range goFn.NumBlocks() {
		b := goFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpFuncAddr {
				if v.Type().IsNativeFunc() {
					t.Fatalf("UseGoFuncVals OpFuncAddr[%s] must keep Go func type, got %s", v.SymName(), v.Type())
				}
				goAddrs[v.SymName()] = true
			}
		}
	}
	for _, want := range []string{"local_demo", "demo1"} {
		if !goAddrs[want] {
			t.Fatalf("UseGoFuncVals missing Go OpFuncAddr[%s], got %v", want, goAddrs)
		}
	}
}
