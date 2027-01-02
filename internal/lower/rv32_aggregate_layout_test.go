package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
	lltypes "github.com/xgo-dev/llgo/types"
)

const rv32LibSrc = `package rv32lib

type Pair struct {
	P *int
	N int64
}

type Nested struct {
	B byte
	I Pair
}

var Global Pair

//go:noinline
func Copy(x Pair) Pair {
	y := x
	Global = y
	return Global
}

//go:noinline
func CopyNested(x Nested) Nested { return x }
`

const rv32MainSrc = `package main

import "example.com/rv32lib"

var MainGlobal rv32lib.Pair

//go:noinline
func LocalCopy(x rv32lib.Pair) rv32lib.Pair {
	y := x
	MainGlobal = y
	return rv32lib.Copy(y)
}

//go:noinline
func LocalNested(x rv32lib.Nested) rv32lib.Nested {
	return rv32lib.CopyNested(x)
}

func main() {
	n := new(int)
	*n = 7
	p := rv32lib.Pair{P: n, N: 1<<33 + 9}
	q := LocalCopy(p)
	_ = LocalNested(rv32lib.Nested{B: 3, I: q})
}
`

func TestRV32AggregateLayoutThroughGlobalsCopiesAndCrossPackageCalls(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	depPkg := buildGoIRFromSource(t, "example.com/rv32lib", rv32LibSrc, spec, directive.ScopeUser)
	depCGU, err := lower.Run(depPkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower dep: %v", err)
	}
	if err := depCGU.Verify(); err != nil {
		t.Fatalf("dep Verify: %v", err)
	}

	mainPkg := buildMultiPkgForLower(t,
		[]struct{ path, src string }{{"example.com/rv32lib", rv32LibSrc}},
		"main", rv32MainSrc, spec)
	mainCGU, err := lower.Run(mainPkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower main: %v", err)
	}
	if err := mainCGU.Verify(); err != nil {
		t.Fatalf("main Verify: %v", err)
	}

	checkPairType := func(cgu *lir.CGU, name string, id lir.TypeID) {
		t.Helper()
		pt := cgu.Type(id)
		if pt.Size() != 12 || pt.Align() != 4 || !pt.IsPacked() {
			t.Fatalf("%s phys = size %d align %d packed %v, want 12/4/true",
				name, pt.Size(), pt.Align(), pt.IsPacked())
		}
	}
	checkFuncPair := func(cgu *lir.CGU, sym string) {
		t.Helper()
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing func %s", sym)
		}
		if fn.Spec.Sig.CallConv != lir.CCGo {
			t.Fatalf("%s call conv = %v, want Go", sym, fn.Spec.Sig.CallConv)
		}
		if len(fn.Spec.Sig.Params) != 1 || len(fn.Spec.Sig.Results) != 1 {
			t.Fatalf("%s sig = params %d results %d, want 1/1", sym, len(fn.Spec.Sig.Params), len(fn.Spec.Sig.Results))
		}
		pt := cgu.Type(fn.Spec.Sig.Params[0].TypeID)
		rt := cgu.Type(fn.Spec.Sig.Results[0])
		if pt.ID() != rt.ID() {
			t.Fatalf("%s param/result physical types differ", sym)
		}
		checkPairType(cgu, sym, pt.ID())
	}

	// Copy has one Pair parameter and one Pair result in the dependency CGU;
	// LocalCopy in main crosses the package boundary and returns the same type.
	checkFuncPair(depCGU, "example.com/rv32lib.Copy")
	checkFuncPair(mainCGU, "main.LocalCopy")

	// The dependency global has Go size 12 and align 4 (never LLVM's 16/8).
	depGlobal := findGlobal(depCGU, "example.com/rv32lib.Global")
	if depGlobal == nil {
		t.Fatal("missing rv32lib.Global")
	}
	gpt := depCGU.Type(depGlobal.TypeID)
	if gpt.Size() != 12 || gpt.Align() != 4 || !gpt.IsPacked() {
		t.Fatalf("rv32lib.Global physical = size %d align %d packed %v, want 12/4/true",
			gpt.Size(), gpt.Align(), gpt.IsPacked())
	}
	if len(depGlobal.Data) != 0 && len(depGlobal.Data) != 12 {
		t.Fatalf("rv32lib.Global initializer bytes = %d, want 0 or 12", len(depGlobal.Data))
	}
	if depGlobal.Align != 4 {
		t.Fatalf("rv32lib.Global align = %d, want 4", depGlobal.Align)
	}

	// Nested aggregate in the caller is also packed to the Go layout (16 bytes).
	nestedFn := depCGU.Func("example.com/rv32lib.CopyNested")
	if nestedFn == nil {
		t.Fatal("missing CopyNested")
	}
	nestedPT := depCGU.Type(nestedFn.Spec.Sig.Params[0].TypeID)
	if nestedPT.Size() != 16 || nestedPT.Align() != 4 || !nestedPT.IsPacked() {
		t.Fatalf("Nested physical = size %d align %d packed %v, want 16/4/true",
			nestedPT.Size(), nestedPT.Align(), nestedPT.IsPacked())
	}

	ir, err := llvm.EmitIR(mainCGU, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		`target triple = "riscv32-unknown-none-elf"`,
		`@"main.MainGlobal" = global <{ ptr, i64 }> zeroinitializer, align 4`,
		`define <{ ptr, i64 }> @"main.LocalCopy"(<{ ptr, i64 }> %p0)`,
		`call <{ ptr, i64 }> @"example.com/rv32lib.Copy"(<{ ptr, i64 }> %p0)`,
		`define <{ i8, [3 x i8], <{ ptr, i64 }> }> @"main.LocalNested"(<{ i8, [3 x i8], <{ ptr, i64 }> }> %p0)`,
		`call <{ i8, [3 x i8], <{ ptr, i64 }> }> @"example.com/rv32lib.CopyNested"`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("main IR missing %q:\n%s", want, ir)
		}
	}
}

