package goir_test

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"math"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRPkgFromSrc(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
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
		GoVersion: "go1.25",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	if err := gpkg.Verify(); err != nil {
		t.Fatalf("gpkg.Verify: %v", err)
	}
	return gpkg
}

func findGoIRGlobal(pkg *goir.Package, sym string) (goir.Global, bool) {
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if g.Sym == sym {
			return g, true
		}
	}
	return goir.Global{}, false
}

func TestBuildStaticCompositeGlobals(t *testing.T) {
	const src = `package staticcomp

type Range16 struct {
	Lo, Hi, Stride uint16
}

type RangeTable struct {
	R16         []Range16
	R32         []uint32
	Raw         []byte
	NilRaw      []byte
	LatinOffset int
	Label       string
}

var anchor int64 = 42

var Table = &RangeTable{
	R16:         []Range16{{0x41, 0x5a, 1}, {0x61, 0x7a, 1}},
	R32:         []uint32{},
	Raw:         []byte("nested-bytes"),
	NilRaw:      []byte(nil),
	LatinOffset: 2,
	Label:       "ascii",
}

var Tables = []*RangeTable{
	{R16: []Range16{{1, 2, 1}}, Label: "elided"},
	nil,
}

var EmptyBytes = []byte("")
var HelloBytes = []byte("hello")
var AnchorPtr = &anchor
var NilSlice []Range16 = nil
var NilBytes = []byte(nil)
var ZeroU64s = []uint64{0, 0, 0}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/staticcomp", src)

	if initFn := pkg.Func("example.com/staticcomp.init"); initFn.Valid() && initFn.IsDefined() {
		for bi := range initFn.NumBlocks() {
			b := initFn.BlockAt(bi)
			for vi := range b.NumValues() {
				op := initFn.Value(b.ValueID(vi)).Op()
				if op == goir.OpHeapAlloc || op == goir.OpSliceMake {
					t.Fatalf("expected static composite globals to avoid %s in init:\n%s", op, initFn.String())
				}
			}
		}
	}

	tableG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.Table")
	if !ok || tableG.RelocsLen() != 1 || tableG.Reloc(0).Offset != 0 {
		t.Fatalf("Table relocs = %+v, want 1 reloc at offset 0", tableG.RelocsCopy())
	}
	backingSym := tableG.Reloc(0).Sym
	backingG, ok := findGoIRGlobal(pkg, backingSym)
	if !ok || backingG.Const || !backingG.Internal {
		t.Fatalf("backing global %q must be writable and Internal, got %+v", backingSym, backingG)
	}
	// Backing RangeTable has 4 pointer relocs: R16, R32 ($zerobase), Raw, Label.
	if backingG.RelocsLen() != 4 {
		t.Fatalf("backing RangeTable relocs = %+v, want 4", backingG.RelocsCopy())
	}

	// Shared $zerobase sentinel must exist once and be Const + Internal.
	zbSym := "example.com/staticcomp.$zerobase"
	zbG, ok := findGoIRGlobal(pkg, zbSym)
	if !ok || !zbG.Const || !zbG.Internal {
		t.Fatalf("$zerobase must be Const=true and Internal=true, got ok=%v %+v", ok, zbG)
	}
	emptyBG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.EmptyBytes")
	if !ok || emptyBG.RelocsLen() != 1 || emptyBG.Reloc(0).Sym != zbSym {
		t.Fatalf("EmptyBytes expected reloc to %s, got %+v", zbSym, emptyBG.RelocsCopy())
	}

	// Tables ([]*RangeTable) has mutable ElemCount=2 backing global (no synthetic [2]*RangeTable type).
	tablesG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.Tables")
	if !ok || tablesG.RelocsLen() != 1 {
		t.Fatalf("Tables expected 1 slice-data reloc, got %+v", tablesG.RelocsCopy())
	}
	tablesArr, ok := findGoIRGlobal(pkg, tablesG.Reloc(0).Sym)
	if !ok || tablesArr.ElemCount != 2 || tablesArr.Const || !tablesArr.Internal {
		t.Fatalf("Tables backing array = %+v, want ElemCount=2 Const=false Internal=true", tablesArr)
	}
	if tablesArr.RelocsLen() != 1 || tablesArr.Reloc(0).Offset != 0 {
		t.Fatalf("Tables backing array relocs = %+v, want 1 reloc at offset 0", tablesArr.RelocsCopy())
	}

	apG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.AnchorPtr")
	if !ok || apG.RelocsLen() != 1 || apG.Reloc(0).Sym != "example.com/staticcomp.anchor" {
		t.Fatalf("AnchorPtr relocs = %+v, want anchor", apG.RelocsCopy())
	}
	nilG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.NilSlice")
	if !ok || nilG.DataLen() != 0 || nilG.RelocsLen() != 0 {
		t.Fatalf("NilSlice expected zero data and 0 relocs, got dataLen=%d relocs=%+v", nilG.DataLen(), nilG.RelocsCopy())
	}
	nilBytesG, ok := findGoIRGlobal(pkg, "example.com/staticcomp.NilBytes")
	if !ok || nilBytesG.DataLen() != 0 || nilBytesG.RelocsLen() != 0 {
		t.Fatalf("NilBytes expected zero data and 0 relocs, got dataLen=%d relocs=%+v", nilBytesG.DataLen(), nilBytesG.RelocsCopy())
	}
	zeroU64G, ok := findGoIRGlobal(pkg, "example.com/staticcomp.ZeroU64s")
	if !ok || zeroU64G.DataLen() != 24 || zeroU64G.RelocsLen() != 0 {
		t.Fatalf("ZeroU64s expected 24 backing bytes and 0 relocs, got dataLen=%d relocs=%+v", zeroU64G.DataLen(), zeroU64G.RelocsCopy())
	}
}

func TestBuildStaticCompositeRollbackOnDynamicField(t *testing.T) {
	const src = `package rollback

type Item struct {
	Data []uint16
	Dyn  int
}

func compute() int { return 7 }

var Partial = &Item{
	Data: []uint16{1, 2, 3},
	Dyn:  compute(),
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/rollback", src)
	var syms []string
	for i := range pkg.NumGlobals() {
		syms = append(syms, pkg.Global(i).Sym)
	}
	if len(syms) != 1 || syms[0] != "example.com/rollback.Partial" {
		t.Fatalf("transactional rollback leaked aux globals: got %v, want only [example.com/rollback.Partial]", syms)
	}
	partG := pkg.Global(0)
	if partG.RelocsLen() != 0 || partG.DataLen() != 0 {
		t.Fatalf("Partial must remain zero-init for runtime init, got %+v", partG)
	}
}

func TestVerifyGlobalElemCountAndRelocBoundsAndManyParams(t *testing.T) {
	// 1. Negative ElemCount rejected.
	pkgNeg := goir.NewPackage("example.com/neg", 8, 8)
	i64 := pkgNeg.AddBasicType(goir.TypeInt64)
	pkgNeg.AddGlobal(goir.Global{Sym: "example.com/neg.X", TypeID: i64, ElemCount: -1})
	if err := pkgNeg.Verify(); err == nil {
		t.Fatal("expected Verify to reject negative ElemCount")
	}

	// 2. Reloc with empty data rejected.
	pkgEmpty := goir.NewPackage("example.com/empty", 8, 8)
	i64 = pkgEmpty.AddBasicType(goir.TypeInt64)
	gEmpty := goir.Global{Sym: "example.com/empty.X", TypeID: i64}
	gEmpty.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "example.com/empty.T"}})
	pkgEmpty.AddGlobal(gEmpty)
	if err := pkgEmpty.Verify(); err == nil {
		t.Fatal("expected Verify to reject GlobalReloc with empty data")
	}

	// 3. Reloc with empty target sym rejected.
	pkgNoSym := goir.NewPackage("example.com/nosym", 8, 8)
	i64 = pkgNoSym.AddBasicType(goir.TypeInt64)
	gNoSym := goir.Global{Sym: "example.com/nosym.X", TypeID: i64}
	gNoSym.SetData(make([]byte, 8))
	gNoSym.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: ""}})
	pkgNoSym.AddGlobal(gNoSym)
	if err := pkgNoSym.Verify(); err == nil {
		t.Fatal("expected Verify to reject GlobalReloc with empty sym")
	}

	// 4. Out-of-bounds reloc offset rejected (including MaxInt64 overflow & data < ptrSz).
	pkgBad := goir.NewPackage("example.com/badreloc", 8, 8)
	i64 = pkgBad.AddBasicType(goir.TypeInt64)
	gBad := goir.Global{Sym: "example.com/badreloc.Bad", TypeID: i64}
	gBad.SetData(make([]byte, 8))
	gBad.SetRelocs([]goir.GlobalReloc{{Offset: 4, Sym: "example.com/badreloc.Target"}})
	pkgBad.AddGlobal(gBad)
	if err := pkgBad.Verify(); err == nil {
		t.Fatal("expected Verify to reject out-of-bounds GlobalReloc")
	}

	pkgOverflow := goir.NewPackage("example.com/overflowreloc", 8, 8)
	i64 = pkgOverflow.AddBasicType(goir.TypeInt64)
	gOver := goir.Global{Sym: "example.com/overflowreloc.Over", TypeID: i64}
	gOver.SetData(make([]byte, 8))
	gOver.SetRelocs([]goir.GlobalReloc{{Offset: math.MaxInt64, Sym: "example.com/overflowreloc.Target"}})
	pkgOverflow.AddGlobal(gOver)
	if err := pkgOverflow.Verify(); err == nil {
		t.Fatal("expected Verify to reject math.MaxInt64 GlobalReloc offset without overflow")
	}

	pkgShort := goir.NewPackage("example.com/shortreloc", 8, 8)
	i32 := pkgShort.AddBasicType(goir.TypeInt32)
	gShort := goir.Global{Sym: "example.com/shortreloc.Short", TypeID: i32}
	gShort.SetData(make([]byte, 4))
	gShort.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "example.com/shortreloc.Target"}})
	pkgShort.AddGlobal(gShort)
	if err := pkgShort.Verify(); err == nil {
		t.Fatal("expected Verify to reject GlobalReloc when data len < addrSize")
	}

	// 5. Function with >= 65 params exercises seenParamIdx fallback in checkFuncWithCache.
	var sb strings.Builder
	sb.WriteString("package many\nfunc F(")
	for i := range 66 {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("p")
		sb.WriteString(string(rune('a' + (i / 26))))
		sb.WriteString(string(rune('a' + (i % 26))))
		sb.WriteString(" int")
	}
	sb.WriteString(") int { return paa + pcn }\n")
	_ = buildGoIRPkgFromSrc(t, "example.com/many", sb.String())
}

