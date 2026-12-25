package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	llgotypes "github.com/xgo-dev/llgo/types"
)

func buildGoIRFromNamedSrc(t *testing.T, pkgPath, filename, src string) *goir.Package {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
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
	tcfg := llgotypes.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}
	tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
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
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func TestDebugLocAndVarsSurviveExportRoundTripAndDerive(t *testing.T) {
	const src = `package dbgpkg

type Pair struct {
	A int64
	B int64
}

func Compute(p Pair, k int64) int64 {
	sum := p.A + p.B
	ptr := &sum
	*ptr += k
	return *ptr
}
`
	pkg := buildGoIRFromNamedSrc(t, "example.com/dbgpkg", "/src/dbgpkg/compute.go", src)
	if pkg.NumSrcFiles() == 0 {
		t.Fatalf("expected interned source files in built goir.Package")
	}
	fn := pkg.Func("example.com/dbgpkg.Compute")
	if !fn.Valid() {
		t.Fatalf("Compute func not found")
	}

	assertFuncDebug := func(label string, p *goir.Package, f goir.Func) {
		t.Helper()
		file, line, col := f.ResolveLoc(f.Loc())
		if file != "/src/dbgpkg/compute.go" || line != 8 || col == 0 {
			t.Fatalf("%s: Compute loc = (%q, %d, %d), want (/src/dbgpkg/compute.go, 8, >0)", label, file, line, col)
		}
		var sawP, sawK, sawSum, sawPtr bool
		for i := range f.NumVars() {
			vd := f.Var(i)
			switch vd.Name {
			case "p":
				sawP = true
				if vd.ArgIdx != 1 || vd.ValueID == ssa.NoValue {
					t.Errorf("%s: param p = %+v, want ArgIdx=1 and valid ValueID", label, vd)
				}
			case "k":
				sawK = true
				if vd.ArgIdx != 2 || vd.ValueID == ssa.NoValue {
					t.Errorf("%s: param k = %+v, want ArgIdx=2 and valid ValueID", label, vd)
				}
			case "sum":
				sawSum = true
				if vd.ArgIdx != 0 || !vd.IsAddr || vd.ValueID == ssa.NoValue {
					t.Errorf("%s: local sum = %+v, want ArgIdx=0 IsAddr=true", label, vd)
				}
			case "ptr":
				sawPtr = true
				if vd.ArgIdx != 0 || vd.ValueID == ssa.NoValue {
					t.Errorf("%s: local ptr = %+v, want ArgIdx=0 valid ValueID", label, vd)
				}
			}
			vf, vl, _ := p.ResolveLoc(vd.Loc)
			if vf != "/src/dbgpkg/compute.go" || vl == 0 {
				t.Errorf("%s: var %q loc = (%q, %d), want valid file/line", label, vd.Name, vf, vl)
			}
		}
		if !sawP || !sawK || !sawSum || !sawPtr {
			t.Fatalf("%s: missing vars: p=%v k=%v sum=%v ptr=%v", label, sawP, sawK, sawSum, sawPtr)
		}
		var sawInstLoc, sawRetLoc bool
		for bi := range f.NumBlocks() {
			blk := f.Block(ssa.BlockID(bi))
			if blk.Kind() == goir.BlockRet && blk.TermLoc().IsValid() {
				rf, rl, _ := p.ResolveLoc(blk.TermLoc())
				if rf == "/src/dbgpkg/compute.go" && rl == 12 {
					sawRetLoc = true
				}
			}
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Loc().IsValid() {
					sawInstLoc = true
				}
			}
		}
		if !sawInstLoc || !sawRetLoc {
			t.Fatalf("%s: expected instruction loc (%v) and return terminator loc at line 12 (%v)", label, sawInstLoc, sawRetLoc)
		}
	}

	assertFuncDebug("direct", pkg, fn)

	// Round-trip through L2 export codec with zero token.FileSet.
	raw, err := goir.EncodeExportedBodies(pkg, map[string]bool{"example.com/dbgpkg.Compute": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	decoded, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	decFn := decoded.Func("example.com/dbgpkg.Compute")
	if !decFn.Valid() {
		t.Fatalf("decoded Compute not found")
	}
	assertFuncDebug("decoded", decoded, decFn)

	// Derive + CloneInto preserves srcFiles, Loc, Vars, and InlSites.
	derived := decoded.Derive()
	clonedFB := decFn.CloneInto(derived)
	siteIdx := clonedFB.AddInlSite(goir.InlSite{
		CalleeSym: "example.com/dbgpkg.helper",
		CalleeLoc: goir.SrcLoc{FileIdx: 1, Line: 20, Col: 1},
		CallLoc:   goir.SrcLoc{FileIdx: 1, Line: 9, Col: 8},
		Parent:    -1,
	})
	if siteIdx != 1 {
		t.Fatalf("AddInlSite returned %d, want 1", siteIdx)
	}
	b0 := clonedFB.Block(0)
	b0.SetTermLoc(goir.SrcLoc{FileIdx: 1, Line: 12, Col: 2})
	b0.SetTermInlSite(siteIdx)
	if b0.NumValues() > 0 {
		v0 := b0.Value(0)
		v0.SetLoc(goir.SrcLoc{FileIdx: 1, Line: 9, Col: 8})
		v0.SetInlSite(siteIdx)
	}
	clonedFn := derived.ReplaceFunc(clonedFB)
	derived.Freeze()

	if clonedFn.NumInlSites() != 1 || clonedFn.InlSite(0).CalleeSym != "example.com/dbgpkg.helper" {
		t.Fatalf("InlSite not preserved on cloned func")
	}
	// Re-encode derived package with InlSites and decode again.
	raw2, err := goir.EncodeExportedBodies(derived, map[string]bool{"example.com/dbgpkg.Compute": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies(derived): %v", err)
	}
	decoded2, err := goir.DecodeExportedBodies(raw2)
	if err != nil {
		t.Fatalf("DecodeExportedBodies(derived): %v", err)
	}
	decFn2 := decoded2.Func("example.com/dbgpkg.Compute")
	if !decFn2.Valid() {
		t.Fatalf("decoded2 Compute not found")
	}
	if decFn2.NumInlSites() != 1 || decFn2.InlSite(0).CallLoc.Line != 9 {
		t.Fatalf("decoded2 InlSites = %d, want 1 at line 9", decFn2.NumInlSites())
	}
	if decFn2.Block(0).TermInlSite() != 1 {
		t.Fatalf("decoded2 block0 TermInlSite = %d, want 1", decFn2.Block(0).TermInlSite())
	}

	// Verify RemapVars drops dropped locals but keeps params with NoValue.
	derived2 := decoded2.Derive()
	fb2 := decFn2.CloneInto(derived2)
	decFn2.RemapVars(fb2, func(id ssa.ValueID) ssa.ValueID { return ssa.NoValue })
	decFn2.CopyInlSites(fb2)
	fb2.SetBlockLoc(0, goir.SrcLoc{FileIdx: 1, Line: 12, Col: 2}, 1)
	fn2 := derived2.ReplaceFunc(fb2)
	derived2.Freeze()
	if fn2.NumVars() != 2 {
		t.Fatalf("RemapVars with all-dropped lookup kept %d vars, want 2 params", fn2.NumVars())
	}
	for i := range fn2.NumVars() {
		if fn2.Var(i).ArgIdx <= 0 || fn2.Var(i).ValueID != ssa.NoValue {
			t.Fatalf("RemapVars param[%d] = %+v, want ArgIdx>0 and NoValue", i, fn2.Var(i))
		}
	}
}

func TestInternSrcFileNormalizesWindowsAndPOSIXPaths(t *testing.T) {
	p := goir.NewPackage("example.com/winpaths", 8, 8)
	idx1 := p.InternSrcFile(`\src\q\helper.go`)
	idx2 := p.InternSrcFile(`/src/q/helper.go`)
	if idx1 != idx2 {
		t.Fatalf("backslash and slash paths did not deduplicate: %d vs %d", idx1, idx2)
	}
	if got := p.SrcFile(idx1); got != "/src/q/helper.go" {
		t.Fatalf("SrcFile(%d) = %q, want %q", idx1, got, "/src/q/helper.go")
	}

	idxWin := p.InternSrcFile(`C:\work\sub\..\main.go`)
	if got := p.SrcFile(idxWin); got != "C:/work/main.go" {
		t.Fatalf("SrcFile(%d) = %q, want %q", idxWin, got, "C:/work/main.go")
	}
	if idxWin2 := p.InternSrcFile(`C:/work/main.go`); idxWin2 != idxWin {
		t.Fatalf("Windows drive path did not deduplicate: %d vs %d", idxWin2, idxWin)
	}
}
