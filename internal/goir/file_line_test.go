package goir_test

import (
	"encoding/binary"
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

func buildFileLinePkg(
	t *testing.T,
	spec *target.Spec,
	pkgPath string,
	imp gotypes.Importer,
	trimPath string,
	sources map[string]string,
) (*types.Package, *goir.Package) {
	t.Helper()
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(sources))
	dirs := make([]*directive.FileDirectives, 0, len(sources))
	for name, src := range sources {
		af, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		astFiles = append(astFiles, af)
		dirs = append(dirs, directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeUser))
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
		Target:   spec,
		Scope:    directive.ScopeUser,
		Importer: imp,
	}).Check(fset, pkgPath, astFiles, dirs, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v (diags: %v)", pkgPath, err, tpkg.Diagnostics())
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         dirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		TrimPath:     trimPath,
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(%s): %v", pkgPath, err)
	}
	return tpkg, gpkg
}

func collectFuncConsts(f goir.Func) (ints []int64, strs []string, hasGlobalAddr bool) {
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case goir.OpConstInt:
				ints = append(ints, v.AuxInt())
			case goir.OpConstString:
				strs = append(strs, v.SymName())
			case goir.OpGlobalAddr:
				hasGlobalAddr = true
			}
		}
	}
	return ints, strs, hasGlobalAddr
}

