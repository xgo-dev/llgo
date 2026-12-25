package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildCompatTestPkg(t *testing.T, pkgPath, goVer, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	dirs := []*directive.FileDirectives{directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeUser, GoVersion: goVer}).Check(fset, pkgPath, []*ast.File{file}, dirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         dirs,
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

// TestGoirWave3CompatFixes verifies Stage 2 lowering for:
//  1. Local named struct referencing enclosing generic type parameter T
//  2. Untyped float/complex shift counts lowered as uint constants
//  3. Tagless switch on interface(bool) comparing via interface equality
//  4. NaN propagation in float min/max
//  5. Go 1.26 new(expr) storing the initializer into the allocated object
//  6. Go 1.27 promoted embedded-field composite literals
func TestGoirWave3CompatFixes(t *testing.T) {
	t.Run("GenericLocalNamedTypeAndCoreFixes", func(t *testing.T) {
		src := `package compat

func Wrap[T any](v T) T {
	type box struct {
		val T
		tag int
	}
	b := box{val: v, tag: 7}
	return b.val
}

func UseWrap(s []int) ([]int, string) {
	return Wrap[[]int](s), Wrap[string]("hi")
}

func Shifts(x int) int {
	return (x << 1.) + (x << (1 + 0i))
}

func TaglessIfaceSwitch(x any) int {
	switch {
	case x:
		return 1
	default:
		return 0
	}
}

func FloatMin(a, b float64) float64 {
	return min(a, b)
}
`
		pkg := buildCompatTestPkg(t, "example.com/compat", "go1.24", src)

		wrapFn := pkg.Func("example.com/compat.Wrap[[]int]")
		if !wrapFn.IsDefined() {
			t.Fatal("missing instantiated generic Wrap[[]int]")
		}
		// Local named type `box` inside Wrap[[]int] and Wrap[string] must not collide
		// and must substitute T -> []int and T -> string independently.
		var foundSliceBox, foundStringBox bool
		for i := range pkg.NumTypes() {
			ty := pkg.Type(goir.TypeID(i))
			if ty.Kind() == goir.TypeStruct && strings.HasSuffix(ty.Name(), ".box") && ty.NumFields() == 2 {
				switch ty.FieldType(0).Kind() {
				case goir.TypeSlice:
					foundSliceBox = true
				case goir.TypeString:
					foundStringBox = true
				}
			}
		}
		if !foundSliceBox || !foundStringBox {
			t.Fatalf("local named struct box inside Wrap instantiations failed: slice=%v string=%v", foundSliceBox, foundStringBox)
		}

		// Shifts must emit unsigned OpConstInt counts, never float/complex.
		shFn := pkg.Func("example.com/compat.Shifts")
		for bi := range shFn.NumBlocks() {
			b := shFn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpShl && v.Arg(1).Type().Kind() != goir.TypeUint {
					t.Fatalf("Shifts OpShl count kind = %s, want uint", v.Arg(1).Type().Kind())
				}
			}
		}

		// FloatMin must include a NaN self-inequality check (OpCmpNE).
		minFn := pkg.Func("example.com/compat.FloatMin")
		hasNaNCheck := false
		for bi := range minFn.NumBlocks() {
			b := minFn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpCmpNE {
					hasNaNCheck = true
				}
			}
		}
		if !hasNaNCheck {
			t.Fatal("FloatMin missing NaN propagation OpCmpNE check")
		}
	})

	t.Run("Go126NewExpr", func(t *testing.T) {
		if strings.Compare(runtime.Version(), "go1.26") < 0 {
			t.Skip("requires Go 1.26+ host parser/typechecker")
		}
		src := `package newexpr

type Pair struct{ A, B int }

func ClonePair(p *Pair) *Pair {
	return new(*p)
}
`
		pkg := buildCompatTestPkg(t, "example.com/newexpr", "go1.26", src)
		fn := pkg.Func("example.com/newexpr.ClonePair")
		var hasAlloc, hasStore bool
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				switch b.Value(vi).Op() {
				case goir.OpHeapAlloc:
					hasAlloc = true
				case goir.OpStore:
					hasStore = true
				}
			}
		}
		if !hasAlloc || !hasStore {
			t.Fatalf("new(*p) expected OpHeapAlloc + OpStore, got alloc=%v store=%v", hasAlloc, hasStore)
		}
	})

	t.Run("Go127PromotedStructLit", func(t *testing.T) {
		if strings.Compare(runtime.Version(), "go1.27") < 0 {
			t.Skip("requires Go 1.27+ host parser/typechecker")
		}
		src := `package lit27

type Inner struct{ S string }
type Outer struct {
	A int
	Inner
}

func Make() Outer {
	return Outer{A: 1, S: "ok"}
}
`
		pkg := buildCompatTestPkg(t, "example.com/lit27", "go1.27", src)
		fn := pkg.Func("example.com/lit27.Make")
		fieldAddrs := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpFieldAddr {
					fieldAddrs++
				}
			}
		}
		// Outer.A (1 step) + Outer.Inner.S (2 steps) = 3 OpFieldAddr ops.
		if fieldAddrs < 3 {
			t.Fatalf("promoted struct literal expected >= 3 OpFieldAddr ops, got %d", fieldAddrs)
		}
	})

	t.Run("VarInitLocalNamedTypeNoCollision", func(t *testing.T) {
		src := `package localvar

type P int

var pkgP P = 1

var fns = []func() int{
	func() int { type P struct{ x, y int }; return P{1, 2}.x },
	func() int { type P struct{ a, b, c int }; return P{3, 4, 5}.c },
}
`
		pkg := buildCompatTestPkg(t, "example.com/localvar", "go1.24", src)
		var foundInt, found2, found3 bool
		for i := range pkg.NumTypes() {
			ty := pkg.Type(goir.TypeID(i))
			if ty.Name() == "example.com/localvar.P" && ty.Kind() == goir.TypeInt {
				foundInt = true
			}
			if ty.Kind() == goir.TypeStruct && strings.Contains(ty.Name(), ".init.P") {
				switch ty.NumFields() {
				case 2:
					found2 = true
				case 3:
					found3 = true
				}
			}
		}
		if !foundInt || !found2 || !found3 {
			t.Fatalf("expected distinct package P(int) and two var-init local structs P, got int=%v f2=%v f3=%v", foundInt, found2, found3)
		}
	})

	t.Run("UnsafeSliceStringCompoundShiftAndDupGenericLocal", func(t *testing.T) {
		src := `package compat2

import "unsafe"

func MakeViews(p *byte, ip *int, n int, u uint) (string, []int) {
	s := unsafe.String(p, n)
	sl := unsafe.Slice(ip, u)
	return s, sl
}

func ShiftVariants(x int, u uint, i int) int {
	x <<= 1.
	x >>= (1 + 0i)
	return (x << u) + (x >> i)
}

func MultiLocal[T any](v T, pick bool) T {
	if pick {
		type holder struct{ x T }
		return holder{x: v}.x
	}
	type holder struct {
		x   T
		pad int
	}
	return holder{x: v, pad: 1}.x
}

func UseMultiLocal(a int, b string) (int, string) {
	return MultiLocal[int](a, true), MultiLocal[string](b, false)
}
`
		pkg := buildCompatTestPkg(t, "example.com/compat2", "go1.24", src)

		mv := pkg.Func("example.com/compat2.MakeViews")
		var sawUnsafeStr, sawUnsafeSlice bool
		for bi := range mv.NumBlocks() {
			b := mv.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpIntrinsic {
					if v.SymName() == "unsafe.String" {
						sawUnsafeStr = true
					}
					if v.SymName() == "unsafe.Slice" {
						sawUnsafeSlice = true
					}
				}
			}
		}
		if !sawUnsafeStr || !sawUnsafeSlice {
			t.Fatalf("MakeViews expected unsafe.String and unsafe.Slice intrinsics, got str=%v slice=%v", sawUnsafeStr, sawUnsafeSlice)
		}

		sv := pkg.Func("example.com/compat2.ShiftVariants")
		if !sv.IsDefined() {
			t.Fatal("missing ShiftVariants")
		}
		// Verify both instantiated generic local holder types exist without colliding.
		holderCount := 0
		for i := range pkg.NumTypes() {
			ty := pkg.Type(goir.TypeID(i))
			if ty.Kind() == goir.TypeStruct && strings.Contains(ty.Name(), ".holder") {
				holderCount++
			}
		}
		if holderCount < 4 {
			t.Fatalf("expected 4 distinct instantiated holder structs (2 per instantiation), got %d", holderCount)
		}
	})

	t.Run("FloatMinMaxSignedZeroAndNaN", func(t *testing.T) {
		src := `package minmaxf

func MinF64(a, b float64) float64 { return min(a, b) }
func MaxF64(a, b float64) float64 { return max(a, b) }
func MinF32(a, b float32) float32 { return min(a, b) }
func MaxF32(a, b float32) float32 { return max(a, b) }
`
		pkg := buildCompatTestPkg(t, "example.com/minmaxf", "go1.24", src)
		for _, tc := range []struct {
			sym    string
			isMin  bool
			wantOp goir.Op
		}{
			{"example.com/minmaxf.MinF64", true, goir.OpSub},
			{"example.com/minmaxf.MaxF64", false, goir.OpAdd},
			{"example.com/minmaxf.MinF32", true, goir.OpSub},
			{"example.com/minmaxf.MaxF32", false, goir.OpAdd},
		} {
			fn := pkg.Func(tc.sym)
			if !fn.IsDefined() {
				t.Fatalf("missing %s", tc.sym)
			}
			var hasNaNCheck, hasZeroCmp, hasSignedZeroOp, hasNeg bool
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					op := b.Value(vi).Op()
					switch op {
					case goir.OpCmpNE:
						hasNaNCheck = true
					case goir.OpCmpEQ:
						hasZeroCmp = true
					case goir.OpNeg:
						hasNeg = true
					}
					if op == tc.wantOp {
						hasSignedZeroOp = true
					}
				}
			}
			if !hasNaNCheck || !hasZeroCmp || !hasSignedZeroOp || (tc.isMin && !hasNeg) {
				t.Fatalf("%s missing float min/max semantics: nan=%v zeroCmp=%v signedZeroOp(%s)=%v neg=%v\n%s",
					tc.sym, hasNaNCheck, hasZeroCmp, tc.wantOp, hasSignedZeroOp, hasNeg, fn.String())
			}
		}
	})
}
