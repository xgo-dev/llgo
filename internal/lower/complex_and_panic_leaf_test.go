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
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRFromSourceForLower(t *testing.T, pkgPath, src string, spec *target.Spec) *goir.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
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
	tcfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}
	tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Config.Check failed: %v", err)
	}
	bcfg := goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}
	pkg, err := goir.BuildPackage(bcfg, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage failed: %v", err)
	}
	return pkg
}

func TestLowerComplexArithAndCmp(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package cmplxlower

func C128Arith(a, b complex128) (complex128, complex128, complex128, complex128, complex128) {
	return a + b, a - b, a * b, a / b, -a
}

func C64Arith(a, b complex64) (complex64, complex64, complex64, complex64, complex64) {
	return a + b, a - b, a * b, a / b, -a
}

func CmpAndConv(a, b complex128, c, d complex64) (bool, bool, bool, bool, complex64, complex128, float64, float32) {
	return a == b, a != b, c == d, c != d, complex64(a), complex128(c), real(a) + imag(b), real(c) + imag(d)
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/cmplxlower", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}

	for _, sym := range []string{
		"example.com/cmplxlower.C128Arith",
		"example.com/cmplxlower.C64Arith",
		"example.com/cmplxlower.CmpAndConv",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing lowered function %s", sym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op {
				case lir.OpIAdd, lir.OpISub, lir.OpIMul, lir.OpSDiv, lir.OpUDiv, lir.OpSRem, lir.OpURem, lir.OpICmp:
					t.Fatalf("%s must not emit integer op %v on complex values", sym, v.Op)
				}
			}
		}
	}

	// Verify complex128 arithmetic uses floating-point ops + Smith/C99 division intrinsics.
	c128Fn := cgu.Func("example.com/cmplxlower.C128Arith")
	if countOp(c128Fn, lir.OpFAdd) == 0 || countOp(c128Fn, lir.OpFSub) == 0 ||
		countOp(c128Fn, lir.OpFMul) == 0 || countOp(c128Fn, lir.OpFDiv) == 0 ||
		countOp(c128Fn, lir.OpFNeg) < 2 {
		t.Fatalf("C128Arith missing expected float ops: fadd=%d fsub=%d fmul=%d fdiv=%d fneg=%d",
			countOp(c128Fn, lir.OpFAdd), countOp(c128Fn, lir.OpFSub),
			countOp(c128Fn, lir.OpFMul), countOp(c128Fn, lir.OpFDiv), countOp(c128Fn, lir.OpFNeg))
	}

	// Verify complex64 division promotes to float64 and truncates back to float32.
	c64Fn := cgu.Func("example.com/cmplxlower.C64Arith")
	if countOp(c64Fn, lir.OpFPExt) < 4 || countOp(c64Fn, lir.OpFPTrunc) < 2 {
		t.Fatalf("C64Arith expected float64 promotion in complex64 div: fpext=%d fptrunc=%d",
			countOp(c64Fn, lir.OpFPExt), countOp(c64Fn, lir.OpFPTrunc))
	}

	// Emit LLVM textual IR and confirm zero invalid aggregate integer ops and valid fabs/copysign intrinsics.
	irText, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR failed: %v", err)
	}
	for _, want := range []string{
		`@"llvm.fabs.f64"`,
		`@"llvm.copysign.f64"`,
		`fcmp uno double`,
		`fcmp oeq double`,
		`fcmp une double`,
		`fcmp oeq float`,
		`fcmp une float`,
		`fneg double`,
		`fneg float`,
	} {
		if !strings.Contains(irText, want) {
			t.Fatalf("emitted LLVM IR missing %q", want)
		}
	}
}

