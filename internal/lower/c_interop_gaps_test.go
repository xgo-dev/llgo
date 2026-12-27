package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildCrossPkgForLower(t *testing.T, depPath, depSrc, mainSrc string, spec *target.Spec) *goir.Package {
	t.Helper()
	check := func(pkgPath, src string, imp gotypes.Importer) (*types.Package, *token.FileSet, *ast.File, *directive.FileDirectives, *gotypes.Info) {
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

	depTpkg, _, _, _, _ := check(depPath, depSrc, nil)
	imp := types.ImporterFromExportData(map[string][]byte{depPath: depTpkg.ExportData()}, nil)
	mainTpkg, mainFset, mainFile, mainFD, mainInfo := check("main", mainSrc, imp)
	pkg, err := goir.BuildPackage(goir.BuildConfig{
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
	return pkg
}

func TestCrossPackageVariadicCCallEmitsVariadicLLVMIRAndPromotions(t *testing.T) {
	const depPath = "example.com/cvar"
	const depSrc = `package cvar

//go:linkname FmtVar C.fmt_var
func FmtVar(format *byte, __llgo_va_list ...any) int32
`
	const mainSrc = `package main

import "example.com/cvar"

func CallCross(fmt *byte, i int32, f32 float32, f64 float64, s8 int8, u16 uint16, b bool, p *byte) int32 {
	return cvar.FmtVar(fmt, i, f32, f64, s8, u16, b, p)
}
`
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "amd64"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildCrossPkgForLower(t, depPath, depSrc, mainSrc, spec)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range []string{
				"i32 (ptr, ...) @fmt_var(",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s/%s IR missing %q:\n%s", tc.goos, tc.goarch, want, ir)
				}
			}
		})
	}
}

func TestInlinedVariadicOpForeignCallUsesAuxIntWithoutLocalDecl(t *testing.T) {
	// Simulates a variadic OpForeignCall cloned into a caller package by
	// cross-package inlining when the caller has NO local bodyless declaration.
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	p := goir.NewPackage("main", 8, 8)
	i32T := p.AddBasicType(goir.TypeInt32)
	f32T := p.AddBasicType(goir.TypeFloat32)
	u8T := p.AddBasicType(goir.TypeUint8)
	ptrU8 := p.AddPointerType(u8T)
	sig := p.AddFuncType([]goir.TypeID{ptrU8, f32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	symFmt := p.AddSymbol("ext_var_inlined")

	fb := p.NewFuncBuilder("main.InlinedCall", sig)
	b0 := fb.NewBlock()
	// AuxInt = 2 encodes variadic=true with nFixed=1 (format ptr).
	res, _ := b0.AddMemOp(goir.OpForeignCall, fb.InitMem(), 2, symFmt, 0, []goir.TypeID{i32T}, fb.Param(0), fb.Param(1))
	b0.Set(goir.Ret(res[0].ID()))
	p.AddFunc(fb)
	p.Freeze()

	cgu, err := lower.Run(p, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, "i32 (ptr, ...) @ext_var_inlined(") || !strings.Contains(ir, "fpext float ") {
		t.Fatalf("inlined variadic OpForeignCall must emit variadic call + float promotion:\n%s", ir)
	}
}

func TestRawCFuncPtrBoxVsGoIndirectFuncVal(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const depPath = "example.com/cfuncdep"
	const depSrc = `package cfuncdep

type Quad struct {
	X, Y, Z, K int32
}

//go:linkname Demo1 C.demo1
func Demo1(q Quad) int32

//go:linkname Printf C.printf
func Printf(format *byte, __llgo_va_list ...any) int32
`
	const mainSrc = `package main

import (
	"unsafe"
	"example.com/cfuncdep"
)

//go:linkname localDemo C.local_demo
func localDemo(q cfuncdep.Quad) int32

//go:noinline
func cFunc(fn any) unsafe.Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]unsafe.Pointer)(unsafe.Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*unsafe.Pointer)(data)
}

func ExtractRaw() (unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) {
	return cFunc(localDemo), cFunc(cfuncdep.Demo1), cFunc(cfuncdep.Printf)
}

func CallViaGoFuncVal() (func(cfuncdep.Quad) int32, func(cfuncdep.Quad) int32) {
	f1 := localDemo
	f2 := cfuncdep.Demo1
	return f1, f2
}
`
	pkg := buildCrossPkgForLower(t, depPath, depSrc, mainSrc, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}

	// ExtractRaw must box raw @local_demo, @demo1, @printf (NOT $gowrap$fval).
	start := strings.Index(ir, `define `)
	extIdx := strings.Index(ir, `@"main.ExtractRaw"(`)
	if start < 0 || extIdx < 0 {
		t.Fatalf("missing main.ExtractRaw in IR:\n%s", ir)
	}
	extEnd := strings.Index(ir[extIdx:], "\n}\n")
	extBody := ir[extIdx : extIdx+extEnd]
	for _, want := range []string{"store ptr @local_demo", "store ptr @demo1", "store ptr @printf"} {
		if !strings.Contains(extBody, want) {
			t.Fatalf("ExtractRaw missing raw C symbol store %q:\n%s", want, extBody)
		}
	}
	for _, forbid := range []string{"local_demo$gowrap", "demo1$gowrap", "printf$gowrap"} {
		if strings.Contains(extBody, forbid) {
			t.Fatalf("ExtractRaw unexpectedly referenced Go wrapper %q:\n%s", forbid, extBody)
		}
	}

	// CallViaGoFuncVal must still synthesize and use $gowrap for Go indirect calls.
	for _, want := range []string{`define internal i32 @"local_demo$gowrap"`, `define internal i32 @"demo1$gowrap"`} {
		if !strings.Contains(ir, want) {
			t.Fatalf("IR missing Go indirect wrapper %q:\n%s", want, ir)
		}
	}
}