func TestGoIR_FileLineBuiltinsCrossPackageLineDirectiveAndTrimPath(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	cSrc := `package c

type Char int8
type Int int32

//go:linkname SRC_FILE llgo.file
var SRC_FILE *Char

//go:linkname SRC_LINE llgo.line
var SRC_LINE Int

func SamePkg() (*Char, Int) {
	return SRC_FILE, SRC_LINE
}
`
	cTPkg, cGPkg := buildFileLinePkg(t, spec, "example.com/c", nil, "", map[string]string{
		"/tmp/work/c/c.go": cSrc,
	})

	// Declaring package MUST emit zero globals for SRC_FILE / SRC_LINE.
	if cGPkg.NumGlobals() != 0 {
		t.Fatalf("expected 0 globals in declaring pkg c, got %d", cGPkg.NumGlobals())
	}
	cInts, cStrs, cHasGlobal := collectFuncConsts(cGPkg.Func("example.com/c.SamePkg"))
	if cHasGlobal {
		t.Fatal("SamePkg must not emit OpGlobalAddr for SRC_FILE/SRC_LINE")
	}
	if len(cInts) != 1 || cInts[0] != 13 {
		t.Fatalf("SamePkg line consts = %v, want [13]", cInts)
	}
	if len(cStrs) != 1 || cStrs[0] != "/tmp/work/c/c.go\x00" {
		t.Fatalf("SamePkg file consts = %q, want [/tmp/work/c/c.go\\x00]", cStrs)
	}

	absOther := "/abs/other.xgo"
	if runtime.GOOS == "windows" {
		absOther = "C:/abs/other.xgo"
	}
	// Main package importing example.com/c via L1 ExportData.
	// Line numbers are explicit and checked below:
	mainSrc := "package main\n" + // line 1
		"\n" + // line 2
		"import \"example.com/c\"\n" + // line 3
		"\n" + // line 4
		"var StaticFile = c.SRC_FILE\n" + // line 5
		"var StaticLine = c.SRC_LINE\n" + // line 6
		"var StaticFile2 = c.SRC_FILE\n" + // line 7
		"var DynLine = int64(c.SRC_LINE) + dynZero()\n" + // line 8
		"\n" + // line 9
		"func dynZero() int64 { return 0 }\n" + // line 10
		"\n" + // line 11
		"func TwoLines() (c.Int, c.Int, *c.Char, *c.Char) {\n" + // line 12
		"\ta, b := c.SRC_LINE, c.SRC_LINE\n" + // line 13
		"\tf1, f2 := c.SRC_FILE, c.SRC_FILE\n" + // line 14
		"\treturn a, b, f1, f2\n" + // line 15
		"}\n" + // line 16
		"\n" + // line 17
		"func Closure() func() (*c.Char, c.Int) {\n" + // line 18
		"\treturn func() (*c.Char, c.Int) {\n" + // line 19
		"\t\treturn c.SRC_FILE, c.SRC_LINE\n" + // line 20
		"\t}\n" + // line 21
		"}\n" + // line 22
		"\n" + // line 23
		"func Generic[T any](v T) (*c.Char, c.Int) {\n" + // line 24
		"\t_ = v\n" + // line 25
		"\treturn c.SRC_FILE, c.SRC_LINE\n" + // line 26
		"}\n" + // line 27
		"\n" + // line 28
		"func UseGeneric() {\n" + // line 29
		"\t_, _ = Generic[int](1)\n" + // line 30
		"\t_, _ = Generic[string](\"a\")\n" + // line 31
		"}\n" + // line 32
		"\n" + // line 33
		"//line virtual.xgo:100\n" + // overrides next line to 100 (relative to /tmp/work/app)
		"func Overridden() (*c.Char, c.Int) {\n" + // line 100
		"\treturn c.SRC_FILE, c.SRC_LINE\n" + // line 101
		"}\n" + // line 102
		"//line " + absOther + ":200\n" + // absolute path outside trim prefix
		"func OverriddenAbs() (*c.Char, c.Int) {\n" + // line 200
		"\treturn c.SRC_FILE, c.SRC_LINE\n" + // line 201
		"}\n"

	imp := types.ImporterFromExportData(map[string][]byte{"example.com/c": cTPkg.ExportData()}, nil)
	_, mPkg := buildFileLinePkg(t, spec, "main", imp, "/tmp/work/app=>example.com/app", map[string]string{
		"/tmp/work/app/main.go": mainSrc,
	})

	// 1. Static initializers folded cleanly with deduplicated backing cstr global.
	var staticLineVal int32
	var fileReloc1, fileReloc2 string
	var backingCount int
	var backingData string
	for i := range mPkg.NumGlobals() {
		g := mPkg.Global(i)
		switch g.Sym {
		case "main.StaticLine":
			if g.DataLen() != 4 {
				t.Fatalf("StaticLine data len = %d, want 4", g.DataLen())
			}
			staticLineVal = int32(binary.LittleEndian.Uint32(g.DataCopy()))
		case "main.StaticFile":
			if g.RelocsLen() != 1 {
				t.Fatalf("StaticFile relocs = %d, want 1", g.RelocsLen())
			}
			fileReloc1 = g.Reloc(0).Sym
		case "main.StaticFile2":
			if g.RelocsLen() != 1 {
				t.Fatalf("StaticFile2 relocs = %d, want 1", g.RelocsLen())
			}
			fileReloc2 = g.Reloc(0).Sym
		default:
			if g.Internal && g.Const {
				backingCount++
				backingData = string(g.DataCopy())
			}
		}
	}
	if staticLineVal != 6 {
		t.Fatalf("StaticLine = %d, want 6", staticLineVal)
	}
	if fileReloc1 == "" || fileReloc1 != fileReloc2 {
		t.Fatalf("StaticFile and StaticFile2 should share deduplicated cstr global: %q vs %q", fileReloc1, fileReloc2)
	}
	if backingCount != 1 || backingData != "example.com/app/main.go\x00" {
		t.Fatalf("backing cstr globals count=%d data=%q, want 1 and %q", backingCount, backingData, "example.com/app/main.go\x00")
	}

	// 2. Dynamic initializer summary must NOT record bogus llgo.file / llgo.line symbol refs.
	if sum := mPkg.Summary(); sum != nil && sum.Reach != nil {
		for owner, refs := range sum.Reach.SymbolRefs {
			for _, ref := range refs {
				if strings.HasPrefix(ref, "llgo.") || strings.Contains(ref, "SRC_FILE") || strings.Contains(ref, "SRC_LINE") {
					t.Fatalf("ReachSummary.SymbolRefs[%q] leaked builtin ref %q", owner, ref)
				}
			}
		}
	}

	// 3. Multiple uses on same line.
	ints, strs, hasGlobal := collectFuncConsts(mPkg.Func("main.TwoLines"))
	if hasGlobal {
		t.Fatal("TwoLines must not emit OpGlobalAddr")
	}
	if len(ints) != 2 || ints[0] != 13 || ints[1] != 13 {
		t.Fatalf("TwoLines ints = %v, want [13 13]", ints)
	}
	if len(strs) != 2 || strs[0] != "example.com/app/main.go\x00" || strs[1] != "example.com/app/main.go\x00" {
		t.Fatalf("TwoLines strs = %q", strs)
	}

	// 4. Closure body position.
	foundClosure := false
	for i := range mPkg.NumFuncs() {
		fn := mPkg.FuncAt(i)
		if strings.HasPrefix(fn.Sym(), "main.Closure$func") {
			foundClosure = true
			cI, cS, cG := collectFuncConsts(fn)
			if cG || len(cI) != 1 || cI[0] != 20 || len(cS) != 1 || cS[0] != "example.com/app/main.go\x00" {
				t.Fatalf("closure %s consts: ints=%v strs=%q hasGlobal=%v", fn.Sym(), cI, cS, cG)
			}
		}
	}
	if !foundClosure {
		t.Fatal("expected Closure$func to be lowered")
	}

	// 5. Generic instantiations report the generic body's position (line 26), NOT call sites (30/31).
	genCount := 0
	for i := range mPkg.NumFuncs() {
		fn := mPkg.FuncAt(i)
		if strings.HasPrefix(fn.Sym(), "main.Generic[") {
			genCount++
			gI, gS, gG := collectFuncConsts(fn)
			if gG || len(gI) != 1 || gI[0] != 26 || len(gS) != 1 || gS[0] != "example.com/app/main.go\x00" {
				t.Fatalf("generic %s consts: ints=%v strs=%q hasGlobal=%v", fn.Sym(), gI, gS, gG)
			}
		}
	}
	if genCount != 2 {
		t.Fatalf("expected 2 generic instantiations, got %d", genCount)
	}

	// 6. //line directive overrides both file and line (relative path resolves in pkg dir and gets trimmed;
	// absolute path outside trim prefix is preserved verbatim).
	oI, oS, oG := collectFuncConsts(mPkg.Func("main.Overridden"))
	if oG || len(oI) != 1 || oI[0] != 101 || len(oS) != 1 || oS[0] != "example.com/app/virtual.xgo\x00" {
		t.Fatalf("Overridden consts: ints=%v strs=%q hasGlobal=%v", oI, oS, oG)
	}
	aI, aS, aG := collectFuncConsts(mPkg.Func("main.OverriddenAbs"))
	if aG || len(aI) != 1 || aI[0] != 201 || len(aS) != 1 || aS[0] != absOther+"\x00" {
		t.Fatalf("OverriddenAbs consts: ints=%v strs=%q hasGlobal=%v (want %q)", aI, aS, aG, absOther+"\x00")
	}
}