func buildHostLayoutGoIR(t *testing.T, pkgPath, src string, spec *target.Spec) *goir.Package {
	t.Helper()
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	stubFS := token.NewFileSet()
	stubFile, err := parser.ParseFile(stubFS, "structs.go", "package structs\ntype HostLayout struct{}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	stubPkg, err := (&lltypes.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(stubFS, "structs", []*ast.File{stubFile}, nil, &gotypes.Info{Defs: make(map[*ast.Ident]gotypes.Object), Uses: make(map[*ast.Ident]gotypes.Object)})
	if err != nil {
		t.Fatalf("stub structs: %v", err)
	}
	imp := lltypes.ImporterFromExportData(map[string][]byte{"structs": stubPkg.ExportData()}, nil)

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	tpkg, err := (&lltypes.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
		Importer:  imp,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return pkg
}

func TestRV32HostLayoutCABIAndExpandedLayout(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package main

import "structs"

type HL struct {
	_ structs.HostLayout
	P *byte
	N int64
}

//llgo:link cIn C.c_in
func cIn(x HL) HL { return x }

//export GoIn
func GoIn(x HL) HL { return x }

func CallC(x HL) HL { return cIn(x) }

func CallGo(x HL) HL { return GoIn(x) }
`
	pkg := buildHostLayoutGoIR(t, "main", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	// Check both the Go-side C call (Go -> C) and the exported C-callable
	// wrapper (C -> Go) have the C ABI layout of the 16-byte HostLayout struct.
	callC := cgu.Func("main.CallC")
	if callC == nil {
		t.Fatal("missing main.CallC")
	}
	if len(callC.Spec.Sig.Params) != 1 {
		t.Fatalf("main.CallC params = %d, want 1", len(callC.Spec.Sig.Params))
	}
	hlPT := cgu.Type(callC.Spec.Sig.Params[0].TypeID)
	if hlPT.Size() != 16 || hlPT.Align() != 8 || !hlPT.IsPacked() {
		t.Fatalf("HL physical = size %d align %d packed %v, want 16/8/true",
			hlPT.Size(), hlPT.Align(), hlPT.IsPacked())
	}
	var ptrOff, i64Off int64 = -1, -1
	for i := range hlPT.NumFields() {
		ft := hlPT.FieldType(i)
		switch ft.Kind() {
		case lir.PhysPtr:
			ptrOff = hlPT.FieldOffset(i)
		case lir.PhysI64:
			i64Off = hlPT.FieldOffset(i)
		}
	}
	if ptrOff != 0 || i64Off != 8 {
		t.Fatalf("HL physical fields = ptr@%d i64@%d, want 0/8", ptrOff, i64Off)
	}
	if cgu.Func("GoIn") == nil {
		t.Fatal("missing GoIn export wrapper")
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		"<{ {}, ptr, [4 x i8], i64 }>",
		"define void @GoIn(ptr sret([16 x i8]) align 8 %p0, ptr %p1)",
		"declare void @c_in(ptr sret([16 x i8]) align 8, ptr)",
		"call void @c_in(ptr sret([16 x i8]) align 8 %cabi.call.2.sret, ptr %cabi.call.2.p0)",
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("HostLayout IR missing %q:\n%s", want, ir)
		}
	}
	if !strings.Contains(ir, "store <{ {}, ptr, [4 x i8], i64 }> %p0, ptr %cabi.call.2.p0, align 8") {
		t.Fatalf("HostLayout Go->C argument must use the 16-byte packed layout:\n%s", ir)
	}

	// Compare against the same struct compiled by Clang for the identical
	// RV32 target: both must agree on size 16, align 8, and member at byte 8.
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	cmd := exec.Command(clangPath, "--target=riscv32-unknown-none-elf", "-O2", "-S", "-emit-llvm", "-x", "c", "-", "-o", "-")
	cmd.Stdin = strings.NewReader(`#include <stddef.h>
struct HL { void *p; long long n; };
_Static_assert(sizeof(struct HL) == 16, "size");
_Static_assert(_Alignof(struct HL) == 8, "align");
_Static_assert(offsetof(struct HL, n) == 8, "offset");
struct HL c_in(struct HL x) { return x; }
`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("clang: %v\n%s", err, out)
	}
	clangIR := string(out)
	for _, want := range []string{
		"%struct.HL = type { ptr, i64 }",
		"define dso_local void @c_in(",
	} {
		if !strings.Contains(clangIR, want) {
			t.Fatalf("Clang IR missing %q:\n%s", want, clangIR)
		}
	}
}

const wideTupleSrc = `package main

//go:noinline
func tuple(a int32, b int64) (int32, int64) { return a + 1, b + 2 }

//go:noinline
func pair64(a int64) (int64, bool) { return a + 1, a != 0 }

//go:noinline
func boolPair(a bool) (bool, int64) { return a, 0x12345678 }

func use() int64 {
	a, b := tuple(1, 2)
	c, ok := pair64(int64(a))
	flag, wide := boolPair(ok)
	if flag {
		return b + c + wide
	}
	return b
}
`

func TestWide64MultiResultIR(t *testing.T) {
	for _, name := range []string{"riscv32-none", "esp32s3"} {
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve("", "", name)
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildGoIRFromSource(t, "main", wideTupleSrc, spec, directive.ScopeUser)
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			fn := cgu.Func("main.tuple")
			if fn == nil {
				t.Fatal("missing main.tuple")
			}
			// Inspect the LIR signature first: the multi-result physical value
			// must be the packed 12-byte Go layout, not LLVM's natural 16-byte
			// { i32, i64 }.
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			if !strings.Contains(ir, `target datalayout = "e-m:e-p:32:32-i64:64-n32-S128"`) {
				t.Fatalf("unexpected data layout:\n%s", ir)
			}
			for _, want := range []string{
				`define <{ i32, i64 }> @"main.tuple"`,
				`call <{ i32, i64 }> @"main.tuple"`,
				`define <{ i64, i1, [3 x i8] }> @"main.pair64"`,
				`call <{ i64, i1, [3 x i8] }> @"main.pair64"`,
				`define <{ i1, [3 x i8], i64 }> @"main.boolPair"`,
				`call <{ i1, [3 x i8], i64 }> @"main.boolPair"`,
				`insertvalue <{ i1, [3 x i8], i64 }> %ret.1, i64 305419896, 2`,
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("multi-result IR missing %q:\n%s", want, ir)
				}
			}
			// The caller must extract the second logical result from physical
			// field 2, skipping the internal padding field.
			foundExtract := false
			for _, line := range strings.Split(ir, "\n") {
				line = strings.TrimSpace(line)
				if strings.Contains(line, "extractvalue <{ i1, [3 x i8], i64 }>") && strings.HasSuffix(line, ", 2") {
					foundExtract = true
					break
				}
			}
			if !foundExtract {
				t.Fatalf("multi-result IR missing boolPair result-1 extractvalue at physical index 2:\n%s", ir)
			}
		})
	}
}
