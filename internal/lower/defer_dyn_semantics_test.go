package lower_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func lowerSemanticsSource(t *testing.T, goos, goarch, pkgPath, src string) *lir.CGU {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		t.Fatalf("target.Resolve(%s/%s): %v", goos, goarch, err)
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
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
		Cache:  &ssa.Cache{},
	})
	if err != nil {
		t.Fatalf("lower.Run(%s/%s): %v", goos, goarch, err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(%s/%s): %v", goos, goarch, err)
	}
	return cgu
}

func findLIRFunc(t *testing.T, cgu *lir.CGU, sym string) *lir.Func {
	t.Helper()
	for _, fn := range cgu.Funcs {
		if fn.Spec.Sym == sym {
			return fn
		}
	}
	t.Fatalf("missing LIR func %q", sym)
	return nil
}

func funcCallsSym(fn *lir.Func, sym string) bool {
	return countCallSym(fn, sym) > 0
}

func TestPrintFloatAndComplexCalls(t *testing.T) {
	src := `package pf

func PrintAll(f32 float32, f64 float64, c64 complex64, c128 complex128) {
	print(f32, f64, c64, c128)
	println(f32, f64, c64, c128)
}
`
	cgu := lowerSemanticsSource(t, "darwin", "arm64", "example.com/pf", src)
	fn := findLIRFunc(t, cgu, "example.com/pf.PrintAll")
	for _, sym := range []string{
		"runtime.printfloat32",
		"runtime.printfloat",
		"runtime.printcomplex64",
		"runtime.printcomplex128",
	} {
		if !funcCallsSym(fn, sym) {
			t.Fatalf("expected %s to call %s", fn.Spec.Sym, sym)
		}
	}
}

func TestBoundsCheck64And32BitAllModes(t *testing.T) {
	src := `package bchk

func IndexAndSlice(s []int, a *[8]int, str string, si int, ui uint, i64 int64, u64 uint64, u32 uint32) (int, byte) {
	x := s[si] + s[ui] + s[i64] + s[u64] + s[u32] + a[ui]
	b := str[si] + str[ui] + str[u64]
	_ = s[si:ui]
	_ = s[u64:u32]
	_ = s[si:ui:u64]
	_ = s[u32:u64:si]
	_ = a[si:ui]
	_ = a[si:ui:u64]
	_ = str[si:ui]
	_ = str[u64:u32]
	return x, b
}

func MakeSliceAndAppend(s []int, n int) []int {
	s = append(s, make([]int, n)...)
	return append(s, make([]int, 0, n)...)
}
`
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "386"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			cgu := lowerSemanticsSource(t, tc.goos, tc.goarch, "example.com/bchk", src)
			fn := findLIRFunc(t, cgu, "example.com/bchk.IndexAndSlice")
			if !funcCallsSym(fn, "runtime.panicBoundsCode") {
				t.Fatalf("expected runtime.panicBoundsCode in %s/%s", tc.goos, tc.goarch)
			}
		})
	}
}

func TestDynamicLoopDefersAndDeferChainUnwind(t *testing.T) {
	var manyDefers strings.Builder
	manyDefers.WriteString("func Many65() {\n")
	for i := 0; i < 66; i++ {
		fmt.Fprintf(&manyDefers, "\tdefer sink(%d)\n", i)
	}
	manyDefers.WriteString("}\n")

	src := `package ddefer

type Big [70000]byte
type Empty struct{}
type WithPtr struct{ P *int }

func sink(int) {}
func sinkPtr(p *int, b Big, e Empty, wp WithPtr) { _, _, _, _ = p, b, e, wp }

func LoopSingle(n int) {
	for i := 0; i < n; i++ {
		defer sink(i)
	}
}

func LoopMultiAndPanic(n int, p *int, fn func(), big Big) (out int) {
	for i := 0; i < n; i++ {
		defer sink(i)
		defer sinkPtr(p, big, Empty{}, WithPtr{P: p})
		defer fn()
		defer func() {
			if recover() != nil {
				out = i
			}
		}()
	}
	if n > 0 {
		panic("boom")
	}
	return out
}

func yield1(yield func(int) bool) { yield(1) }

func RangeFuncDeferAndPanic(fn func()) (out int) {
	defer sink(1)
	for v := range yield1 {
		defer sink(v)
		defer fn()
		defer func() {
			if recover() != nil {
				out = v
			}
		}()
	}
	if fn != nil {
		panic("boom")
	}
	return out
}
` + manyDefers.String()

	cgu := lowerSemanticsSource(t, "darwin", "arm64", "example.com/ddefer", src)
	for _, sym := range []string{
		"example.com/ddefer.LoopSingle",
		"example.com/ddefer.LoopMultiAndPanic",
		"example.com/ddefer.Many65",
	} {
		fn := findLIRFunc(t, cgu, sym)
		if !funcCallsSym(fn, "runtime.gcAlloc") {
			t.Fatalf("expected dynamic defer %s to call runtime.gcAlloc", sym)
		}
	}
	rfFn := findLIRFunc(t, cgu, "example.com/ddefer.RangeFuncDeferAndPanic")
	if !funcCallsSym(rfFn, "runtime.checkNil") {
		t.Fatalf("expected inlined $deferChain drain in %s to check nil fnVal", rfFn.Spec.Sym)
	}
}

