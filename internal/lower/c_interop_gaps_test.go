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
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildMultiPkgForLower(t *testing.T, deps []struct{ path, src string }, mainPath, mainSrc string, spec *target.Spec) *goir.Package {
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

	exports := make(map[string][]byte, len(deps))
	for _, dep := range deps {
		imp := types.ImporterFromExportData(exports, nil)
		depTpkg, _, _, _, _ := check(dep.path, dep.src, imp)
		exports[dep.path] = depTpkg.ExportData()
	}
	imp := types.ImporterFromExportData(exports, nil)
	mainTpkg, mainFset, mainFile, mainFD, mainInfo := check(mainPath, mainSrc, imp)
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{mainFD},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, mainTpkg, mainFset, []*ast.File{mainFile}, mainInfo)
	if err != nil {
		t.Fatalf("BuildPackage(%s): %v", mainPath, err)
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
			pkg := buildMultiPkgForLower(t, []struct{ path, src string }{{depPath, depSrc}}, "main", mainSrc, spec)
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

func TestRawCFuncPtrExtractionVsAnyBoxGoWrap(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const cLibPath = "github.com/goplus/lib/c"
	const cLibSrc = `package c

import "unsafe"

type Pointer = unsafe.Pointer

func Func(fn any) Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]Pointer)(Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*Pointer)(data)
}
`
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
	"github.com/goplus/lib/c"
)

//go:linkname localDemo C.local_demo
func localDemo(q cfuncdep.Quad) int32

//go:noinline
func boxAny(v any) any { return v }

func ExtractRaw() (unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) {
	return c.Func(localDemo), c.Func(cfuncdep.Demo1), c.Func(cfuncdep.Printf)
}

func BoxForReflect() (any, any) {
	return boxAny(localDemo), boxAny(cfuncdep.Demo1)
}

func CallViaGoFuncVal() (func(cfuncdep.Quad) int32, func(cfuncdep.Quad) int32) {
	f1 := localDemo
	f2 := cfuncdep.Demo1
	return f1, f2
}
`
	pkg := buildMultiPkgForLower(t, []struct{ path, src string }{
		{cLibPath, cLibSrc},
		{depPath, depSrc},
	}, "main", mainSrc, spec)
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

	extractBody := func(fnName string) string {
		t.Helper()
		idx := strings.Index(ir, fnName)
		if idx < 0 {
			t.Fatalf("missing %s in IR:\n%s", fnName, ir)
		}
		end := strings.Index(ir[idx:], "\n}\n")
		if end < 0 {
			t.Fatalf("unterminated %s in IR", fnName)
		}
		return ir[idx : idx+end]
	}

	// 1. c.Func(...) must return raw @local_demo, @demo1, @printf with zero $gowrap.
	extBody := extractBody(`@"main.ExtractRaw"(`)
	for _, want := range []string{"@local_demo", "@demo1", "@printf"} {
		if !strings.Contains(extBody, want) {
			t.Fatalf("ExtractRaw missing raw C symbol %q:\n%s", want, extBody)
		}
	}
	for _, forbid := range []string{"local_demo$gowrap", "demo1$gowrap", "printf$gowrap"} {
		if strings.Contains(extBody, forbid) {
			t.Fatalf("ExtractRaw unexpectedly referenced Go wrapper %q:\n%s", forbid, extBody)
		}
	}

	// 2. Boxing into ordinary any (such as reflect.ValueOf) must box $gowrap$fval (not raw C ptr).
	boxBody := extractBody(`@"main.BoxForReflect"(`)
	for _, want := range []string{`@"local_demo$gowrap$fval"`, `@"demo1$gowrap$fval"`} {
		if !strings.Contains(boxBody, want) {
			t.Fatalf("BoxForReflect missing Go funcval %q:\n%s", want, boxBody)
		}
	}

	// 3. CallViaGoFuncVal must still synthesize and use $gowrap for Go indirect calls.
	for _, want := range []string{`define internal i32 @"local_demo$gowrap"`, `define internal i32 @"demo1$gowrap"`} {
		if !strings.Contains(ir, want) {
			t.Fatalf("IR missing Go indirect wrapper %q:\n%s", want, ir)
		}
	}
}

func TestLower_LinkMethodItabNoCFenceWithoutCallbacksAndMathBodies(t *testing.T) {
	t.Run("link_methods_and_no_cfence_without_callbacks", func(t *testing.T) {
		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		const src = `package main

type Box struct{ X int32 }

//llgo:link (*Box).AddNonBlock C.c_obj_add
//llgo:nonblocking
func (b *Box) AddNonBlock(y int32) int32 { return 0 }

//llgo:link (*Box).AddBlock C.c_obj_add_blk
func (b *Box) AddBlock(y int32) int32 { return 0 }

//llgo:link Box.ValNonBlock C.c_val_add
//llgo:nonblocking
func (b Box) ValNonBlock(y int32) int32 { return 0 }

type Adder interface {
	AddNonBlock(int32) int32
	AddBlock(int32) int32
}

func UseIface(b *Box, y int32) int32 {
	var a Adder = b
	return a.AddNonBlock(y) + a.AddBlock(y) + b.ValNonBlock(y)
}

func main() {
	var b Box
	_ = UseIface(&b, 3)
}
`
		pkg := buildMultiPkgForLower(t, nil, "main", src, spec)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
		if facts.HasCCallback() {
			t.Fatal("expected HasCCallback() == false when zero //export or Go cdecl callbacks exist")
		}
		cgu, err := lower.Run(pkg, facts, lower.Options{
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
		// 1. Go-ABI method wrappers must be defined and referenced by itab.
		for _, want := range []string{
			`define i32 @"(*main.Box).AddNonBlock"`,
			`define i32 @"(*main.Box).AddBlock"`,
			`call i32 @c_obj_add(`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("missing %q in lowered IR:\n%s", want, ir)
			}
		}
		// 2. Zero $cfence wrappers / safe-token checks when HasCCallback == false.
		for _, forbid := range []string{"$cfence", "__llgo_cfence_safe_token"} {
			if strings.Contains(ir, forbid) {
				t.Fatalf("non-callback program unexpectedly emitted %q:\n%s", forbid, ir)
			}
		}
	})

	t.Run("math_intrinsic_function_bodies", func(t *testing.T) {
		const mathSrc = `package math

func Sqrt(x float64) float64 {
	var r float64
	for i := 0; i < 4; i++ {
		r += x
	}
	return r
}

func Abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func Floor(x float64) float64 { return x }
func Ceil(x float64) float64  { return x }
func Trunc(x float64) float64 { return x }
func Round(x float64) float64 { return x }
func RoundToEven(x float64) float64 { return x }
func FMA(x, y, z float64) float64 { return x*y + z }
`
		for _, tc := range []struct {
			goos, goarch string
			want         []string
			forbid       []string
		}{
			{
				goos: "linux", goarch: "amd64",
				want:   []string{`"llvm.sqrt.f64"`, `"llvm.fabs.f64"`},
				forbid: []string{`"llvm.floor.f64"`, `"llvm.fma.f64"`},
			},
			{
				goos: "darwin", goarch: "arm64",
				want: []string{
					`"llvm.sqrt.f64"`, `"llvm.fabs.f64"`,
					`"llvm.floor.f64"`, `"llvm.ceil.f64"`, `"llvm.trunc.f64"`,
					`"llvm.round.f64"`, `"llvm.roundeven.f64"`, `"llvm.fma.f64"`,
				},
			},
		} {
			t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
				spec, err := target.Resolve(tc.goos, tc.goarch, "")
				if err != nil {
					t.Fatal(err)
				}
				pkg := buildMultiPkgForLower(t, nil, "math", mathSrc, spec)
				cgu, err := lower.Run(pkg, nil, lower.Options{
					Target: spec,
					GCCaps: gc.ProfilePrecise.Caps(),
				})
				if err != nil {
					t.Fatalf("lower.Run(math): %v", err)
				}
				if err := cgu.Verify(); err != nil {
					t.Fatalf("cgu.Verify(math): %v", err)
				}
				ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
				if err != nil {
					t.Fatalf("llvm.EmitIR(math): %v", err)
				}
				for _, w := range tc.want {
					if !strings.Contains(ir, w) {
						t.Fatalf("%s/%s math IR missing %q:\n%s", tc.goos, tc.goarch, w, ir)
					}
				}
				for _, f := range tc.forbid {
					if strings.Contains(ir, f) {
						t.Fatalf("%s/%s math IR unexpectedly contained %q:\n%s", tc.goos, tc.goarch, f, ir)
					}
				}
			})
		}
	})
}