func TestLowerPanickingLeafCalleeUsesInvokeUnderDefer(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package deferleaf

import "unsafe"

func PureAdd(a, b int) int {
	return a + b
}

func LeafBounds(b []byte) uint64 {
	_ = b[7]
	return uint64(b[0])
}

func LeafDiv(a, b int) int {
	return a / b
}

func LeafShift(x uint64, n int) uint64 {
	return x << n
}

func LeafNil(p *int) int {
	return *p
}

func LeafSliceArr(b []byte) [4]byte {
	return [4]byte(b)
}

func LeafUnsafeSlice(p *byte, n int) []byte {
	return unsafe.Slice(p, n)
}

func LeafUnsafeString(p *byte, n int) string {
	return unsafe.String(p, n)
}

func CallerWithDefer(b []byte, p *int, bp *byte, n int, ch chan int) (recovered bool) {
	defer func() {
		recovered = recover() != nil
	}()
	_ = PureAdd(1, 2)
	_ = LeafBounds(b)
	_ = LeafDiv(10, 0)
	_ = LeafShift(1, -1)
	_ = LeafNil(p)
	_ = LeafSliceArr(b)
	_ = LeafUnsafeSlice(bp, n)
	_ = LeafUnsafeString(bp, n)
	_ = [4]byte(b)
	_ = b[:4]
	_ = unsafe.Slice(bp, n)
	close(ch)
	return false
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/deferleaf", src, spec)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{})

	if !facts.Func("example.com/deferleaf.PureAdd").IsPureLeaf() {
		t.Fatal("PureAdd must remain IsPureLeaf()")
	}
	for _, sym := range []string{
		"example.com/deferleaf.LeafBounds",
		"example.com/deferleaf.LeafDiv",
		"example.com/deferleaf.LeafShift",
		"example.com/deferleaf.LeafNil",
		"example.com/deferleaf.LeafSliceArr",
		"example.com/deferleaf.LeafUnsafeSlice",
		"example.com/deferleaf.LeafUnsafeString",
	} {
		if facts.Func(sym).IsPureLeaf() {
			t.Fatalf("%s must NOT be IsPureLeaf() because it can panic", sym)
		}
	}

	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}

	caller := cgu.Func("example.com/deferleaf.CallerWithDefer")
	if caller == nil {
		t.Fatal("missing CallerWithDefer")
	}

	checkedSyms := make(map[string]int)
	noUnwindSyms := make(map[string]int)
	for bi := range caller.NumBlocks() {
		b := caller.BlockAt(bi)
		hasRetFlag := blockEndsWithRetFlagUnwind(caller, b)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op != lir.OpCall {
				continue
			}
			if v.HasFlag(lir.FlagNoUnwind) {
				noUnwindSyms[v.AuxSym]++
			} else if hasRetFlag {
				checkedSyms[v.AuxSym]++
			}
		}
	}

	if noUnwindSyms["example.com/deferleaf.PureAdd"] != 1 {
		t.Fatalf("PureAdd call should keep FlagNoUnwind, got %d", noUnwindSyms["example.com/deferleaf.PureAdd"])
	}
	if checkedSyms["example.com/deferleaf.PureAdd"] != 0 {
		t.Fatalf("PureAdd call should not need unwind check, got %d", checkedSyms["example.com/deferleaf.PureAdd"])
	}

	mustCheck := []string{
		"example.com/deferleaf.LeafBounds",
		"example.com/deferleaf.LeafDiv",
		"example.com/deferleaf.LeafShift",
		"example.com/deferleaf.LeafNil",
		"example.com/deferleaf.LeafSliceArr",
		"example.com/deferleaf.LeafUnsafeSlice",
		"example.com/deferleaf.LeafUnsafeString",
		"runtime.panicSliceConvert",
		"runtime.checkSliceBounds",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.closechan",
	}
	for _, sym := range mustCheck {
		if noUnwindSyms[sym] != 0 {
			t.Fatalf("%s call inside defer-bearing function must NOT carry FlagNoUnwind", sym)
		}
		if checkedSyms[sym] == 0 {
			t.Fatalf("%s call inside defer-bearing function must emit Return-Flag unwind check, checkedSyms=%v", sym, checkedSyms)
		}
	}

	if err := verifyLIRShadowFrameBalance(caller, map[string]bool{
		"example.com/deferleaf.LeafBounds":       true,
		"example.com/deferleaf.LeafDiv":          true,
		"example.com/deferleaf.LeafShift":        true,
		"example.com/deferleaf.LeafNil":          true,
		"example.com/deferleaf.LeafSliceArr":     true,
		"example.com/deferleaf.LeafUnsafeSlice":  true,
		"example.com/deferleaf.LeafUnsafeString": true,
		"runtime.panicSliceConvert":              true,
		"runtime.checkSliceBounds":               true,
		"runtime.panicunsafeslicelen":            true,
		"runtime.panicunsafeslicenilptr":         true,
		"runtime.closechan":                      true,
	}); err != nil {
		t.Fatalf("CallerWithDefer failed shadow-frame balance verification: %v", err)
	}
}

func TestLowerSliceOfArrayIndexAddrStride(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package arrslice

func ReadPair(s [][2]complex64, i int) complex64 {
	return s[i][1]
}
`
	pkg := buildGoIRFromSourceForLower(t, "example.com/arrslice", src, spec)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}
	fn := cgu.Func("example.com/arrslice.ReadPair")
	if fn == nil {
		t.Fatal("missing ReadPair")
	}
	var strides []int64
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpGEP {
				strides = append(strides, v.AuxInt)
			}
		}
	}
	// Outer s[i] steps by sizeof([2]complex64) == 16; inner [1] steps by sizeof(complex64) == 8.
	found16, found8 := false, false
	for _, st := range strides {
		if st == 16 {
			found16 = true
		}
		if st == 8 {
			found8 = true
		}
	}
	if !found16 || !found8 {
		t.Fatalf("ReadPair OpGEP strides = %v, want both 16 ([2]complex64) and 8 (complex64)", strides)
	}
}