func TestSliceCapRecursiveAppendZeroSizeAndSatFloatToInt(t *testing.T) {
	src := `package sem

type S []S

var zeroGlobal struct{}

func SliceCapAndEmptyBytes(s []int, str string, arr *[4]int) ([]int, string, []int, []byte, *[0]int, *struct{}) {
	a := s[len(s):len(s):len(s)]
	b := str[len(str):len(str)]
	c := arr[4:4:4]
	d := []byte(str)
	if len(d) > 0 {
		_ = d[0]
	}
	return a, b, c, []byte(""), new([0]int), &zeroGlobal
}

func RecursiveAppend(x S) S {
	x = append(x, x)
	return append(x, x...)
}

func FloatToInts(f32 float32, f64 float64) (int8, int16, int32, int64, uint8, uint16, uint32, uint64) {
	return int8(f32), int16(f64), int32(f32), int64(f64), uint8(f32), uint16(f64), uint32(f32), uint64(f64)
}
`
	cgu := lowerSemanticsSource(t, "darwin", "arm64", "example.com/sem", src)
	convFn := findLIRFunc(t, cgu, "example.com/sem.FloatToInts")
	sawSI, sawUI := false, false
	for bi := range convFn.NumBlocks() {
		b := convFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpHWIntrinsic {
				if v.AuxInt == int64(lir.HWFPToSISat) {
					sawSI = true
				}
				if v.AuxInt == int64(lir.HWFPToUISat) {
					sawUI = true
				}
			}
		}
	}
	if !sawSI || !sawUI {
		t.Fatalf("expected HWFPToSISat and HWFPToUISat in FloatToInts (sawSI=%v sawUI=%v)", sawSI, sawUI)
	}
}

func TestDeferAndGoNonVoidReturnLowering(t *testing.T) {
	src := `package nv

type Big struct {
	A, B, C, D, E, F uint64
}

func addInt(x int32) int32 { return x + 1 }
func makeBig(x uint64) Big { return Big{A: x, B: x + 1, C: x + 2, D: x + 3, E: x + 4, F: x + 5} }

func DeferNonVoid(n int32, cond bool) {
	defer addInt(n)
	if cond {
		defer makeBig(uint64(n))
	}
}

func GoNonVoid(n int32, fn func(int32) int32) {
	go addInt(n)
	go func(v int32) int32 { return v * 2 }(n)
	go fn(n)
	go makeBig(uint64(n))
}
`
	for _, targetPair := range [][2]string{{"wasip1", "wasm"}, {"darwin", "arm64"}} {
		cgu := lowerSemanticsSource(t, targetPair[0], targetPair[1], "example.com/nv", src)
		deferFn := findLIRFunc(t, cgu, "example.com/nv.DeferNonVoid")
		sawAddInt, sawMakeBig := false, false
		for bi := range deferFn.NumBlocks() {
			b := deferFn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				switch v.AuxSym {
				case "example.com/nv.addInt":
					sawAddInt = true
					if v.Type().Kind() == lir.PhysVoid {
						t.Fatalf("%s/%s: deferred call to addInt emitted PhysVoid instead of i32", targetPair[0], targetPair[1])
					}
				case "example.com/nv.makeBig":
					sawMakeBig = true
					callSig, hasSig := deferFn.CallSig(v.ID)
					hasSRet := hasSig && len(callSig.Params) > 0 && callSig.Params[0].IsSRet()
					if v.Type().Kind() == lir.PhysVoid && !hasSRet {
						t.Fatalf("%s/%s: deferred call to makeBig emitted void without sret slot", targetPair[0], targetPair[1])
					}
				}
			}
		}
		if !sawAddInt || !sawMakeBig {
			t.Fatalf("%s/%s: missing deferred calls (sawAddInt=%v sawMakeBig=%v)", targetPair[0], targetPair[1], sawAddInt, sawMakeBig)
		}

		// Every $go wrapper emitted for GoNonVoid must have a void return signature.
		goThunks := 0
		for _, fn := range cgu.Funcs {
			if strings.HasPrefix(fn.Spec.Sym, "example.com/nv.GoNonVoid$go") {
				goThunks++
				if len(fn.Spec.Sig.Results) != 0 {
					t.Fatalf("%s/%s: %s has non-void results %v", targetPair[0], targetPair[1], fn.Spec.Sym, fn.Spec.Sig.Results)
				}
			}
		}
		if goThunks < 4 {
			t.Fatalf("%s/%s: expected 4 void $go thunks for GoNonVoid, got %d", targetPair[0], targetPair[1], goThunks)
		}
	}
}