func TestFileLineStaticInitAllIntWidthsAndCstrDedup(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package allwidths

//go:linkname F llgo.file
var F *byte

//go:linkname L8 llgo.line
var L8 int8

//go:linkname LU8 llgo.line
var LU8 uint8

//go:linkname L16 llgo.line
var L16 int16

//go:linkname LU16 llgo.line
var LU16 uint16

//go:linkname L32 llgo.line
var L32 int32

//go:linkname LU32 llgo.line
var LU32 uint32

//go:linkname L64 llgo.line
var L64 int64

//go:linkname LU64 llgo.line
var LU64 uint64

//go:linkname LI llgo.line
var LI int

//go:linkname LU llgo.line
var LU uint

//go:linkname LP llgo.line
var LP uintptr

type Pair struct {
	A *byte
	B *byte
}

var (
	vI8  = L8
	vU8  = LU8
	vI16 = L16
	vU16 = LU16
	vI32 = L32
	vU32 = LU32
	vI64 = L64
	vU64 = LU64
	vI   = LI
	vU   = LU
	vP   = LP
	vF1  = F
	vF2  = F
	vPr  = Pair{A: F, B: F}
)
`
	_, pkg := buildFileLinePkg(t, spec, "example.com/allwidths", nil, "/work/allwidths=>example.com/allwidths", map[string]string{"/work/allwidths/w.go": src})

	findG := func(sym string) goir.Global {
		for i := range pkg.NumGlobals() {
			if g := pkg.Global(i); g.Sym == sym {
				return g
			}
		}
		t.Fatalf("missing global %s", sym)
		return goir.Global{}
	}
	for _, tc := range []struct {
		sym  string
		size int
	}{
		{"example.com/allwidths.vI8", 1},
		{"example.com/allwidths.vU8", 1},
		{"example.com/allwidths.vI16", 2},
		{"example.com/allwidths.vU16", 2},
		{"example.com/allwidths.vI32", 4},
		{"example.com/allwidths.vU32", 4},
		{"example.com/allwidths.vI64", 8},
		{"example.com/allwidths.vU64", 8},
		{"example.com/allwidths.vI", 8},
		{"example.com/allwidths.vU", 8},
		{"example.com/allwidths.vP", 8},
	} {
		g := findG(tc.sym)
		if len(g.DataCopy()) != tc.size {
			t.Fatalf("%s static data len = %d, want %d", tc.sym, len(g.DataCopy()), tc.size)
		}
	}
	r1 := findG("example.com/allwidths.vF1").RelocsCopy()
	r2 := findG("example.com/allwidths.vF2").RelocsCopy()
	rPr := findG("example.com/allwidths.vPr").RelocsCopy()
	if len(r1) != 1 || len(r2) != 1 || len(rPr) != 2 {
		t.Fatalf("unexpected static file relocs: r1=%v r2=%v rPr=%v", r1, r2, rPr)
	}
	if r1[0].Sym != r2[0].Sym || r1[0].Sym != rPr[0].Sym || r1[0].Sym != rPr[1].Sym {
		t.Fatalf("expected deduplicated static cstr sym, got %q, %q, %q, %q", r1[0].Sym, r2[0].Sym, rPr[0].Sym, rPr[1].Sym)
	}
}

func TestGoIR_EmptyLineDirectiveNormalizesToQuestionMarks(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := "package emptyline\n" +
		"//go:linkname F llgo.file\n" +
		"var F *byte\n" +
		"//go:linkname L llgo.line\n" +
		"var L int32\n" +
		"//line :42\n" +
		"func AtEmptyFile() (*byte, int32) {\n" +
		"\treturn F, L\n" +
		"}\n"

	_, pkg := buildFileLinePkg(t, spec, "example.com/emptyline", nil, "/work=>example.com", map[string]string{
		"/work/empty.go": src,
	})
	fn := pkg.Func("example.com/emptyline.AtEmptyFile")
	if !fn.Valid() {
		t.Fatal("missing AtEmptyFile")
	}
	ints, strs, _ := collectFuncConsts(fn)
	if len(ints) != 1 || ints[0] != 43 {
		t.Fatalf("AtEmptyFile line consts = %v, want [43]", ints)
	}
	if len(strs) != 1 || strs[0] != "??\x00" {
		t.Fatalf("AtEmptyFile file consts = %q, want [\"??\\x00\"]", strs)
	}
	// Verify SrcLoc recorded for the OpConstString matches "??" as well.
	sawLoc := false
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := fn.Value(blk.ValueID(vi))
			if v.Op() == goir.OpConstString {
				loc := v.Loc()
				if got := pkg.SrcFile(loc.FileIdx); got != "??" {
					t.Fatalf("SrcLoc file = %q, want \"??\"", got)
				}
				sawLoc = true
			}
		}
	}
	if !sawLoc {
		t.Fatal("expected OpConstString SrcLoc in AtEmptyFile")
	}
}