func TestStaticLitTablesAliasesAndSoundness(t *testing.T) {
	const src = `package littables

type Table struct {
	ID   int
	Name string
}

var _A = &Table{ID: 1, Name: "A"}
var _B = &Table{ID: 2, Name: "B"}
var A = _A
var B = _B

var Ver = "1.0"
var VerCopy = Ver

var Categories = map[string]*Table{
	"a": A,
	"b": B,
	"c": A,
	"d": B,
	"e": A,
	"f": B,
}

var MoreCategories = map[string]*Table{
	"g": A,
	"h": B,
	"i": A,
	"j": B,
	"k": A,
	"l": B,
}

var Keywords = map[string]struct{}{
	"if":     {},
	"else":   {},
	"for":    {},
	"range":  {},
	"switch": {},
	"select": {},
}

func sideEffect() int { _A = nil; return 1 }

var Trigger = sideEffect()
var AfterSideEffect = _A

func MakeSlice() []string {
	return []string{"one", "two", "three", "four", "five"}
}

func TwoIntArrays() ([4]int, [4]int) {
	return [4]int{1, 2, 3, 4}, [4]int{5, 6, 7, 8}
}

func FreshPtrSlice() []*Table {
	return []*Table{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
}

func ZeroElideStruct(z float64) struct{ A, B, C float64 } {
	return struct{ A, B, C float64 }{A: 0.0, B: -z, C: 0.0}
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/littables", src)

	// 1. A and B must fold statically to the same backing global as _A and _B.
	gA, ok := findGoIRGlobal(pkg, "example.com/littables.A")
	g_A, ok2 := findGoIRGlobal(pkg, "example.com/littables._A")
	if !ok || !ok2 || gA.RelocsLen() != 1 || g_A.RelocsLen() != 1 || gA.Reloc(0).Sym != g_A.Reloc(0).Sym {
		t.Fatalf("expected A to alias _A static backing global, got A=%+v _A=%+v", gA.RelocsCopy(), g_A.RelocsCopy())
	}

	// 2. VerCopy must NOT fold statically (preserves -ldflags -X on Ver).
	gVerCopy, ok := findGoIRGlobal(pkg, "example.com/littables.VerCopy")
	if !ok || gVerCopy.DataLen() != 0 || gVerCopy.RelocsLen() != 0 {
		t.Fatalf("VerCopy must remain runtime-initialized to preserve -X on Ver, got data=%d relocs=%+v", gVerCopy.DataLen(), gVerCopy.RelocsCopy())
	}

	// 3. AfterSideEffect must NOT fold statically because sideEffect() precedes it.
	gAfter, ok := findGoIRGlobal(pkg, "example.com/littables.AfterSideEffect")
	if !ok || gAfter.RelocsLen() != 0 {
		t.Fatalf("AfterSideEffect must remain runtime-initialized after impure init, got relocs=%+v", gAfter.RelocsCopy())
	}

	// 4. Both map[string]*Table literals must share ONE $mapinit helper and init helpers must have 0 OpMapAssign.
	initFn := pkg.Func("example.com/littables.init")
	if !initFn.Valid() {
		t.Fatal("missing pkg.init")
	}
	mapInitCalls := 0
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if fn.Sym() != "example.com/littables.init" && !strings.HasPrefix(fn.Sym(), "example.com/littables.init$v") {
			continue
		}
		for bi := range fn.NumBlocks() {
			for vi := range fn.BlockAt(bi).NumValues() {
				v := fn.BlockAt(bi).Value(vi)
				if v.Op() == goir.OpMapAssign {
					t.Fatalf("expected static map literals to avoid inline OpMapAssign in %s:\n%s", fn.Sym(), fn.String())
				}
				if v.Op() == goir.OpCall && strings.Contains(v.SymName(), ".$mapinit.") {
					mapInitCalls++
				}
			}
		}
	}
	if mapInitCalls != 3 {
		t.Fatalf("expected 3 calls to $mapinit helpers across pkg.init helpers, got %d:\n%s", mapInitCalls, initFn.String())
	}
	helperCount := 0
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if strings.Contains(fn.Sym(), ".$mapinit.") {
			helperCount++
		}
	}
	if helperCount != 2 {
		t.Fatalf("expected 2 deduplicated $mapinit helpers (map[string]*Table and map[string]struct{}), got %d", helperCount)
	}
	// Zero-sized value map must emit $mapk but only 2 $mapv globals (for Categories & MoreCategories).
	mapKCount, mapVCount := 0, 0
	for gi := range pkg.NumGlobals() {
		sym := pkg.Global(gi).Sym
		if strings.Contains(sym, ".$mapk.") {
			mapKCount++
		}
		if strings.Contains(sym, ".$mapv.") {
			mapVCount++
		}
	}
	if mapKCount != 3 || mapVCount != 2 {
		t.Fatalf("expected 3 $mapk and 2 $mapv globals, got mapk=%d mapv=%d", mapKCount, mapVCount)
	}

	// 5. MakeSlice must lower via OpMemCopy from a Const $lit global (zero per-element OpStore).
	fnSlice := pkg.Func("example.com/littables.MakeSlice")
	sawMemCopy := false
	for bi := range fnSlice.NumBlocks() {
		b := fnSlice.BlockAt(bi)
		for vi := range b.NumValues() {
			op := b.Value(vi).Op()
			if op == goir.OpMemCopy {
				sawMemCopy = true
			}
			if op == goir.OpStore {
				t.Fatalf("MakeSlice should use OpMemCopy instead of per-element OpStore:\n%s", fnSlice.String())
			}
		}
	}
	if !sawMemCopy {
		t.Fatalf("MakeSlice expected OpMemCopy:\n%s", fnSlice.String())
	}

	// 6. FreshPtrSlice must allocate 4 fresh heap objects (never share static &Table).
	fnFresh := pkg.Func("example.com/littables.FreshPtrSlice")
	heapAllocs := 0
	for bi := range fnFresh.NumBlocks() {
		b := fnFresh.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpHeapAlloc {
				heapAllocs++
			}
		}
	}
	if heapAllocs != 4 {
		t.Fatalf("FreshPtrSlice must perform 4 OpHeapAlloc calls, got %d:\n%s", heapAllocs, fnFresh.String())
	}

	// 7. ZeroElideStruct must elide +0.0 field stores while preserving dynamic -z store.
	fnZeroElide := pkg.Func("example.com/littables.ZeroElideStruct")
	stores := 0
	for bi := range fnZeroElide.NumBlocks() {
		b := fnZeroElide.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpStore {
				stores++
			}
		}
	}
	if stores != 1 {
		t.Fatalf("ZeroElideStruct should emit exactly 1 OpStore (eliding 0.0 fields), got %d:\n%s", stores, fnZeroElide.String())
	}

	// 8. TwoIntArrays must emit unique $lit symbols (no duplicate sequence numbers).
	litSyms := make(map[string]bool)
	for gi := range pkg.NumGlobals() {
		sym := pkg.Global(gi).Sym
		if litSyms[sym] {
			t.Fatalf("duplicate global symbol %q", sym)
		}
		litSyms[sym] = true
	}

	// 9. Functions referencing Internal $lit globals must not be cross-package InlineCandidate.
	for _, fs := range pkg.Summary().Funcs {
		if fs.Sym == "example.com/littables.MakeSlice" && fs.InlineCandidate {
			t.Fatal("MakeSlice references an Internal $lit global and must not be marked cross-package InlineCandidate")
		}
	}
}

func TestStaticLitSoundnessAndDensityRegressions(t *testing.T) {
	const src = `package litregress

var hits int

func bump() int {
	hits++
	return 9
}

type WithBlank struct {
	_ int
	A int
	B int
	C int
}

type Sparse struct {
	A, B, C, D int
	Pad        [512 << 10]byte
}

var zeroGlobal struct{}

func BlankSideEffectStruct() WithBlank {
	return WithBlank{bump(), 1, 2, 3}
}

func BlankSideEffectSlice() []WithBlank {
	return []WithBlank{
		{bump(), 1, 2, 3},
		{0, 4, 5, 6},
		{0, 7, 8, 9},
		{0, 10, 11, 12},
	}
}

func BlankSideEffectMap() map[string]WithBlank {
	return map[string]WithBlank{
		"a": {bump(), 1, 2, 3},
		"b": {0, 4, 5, 6},
		"c": {0, 7, 8, 9},
		"d": {0, 10, 11, 12},
		"e": {0, 13, 14, 15},
		"f": {0, 16, 17, 18},
	}
}

func BlankPureStruct() WithBlank {
	return WithBlank{42, 1, 2, 3}
}

func PanicSliceToArrayPtr() []*[1]int {
	return []*[1]int{(*[1]int)([]int(nil)), nil, nil, nil}
}

func ZeroSizedGlobalPtrSlice() []*struct{} {
	return []*struct{}{&zeroGlobal, &zeroGlobal, &zeroGlobal, &zeroGlobal}
}

func SparseStruct() Sparse {
	return Sparse{A: 1, B: 2, C: 3, D: 4}
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/litregress", src)

	hasOp := func(fnName string, op goir.Op) bool {
		fn := pkg.Func("example.com/litregress." + fnName)
		if !fn.Valid() {
			t.Fatalf("missing func %s", fnName)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == op {
					return true
				}
			}
		}
		return false
	}
	callsSym := func(fnName, substr string) bool {
		fn := pkg.Func("example.com/litregress." + fnName)
		if !fn.Valid() {
			t.Fatalf("missing func %s", fnName)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpCall && strings.Contains(v.SymName(), substr) {
					return true
				}
			}
		}
		return false
	}

	hasLitGlobalAddr := func(fnName string) bool {
		fn := pkg.Func("example.com/litregress." + fnName)
		if !fn.Valid() {
			t.Fatalf("missing func %s", fnName)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpGlobalAddr && strings.Contains(v.SymName(), ".$lit.") {
					return true
				}
			}
		}
		return false
	}

	// P1 #1: Blank '_' fields with side effects must not fold to static templates.
	for _, fnName := range []string{"BlankSideEffectStruct", "BlankSideEffectSlice", "BlankSideEffectMap"} {
		if !callsSym(fnName, ".bump") {
			t.Fatalf("%s must still call bump() for blank '_' field", fnName)
		}
		if hasOp(fnName, goir.OpMemCopy) {
			t.Fatalf("%s must not fold side-effecting blank field into OpMemCopy", fnName)
		}
	}
	if hasLitGlobalAddr("BlankSideEffectStruct") {
		t.Fatal("BlankSideEffectStruct must not fold side-effecting blank field into static $lit template")
	}
	if callsSym("BlankSideEffectMap", ".$mapinit.") {
		t.Fatal("BlankSideEffectMap must not lower via static $mapinit helper")
	}
	if !hasLitGlobalAddr("BlankPureStruct") {
		t.Fatal("BlankPureStruct with pure blank expression should still fold to static $lit template")
	}

	// P1 #2: Panicking slice-to-array-pointer conversion must not fold statically.
	if hasLitGlobalAddr("PanicSliceToArrayPtr") || hasOp("PanicSliceToArrayPtr", goir.OpMemCopy) {
		t.Fatal("PanicSliceToArrayPtr must not fold panicking conversion into static $lit template")
	}
	if !hasOp("PanicSliceToArrayPtr", goir.OpConvert) {
		t.Fatalf("PanicSliceToArrayPtr must retain OpConvert panic check:\n%s",
			pkg.Func("example.com/litregress.PanicSliceToArrayPtr").String())
	}

	// P1 #3: Zero-sized global addresses must not emit static template relocations.
	if hasLitGlobalAddr("ZeroSizedGlobalPtrSlice") || hasOp("ZeroSizedGlobalPtrSlice", goir.OpMemCopy) {
		t.Fatal("ZeroSizedGlobalPtrSlice must not fold &zeroGlobal into static template")
	}
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		for ri := range g.RelocsLen() {
			if g.Reloc(ri).Sym == "example.com/litregress.zeroGlobal" {
				t.Fatalf("global %s must not relocate directly to zero-sized global zeroGlobal", g.Sym)
			}
		}
	}

	// Sparse struct (32 initialized bytes out of 512 KiB) must not emit huge template.
	if hasLitGlobalAddr("SparseStruct") || hasOp("SparseStruct", goir.OpMemCopy) {
		t.Fatal("SparseStruct must not emit static template for sparse 512 KiB struct")
	}
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		if g.DataLen() > 64<<10 {
			t.Fatalf("unexpected oversized static template global %s (%d bytes)", g.Sym, g.DataLen())
		}
	}
}

