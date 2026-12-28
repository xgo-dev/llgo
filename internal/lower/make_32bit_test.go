package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"math"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildAndLowerForTarget(t *testing.T, goos, goarch, preset, src string) *lir.CGU {
	t.Helper()
	var spec *target.Spec
	var err error
	if preset != "" {
		spec, err = target.Resolve("", "", preset)
	} else {
		spec, err = target.Resolve(goos, goarch, "")
	}
	if err != nil {
		t.Fatalf("resolve target (%s/%s/%s): %v", goos, goarch, preset, err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "make32.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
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
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/make32", []*ast.File{f}, nil, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	cgu, err := lower.Run(gpkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	return cgu
}

func hasWideMakeRangeGuard(fn *lir.Func, wantSelectVal int64) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op != lir.OpSelect || v.NumArgs() != 3 {
				continue
			}
			cond := v.Arg(0)
			ov := v.Arg(1)
			tr := v.Arg(2)
			if cond.Op != lir.OpICmp || cond.AuxInt != lir.ICmpUGT || cond.NumArgs() != 2 {
				continue
			}
			lim := cond.Arg(1)
			if lim.Op == lir.OpConstInt && lim.AuxInt == math.MaxInt32 &&
				ov.Op == lir.OpConstInt && ov.AuxInt == wantSelectVal &&
				tr.Op == lir.OpTrunc {
				return true
			}
		}
	}
	return false
}

func TestLower32BitWideMakeOverflowGuards(t *testing.T) {
	src := `package make32

func SliceI64(n int64) []byte { return make([]byte, n) }
func SliceCapI64(c int64) []byte { return make([]byte, 0, c) }
func SliceU64(n uint64) []byte { return make([]byte, n) }
func SliceStackI64(n int64) int { s := make([]byte, n, 8); return len(s) }
func FusedAppendI64(s []byte, n int64) []byte { return append(s, make([]byte, n)...) }
func ChanI64(n int64) chan byte { return make(chan byte, n) }
func ChanU64(n uint64) chan byte { return make(chan byte, n) }
func MapI64(n int64) map[int]int { return make(map[int]int, n) }
func MapU64(n uint64) map[int]int { return make(map[int]int, n) }
`
	for _, tgt := range []struct {
		name   string
		goos   string
		goarch string
		preset string
	}{
		{"linux_386", "linux", "386", ""},
		{"thumbv7m", "", "", "thumbv7m-none-eabi"},
	} {
		t.Run(tgt.name, func(t *testing.T) {
			cgu := buildAndLowerForTarget(t, tgt.goos, tgt.goarch, tgt.preset, src)
			cases := []struct {
				sym      string
				overflow int64
			}{
				{"example.com/make32.SliceI64", -1},
				{"example.com/make32.SliceCapI64", -1},
				{"example.com/make32.SliceU64", -1},
				{"example.com/make32.SliceStackI64", -1},
				{"example.com/make32.FusedAppendI64", -1},
				{"example.com/make32.ChanI64", -1},
				{"example.com/make32.ChanU64", -1},
				{"example.com/make32.MapI64", 0},
				{"example.com/make32.MapU64", 0},
			}
			for _, tc := range cases {
				fn := cgu.Func(tc.sym)
				if fn == nil {
					t.Fatalf("%s: missing lowered func %s", tgt.name, tc.sym)
				}
				if !hasWideMakeRangeGuard(fn, tc.overflow) {
					t.Fatalf("%s: %s missing 32-bit ICmpUGT(MaxInt32) + Select(%d, Trunc) guard",
						tgt.name, tc.sym, tc.overflow)
				}
			}
		})
	}

	t.Run("linux_amd64_no_redundant_32bit_guard", func(t *testing.T) {
		cgu := buildAndLowerForTarget(t, "linux", "amd64", "", src)
		for _, sym := range []string{
			"example.com/make32.SliceI64",
			"example.com/make32.ChanI64",
			"example.com/make32.MapI64",
		} {
			fn := cgu.Func(sym)
			if fn == nil {
				t.Fatalf("missing %s", sym)
			}
			if hasWideMakeRangeGuard(fn, -1) || hasWideMakeRangeGuard(fn, 0) {
				t.Fatalf("amd64 %s should not emit 32-bit truncation guard", sym)
			}
		}
	})
}

func funcContainsOp(fn *lir.Func, want lir.Op) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op == want {
				return true
			}
		}
	}
	return false
}

func TestLowerUnsafeAddOffsetSignedness(t *testing.T) {
	src := `package make32

import "unsafe"

func AddU8Direct(p unsafe.Pointer, n uint8) unsafe.Pointer   { return unsafe.Add(p, n) }
func AddU16Direct(p unsafe.Pointer, n uint16) unsafe.Pointer { return unsafe.Add(p, n) }
func AddU32Direct(p unsafe.Pointer, n uint32) unsafe.Pointer { return unsafe.Add(p, n) }
func AddI8Direct(p unsafe.Pointer, n int8) unsafe.Pointer    { return unsafe.Add(p, n) }
func AddI16Direct(p unsafe.Pointer, n int16) unsafe.Pointer  { return unsafe.Add(p, n) }
func AddI32Direct(p unsafe.Pointer, n int32) unsafe.Pointer  { return unsafe.Add(p, n) }

func pairU8(p unsafe.Pointer, n uint8) (unsafe.Pointer, uint8)    { return p, n }
func pairU32(p unsafe.Pointer, n uint32) (unsafe.Pointer, uint32) { return p, n }
func pairI8(p unsafe.Pointer, n int8) (unsafe.Pointer, int8)      { return p, n }

func AddU8Tuple(p unsafe.Pointer, n uint8) unsafe.Pointer   { return unsafe.Add(pairU8(p, n)) }
func AddU32Tuple(p unsafe.Pointer, n uint32) unsafe.Pointer { return unsafe.Add(pairU32(p, n)) }
func AddI8Tuple(p unsafe.Pointer, n int8) unsafe.Pointer    { return unsafe.Add(pairI8(p, n)) }
`
	cgu := buildAndLowerForTarget(t, "linux", "amd64", "", src)
	for _, sym := range []string{
		"example.com/make32.AddU8Direct",
		"example.com/make32.AddU16Direct",
		"example.com/make32.AddU32Direct",
		"example.com/make32.AddU8Tuple",
		"example.com/make32.AddU32Tuple",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if !funcContainsOp(fn, lir.OpZExt) || funcContainsOp(fn, lir.OpSExt) {
			t.Fatalf("%s: expected OpZExt (without OpSExt) for unsigned unsafe.Add offset", sym)
		}
	}
	for _, sym := range []string{
		"example.com/make32.AddI8Direct",
		"example.com/make32.AddI16Direct",
		"example.com/make32.AddI32Direct",
		"example.com/make32.AddI8Tuple",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if !funcContainsOp(fn, lir.OpSExt) {
			t.Fatalf("%s: expected OpSExt for signed unsafe.Add offset", sym)
		}
	}
}
