package goir_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildRegressionPkg(t *testing.T, spec *target.Spec, pkgPath, goVer, src string, embedFiles map[string][]byte) (*goir.Package, error) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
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
		GoVersion: goVer,
		Scope:     directive.ScopeUser,
		Importer:  importer.Default(),
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", goVer, err)
	}
	return goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		EmbedFiles:   embedFiles,
	}, tpkg, fset, []*ast.File{file}, info)
}

func buildGoIRPkg(t *testing.T, pkgPath, src string, embedFiles map[string][]byte) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := buildRegressionPkg(t, spec, pkgPath, "go1.27", src, embedFiles)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify: %v", err)
	}
	return pkg
}

func TestGoIRBuildCoreRegressions(t *testing.T) {
	spec64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Promoted ptr method skips OpNilCheck, iface method val emits direct OpNilCheck(iface),
	//    FieldVal slice/map index calls lower via OpCallIndirect, generic methods +
	//    unsafe.Sizeof/Alignof/Offsetof, closure OpClosureEnv precedes entry allocs,
	//    explicit float convert preserves OpConvert, float32/float64 min/max emits
	//    NaN/signed-zero guards, generic local named struct does not collide.
	const src = `package reg

import "unsafe"

type Inner struct{ N int }
func (p *Inner) CheckNil() bool { return p == nil }
type Outer struct{ *Inner }
type I interface{ M() }

func PromotedPtrMethod(o Outer) bool { return o.CheckNil() }
func IfaceMethodVal(x I) func()      { return x.M }

type Holder struct {
	fns  []func(int) int
	fmap map[string]func(int) int
}
type Wrap[T any] struct{ V T }

func CallFieldVals(h Holder) int {
	defer h.fns[0](1)
	var w Wrap[chan (<-chan int)]
	_ = w
	return h.fns[0](7) + h.fmap["k"](9)
}

type Scale struct{ Factor int64 }
func (s *Scale) Mul[T ~int | ~int64](v T) T { return v * T(s.Factor) }
func UseGenericMethod(sc *Scale) (int, int64) {
	return sc.Mul[int](2), (*Scale).Mul[int64](sc, 3)
}

type pair[T any] struct {
	Tag byte
	Val T
}
func sizeOf[T float32 | float64]() uintptr  { return unsafe.Sizeof(T(0)) }
func alignOf[T float32 | float64]() uintptr { return unsafe.Alignof(T(0)) }
func offsetOf[T float32 | float64]() uintptr {
	var p pair[T]
	return unsafe.Offsetof(p.Val)
}
func UseGenericUnsafe() uintptr {
	return sizeOf[float64]() + alignOf[float64]() + offsetOf[float64]() +
		sizeOf[float32]() + alignOf[float32]() + offsetOf[float32]()
}

func WrapLocal[T any](v T) T {
	type box struct {
		val T
		tag int
	}
	return box{val: v, tag: 1}.val
}
func UseWrapLocal(s []int) ([]int, string) { return WrapLocal[[]int](s), WrapLocal[string]("hi") }

var sink *int
func MakeClosure(x int) func(p int) int {
	return func(p int) int {
		sink = &p
		return x + p
	}
}

func ExplicitF64(a, b, c float64) float64 { return float64(a*b) + c }
func ImplicitF64(a, b, c float64) float64 { return a*b + c }
func MinF64(a, b float64) float64         { return min(a, b) }
func MaxF64(a, b float64) float64         { return max(a, b) }
func MinF32(a, b float32) float32         { return min(a, b) }
func MaxF32(a, b float32) float32         { return max(a, b) }
func ShiftFloatConst(x int) int           { return x << 1. }
`
	pkg, err := buildRegressionPkg(t, spec64, "example.com/reg", "go1.27", src, nil)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if countOp(pkg.Func("example.com/reg.PromotedPtrMethod"), goir.OpNilCheck) != 0 {
		t.Fatal("PromotedPtrMethod unexpectedly emitted OpNilCheck")
	}
	fnMV := pkg.Func("example.com/reg.IfaceMethodVal")
	if countOp(fnMV, goir.OpIfaceType) != 0 || countOp(fnMV, goir.OpNilCheck) == 0 {
		t.Fatalf("IfaceMethodVal expected direct OpNilCheck(iface) without OpIfaceType:\n%s", fnMV.String())
	}
	fnFV := pkg.Func("example.com/reg.CallFieldVals")
	if countOp(fnFV, goir.OpCallIndirect) != 2 || countOp(fnFV, goir.OpDeferPush) != 1 {
		t.Fatalf("CallFieldVals indirect/defer mismatch:\n%s", fnFV.String())
	}
	if !pkg.Func("(*example.com/reg.Scale).Mul[int]").IsDefined() || !pkg.Func("(*example.com/reg.Scale).Mul[int64]").IsDefined() {
		t.Fatal("missing instantiated generic method Mul[int]/Mul[int64]")
	}
	assertConstRet := func(sym string, want int64) {
		t.Helper()
		fn := pkg.Func(sym)
		if !fn.IsDefined() {
			t.Fatalf("missing instantiated func %s", sym)
		}
		found := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if v := b.Value(vi); v.Op() == goir.OpConstInt && v.AuxInt() == want {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%s did not constant-fold to %d:\n%s", sym, want, fn.String())
		}
	}
	assertConstRet("example.com/reg.sizeOf[float64]", 8)
	assertConstRet("example.com/reg.alignOf[float64]", 8)
	assertConstRet("example.com/reg.offsetOf[float64]", 8)
	assertConstRet("example.com/reg.sizeOf[float32]", 4)
	assertConstRet("example.com/reg.alignOf[float32]", 4)
	assertConstRet("example.com/reg.offsetOf[float32]", 4)
	var foundSliceBox, foundStringBox bool
	for i := range pkg.NumTypes() {
		ty := pkg.Type(goir.TypeID(i))
		if ty.Kind() == goir.TypeStruct && strings.HasPrefix(ty.Name(), "example.com/reg.box[") && ty.NumFields() == 2 {
			if ty.FieldType(0).Kind() == goir.TypeSlice {
				foundSliceBox = true
			} else if ty.FieldType(0).Kind() == goir.TypeString {
				foundStringBox = true
			}
		}
	}
	if !foundSliceBox || !foundStringBox {
		t.Fatalf("generic local struct box collided: slice=%v string=%v", foundSliceBox, foundStringBox)
	}
	// OpClosureEnv must precede any entry OpAlloc/OpHeapAlloc.
	fnClo := pkg.Func("example.com/reg.MakeClosure$func1")
	envIdx, allocIdx := -1, -1
	for vi := range fnClo.BlockAt(0).NumValues() {
		op := fnClo.BlockAt(0).Value(vi).Op()
		if op == goir.OpClosureEnv && envIdx < 0 {
			envIdx = vi
		}
		if (op == goir.OpAlloc || op == goir.OpHeapAlloc) && allocIdx < 0 {
			allocIdx = vi
		}
	}
	if envIdx < 0 || (allocIdx >= 0 && envIdx > allocIdx) {
		t.Fatalf("OpClosureEnv (idx %d) must precede entry alloc (idx %d)", envIdx, allocIdx)
	}
	if countOp(pkg.Func("example.com/reg.ExplicitF64"), goir.OpConvert) != 1 || countOp(pkg.Func("example.com/reg.ImplicitF64"), goir.OpConvert) != 0 {
		t.Fatal("explicit float64(a*b) OpConvert barrier mismatch")
	}
	for _, tc := range []struct {
		sym    string
		isMin  bool
		wantOp goir.Op
	}{
		{"example.com/reg.MinF64", true, goir.OpSub},
		{"example.com/reg.MaxF64", false, goir.OpAdd},
		{"example.com/reg.MinF32", true, goir.OpSub},
		{"example.com/reg.MaxF32", false, goir.OpAdd},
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

	// 2. Non-comma-ok OpTypeAssert (2-elem tuple), I2I UsesDynamicIfaceAssert, full BoxedImpls, and 64/32-bit mapIterBuf layout.
	const fixSrc = `package fixes
type Writer interface { Write([]byte) (int, error) }
type FullWriter interface { Writer; WriteString(string) (int, error) }
type Buf struct{}
func (*Buf) Write(p []byte) (int, error)       { return len(p), nil }
func (*Buf) WriteString(s string) (int, error) { return len(s), nil }
func AssertDirect(a any) int                   { return a.(int) }
func ConvertI2I(fw FullWriter) Writer          { return fw }
func BoxBuf(b *Buf) Writer                     { return b }
func RangeMap(m map[int]int) int {
	sum := 0
	for k, v := range m { sum += k + v }
	return sum
}
`
	for _, tc := range []struct {
		goarch       string
		wantIterSz   int64
		wantStartOff int64
	}{{"amd64", 104, 96}, {"386", 72, 64}} {
		spec, err := target.Resolve("linux", tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		fpkg, err := buildRegressionPkg(t, spec, "example.com/fixes", "go1.24", fixSrc, nil)
		if err != nil {
			t.Fatalf("BuildPackage(%s): %v", tc.goarch, err)
		}
		fnA := fpkg.Func("example.com/fixes.AssertDirect")
		foundTA := false
		for bi := range fnA.NumBlocks() {
			for vi := range fnA.BlockAt(bi).NumValues() {
				if v := fnA.BlockAt(bi).Value(vi); v.Op() == goir.OpTypeAssert {
					foundTA = true
					if v.Type().NumTupleElems() != 2 {
						t.Fatalf("%s non-comma-ok OpTypeAssert tuple elems = %d, want 2", tc.goarch, v.Type().NumTupleElems())
					}
				}
			}
		}
		if !foundTA {
			t.Fatalf("%s missing OpTypeAssert", tc.goarch)
		}
		sum := fpkg.Summary()
		if cs, ok := sum.Func("example.com/fixes.ConvertI2I"); !ok || !cs.UsesDynamicIfaceAssert {
			t.Fatalf("%s ConvertI2I missing UsesDynamicIfaceAssert", tc.goarch)
		}
		var sawWrite, sawWriteStr bool
		for _, bi := range sum.BoxedImpls {
			if bi.ConcreteMethod == "(*example.com/fixes.Buf).Write" {
				sawWrite = true
			}
			if bi.ConcreteMethod == "(*example.com/fixes.Buf).WriteString" {
				sawWriteStr = true
			}
		}
		if !sawWrite || !sawWriteStr {
			t.Fatalf("%s BoxedImpls missing full method set for *Buf", tc.goarch)
		}
		fnR := fpkg.Func("example.com/fixes.RangeMap")
		foundIter := false
		for bi := range fnR.NumBlocks() {
			for vi := range fnR.BlockAt(bi).NumValues() {
				if v := fnR.BlockAt(bi).Value(vi); v.Op() == goir.OpMapIterInit {
					foundIter = true
					bufT := v.Arg(1).Type().Elem()
					if bufT.Size() != tc.wantIterSz || bufT.Field(bufT.NumFields()-1).Offset != tc.wantStartOff {
						t.Fatalf("%s mapIterBuf size=%d startedOff=%d, want %d/%d",
							tc.goarch, bufT.Size(), bufT.Field(bufT.NumFields()-1).Offset, tc.wantIterSz, tc.wantStartOff)
					}
				}
			}
		}
		if !foundIter {
			t.Fatalf("%s missing OpMapIterInit", tc.goarch)
		}
	}

	// 3. Range-over-func defer lowering, go1.21 vs go1.24 loopvar gating, packed select alloc,
	//    and summary IsDecl / rtPublishLeafFrame. (//go:embed coverage lives in build_embed_test.go.)
	rdeferPkg, err := buildRegressionPkg(t, spec64, "example.com/rdefer", "go1.24",
		"package rdefer\nfunc c(int){}\nfunc Bad(seq func(func(int) bool)) { for v := range seq { defer c(v) } }\n", nil)
	if err != nil {
		t.Fatalf("defer inside range-over-func should succeed via $deferChain, got %v", err)
	}
	if !rdeferPkg.Func("example.com/rdefer.$deferChain").Valid() {
		t.Fatalf("expected $deferChain helper for defer inside range-over-func")
	}
	verifyLowerClean(t, rdeferPkg, nil)
	loopSrc := "package lv\nfunc ForClosure(n int) []func() int { var fns []func() int; for i := 0; i < n; i++ { fns = append(fns, func() int { return i }) }; return fns }\n"
	pkg21, err := buildRegressionPkg(t, spec64, "example.com/lv21", "go1.21", loopSrc, nil)
	if err != nil || hasOpInLoop(pkg21.Func("example.com/lv21.ForClosure"), goir.OpHeapAlloc) {
		t.Fatalf("go1.21 loopvar must not allocate per iteration (err=%v)", err)
	}
	pkg24, err := buildRegressionPkg(t, spec64, "example.com/lv24", "go1.24", loopSrc, nil)
	if err != nil || !hasOpInLoop(pkg24.Func("example.com/lv24.ForClosure"), goir.OpHeapAlloc) {
		t.Fatalf("go1.24 loopvar must allocate per iteration (err=%v)", err)
	}

	selSrc := "package sp\nfunc Loop(n int, a, b <-chan int, c chan<- int) int { s := 0; for i := 0; i < n; i++ { select { case v := <-a: s += v; case v, ok := <-b: if ok { s += v }; case c <- i: s++ } }; return s }\n"
	selPkg := buildFromSource(t, "example.com/sp", selSrc, nil, directive.ScopeUser, nil, nil)
	optSel, err := opt.Run(selPkg, ipa.NewFactsFromSummaries([]*goir.RawSummary{selPkg.Summary()}, [32]byte{9}), opt.Options{})
	if err != nil || countOp(optSel.Func("example.com/sp.Loop"), goir.OpHeapAlloc) != 1 {
		t.Fatalf("3-case select in loop must pack into 1 OpHeapAlloc (err=%v)", err)
	}

	declPkg := buildFromSource(t, "sync", "package sync\nfunc wait(uintptr)\nfunc Wait(x uintptr){ wait(x) }\n", nil, directive.ScopeUser, nil, nil)
	if fs, ok := declPkg.Summary().Func("sync.wait"); !ok || !fs.IsDecl {
		t.Fatalf("expected bodyless sync.wait IsDecl=true, got %+v", fs)
	}
	rtPkg := buildFromSource(t, "runtime", "package runtime\n//go:nosplit\nfunc rtPublishLeafFrame(f, pc uintptr){ _,_=f,pc }\n//go:nosplit\nfunc rtPollWait(l uintptr){ rtPublishLeafFrame(l, 0) }\n", nil, directive.ScopeRuntime, nil, nil)
	if fs, ok := rtPkg.Summary().Func("runtime.rtPollWait"); !ok || !fs.LocalSuspend {
		t.Fatalf("expected caller of rtPublishLeafFrame LocalSuspend=true, got %+v", fs)
	}
}