func TestStaticLitCallbackAndNarrowAddrCastRegressions(t *testing.T) {
	const src = `package litcb

import "unsafe"

//llgo:cdecl
type CCb func(int) int

func goCb(x int) int { return x + 1 }

var anchor int

func MakeCallbacks() []CCb {
	return []CCb{goCb, goCb, goCb, goCb}
}

func NarrowAddrCast() [4]uintptr {
	return [4]uintptr{uintptr(uint8(uintptr(unsafe.Pointer(&anchor)))), 0, 0, 0}
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/litcb", src)

	if !pkg.Summary().HasCCallback {
		t.Fatal("MakeCallbacks must mark HasCCallback=true instead of folding Go func directly into native callback slice")
	}
	fnCB := pkg.Func("example.com/litcb.MakeCallbacks")
	sawConvert := false
	for bi := range fnCB.NumBlocks() {
		b := fnCB.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMemCopy {
				t.Fatalf("MakeCallbacks must not fold Go-to-native callbacks into static OpMemCopy:\n%s", fnCB.String())
			}
			if v.Op() == goir.OpConvert {
				sawConvert = true
			}
		}
	}
	if !sawConvert {
		t.Fatalf("MakeCallbacks must emit OpConvert for Go-to-native callback trampoline:\n%s", fnCB.String())
	}

	// Also verify //llgo:stdcall on Windows declines static folding and marks HasCCallback.
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	const winSrc = `package wincb

//llgo:stdcall
type WinCb func(int) int

func goCb(x int) int { return x + 1 }

func MakeWinCallbacks() []WinCb {
	return []WinCb{goCb, goCb, goCb, goCb}
}
`
	winPkg := buildFromSource(t, "example.com/wincb", winSrc, winSpec, directive.ScopeUser, nil, nil)
	if !winPkg.Summary().HasCCallback {
		t.Fatal("MakeWinCallbacks must mark HasCCallback=true for //llgo:stdcall callback slice")
	}
	fnWinCB := winPkg.Func("example.com/wincb.MakeWinCallbacks")
	for bi := range fnWinCB.NumBlocks() {
		b := fnWinCB.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpMemCopy {
				t.Fatalf("MakeWinCallbacks must not fold //llgo:stdcall Go callbacks into static OpMemCopy:\n%s", fnWinCB.String())
			}
		}
	}

	fnNarrow := pkg.Func("example.com/litcb.NarrowAddrCast")
	for bi := range fnNarrow.NumBlocks() {
		b := fnNarrow.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpGlobalAddr && strings.Contains(v.SymName(), ".$lit.") {
				t.Fatalf("NarrowAddrCast must not fold narrowing uint8 address cast into static $lit template:\n%s", fnNarrow.String())
			}
		}
	}
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		for ri := range g.RelocsLen() {
			if g.Reloc(ri).Sym == "example.com/litcb.anchor" {
				t.Fatalf("global %s must not relocate full address of anchor through narrowing uint8 cast", g.Sym)
			}
		}
	}
}
