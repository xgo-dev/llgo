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
