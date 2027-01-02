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

func TestSourcePositionsLineDirectivesDeferInitAndBounds(t *testing.T) {
	const src = `package pospkg

type I interface {
	M()
}

var sink int
var sinkS []int
var sinkB byte
var sinkStr string

var initVal = helper() // line 12

func helper() int { return 7 }

func deferClosingBrace() {
	defer func() {
		sink = 1
	}()
} // line 20

func indexAndSliceLbrack(s []int, a [3]int, pa *[3]int, str string, i int) {
	sink = s /*line :901:1*/ [ /*line :101:1*/ i]
	sink = a /*line :902:1*/ [ /*line :102:1*/ i]
	sink = pa /*line :903:1*/ [ /*line :103:1*/ i]
	sinkB = str /*line :904:1*/ [ /*line :104:1*/ i]
	sinkS = s /*line :905:1*/ [ /*line :105:1*/ i:]
	sinkS = a /*line :906:1*/ [: /*line :106:1*/ i]
	sinkStr = str /*line :907:1*/ [ /*line :107:1*/ i:]
}

//line /tmp/pospkg.go:50
func multilineIface(v I) {
	v.
		M() // line 52
}

func lineDirectives() {
//line :1
	_ = helper()
//line custom.go:42
	_ = helper()
}
`
	pkg := buildGoIRFromNamedSrc(t, "example.com/pospkg", "/tmp/pospkg.go", src)

	var sawUnknownFile, sawCustomFile bool
	fnLD := pkg.Func("example.com/pospkg.lineDirectives")
	for bi := range fnLD.NumBlocks() {
		b := fnLD.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpCall {
				continue
			}
			f, ln, _ := pkg.ResolveLoc(v.Loc())
			if f == "??" && ln == 1 {
				sawUnknownFile = true
			}
			if f == "/tmp/custom.go" && ln == 42 {
				sawCustomFile = true
			}
		}
	}
	if !sawUnknownFile || !sawCustomFile {
		t.Fatalf("line directives mismatch: sawUnknown=%v sawCustom=%v", sawUnknownFile, sawCustomFile)
	}

	var sawDeferRunLine uint32
	fnDef := pkg.Func("example.com/pospkg.deferClosingBrace")
	for bi := range fnDef.NumBlocks() {
		b := fnDef.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op() == goir.OpDeferRun {
				_, sawDeferRunLine, _ = pkg.ResolveLoc(v.Loc())
			}
		}
	}
	if sawDeferRunLine != 20 {
		t.Fatalf("OpDeferRun line = %d, want 20", sawDeferRunLine)
	}
	if _, ln, _ := pkg.ResolveLoc(pkg.Func("example.com/pospkg.init").Loc()); ln != 12 {
		t.Fatalf("pkg.init Loc line = %d, want 12", ln)
	}

	seenLines := make(map[uint32]bool)
	fnIdx := pkg.Func("example.com/pospkg.indexAndSliceLbrack")
	for bi := range fnIdx.NumBlocks() {
		b := fnIdx.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op() == goir.OpBoundsCheck || v.Op() == goir.OpSliceBoundsCheck {
				_, ln, _ := pkg.ResolveLoc(v.Loc())
				seenLines[ln] = true
			}
		}
	}
	for want := uint32(901); want <= 907; want++ {
		if !seenLines[want] {
			t.Errorf("missing bounds/slice check at '[' line %d (saw %v)", want, seenLines)
		}
	}

	var ifaceCallLine uint32
	fnIfc := pkg.Func("example.com/pospkg.multilineIface")
	for bi := range fnIfc.NumBlocks() {
		b := fnIfc.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op() == goir.OpIfaceCall {
				_, ifaceCallLine, _ = pkg.ResolveLoc(v.Loc())
			}
		}
	}
	if ifaceCallLine != 52 {
		t.Fatalf("multiline OpIfaceCall line = %d, want 52", ifaceCallLine)
	}
}

func TestLexicalScopesAndMem2RegVarUpdates(t *testing.T) {
	const src = `package scopedbg

func Flat(x int) int {
	if x > 0 {
		return x + 1
	}
	return x
}

func ScopesAndUpdates(branch int) int {
	a := 1
	if branch == 1 {
		b := 2
		a = b + 3
	} else {
		d := 4
		a = d + 5
	}
	branch = 99
	sum := a + branch
	for i := 0; i < 4; i++ {
		sum += i
	}
	return sum
}
`
	pkg := buildGoIRFromNamedSrc(t, "example.com/scopedbg", "/src/scopedbg/main.go", src)

	// Flat has no nested-block local variables so scope compaction emits 0 scopes.
	flatFn := pkg.Func("example.com/scopedbg.Flat")
	if !flatFn.Valid() {
		t.Fatal("Flat not found")
	}
	if flatFn.NumScopes() != 0 {
		t.Fatalf("Flat.NumScopes() = %d, want 0 (empty scopes compacted)", flatFn.NumScopes())
	}

	checkFunc := func(label string, fn goir.Func) {
		t.Helper()
		if fn.NumScopes() < 3 {
			t.Fatalf("%s: NumScopes() = %d, want >= 3 (then, else, for)", label, fn.NumScopes())
		}
		var branchVar, bVar, dVar, iVar goir.VarDebug
		var hasBranch, hasB, hasD, hasI bool
		for idx := range fn.NumVars() {
			vd := fn.Var(idx)
			switch vd.Name {
			case "branch":
				branchVar, hasBranch = vd, true
			case "b":
				bVar, hasB = vd, true
			case "d":
				dVar, hasD = vd, true
			case "i":
				iVar, hasI = vd, true
			}
		}
		if !hasBranch || !hasB || !hasD || !hasI {
			t.Fatalf("%s: missing vars branch=%v b=%v d=%v i=%v", label, hasBranch, hasB, hasD, hasI)
		}
		if branchVar.Scope != 0 || len(branchVar.Updates) == 0 {
			t.Fatalf("%s: param branch = %+v, want Scope=0 and non-empty reassignment Updates", label, branchVar)
		}
		if bVar.Scope == 0 || dVar.Scope == 0 || bVar.Scope == dVar.Scope {
			t.Fatalf("%s: expected distinct non-zero lexical scopes for b (%d) and d (%d)", label, bVar.Scope, dVar.Scope)
		}
		if iVar.Scope == 0 {
			t.Fatalf("%s: expected non-zero for-loop scope for i", label)
		}
		sawLoopPhi := false
		for _, u := range iVar.Updates {
			if fn.Value(u.ValueID).Op() == goir.OpPhi {
				sawLoopPhi = true
			}
		}
		if !sawLoopPhi {
			t.Fatalf("%s: expected loop OpPhi update on i, got %+v", label, iVar.Updates)
		}
	}

	fn := pkg.Func("example.com/scopedbg.ScopesAndUpdates")
	if !fn.Valid() {
		t.Fatal("ScopesAndUpdates not found")
	}
	checkFunc("direct", fn)

	raw, err := goir.EncodeExportedBodies(pkg, map[string]bool{"example.com/scopedbg.ScopesAndUpdates": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	checkFunc("decoded", dec.Func("example.com/scopedbg.ScopesAndUpdates"))
}

func TestSyntheticPhiLineZeroEmptyBlockAnchorAndVarImmutability(t *testing.T) {
	const src = `package phianchor

func EmptyBranchAndPhi(flag bool, p, q *int) int {
	out := 0
	if flag {
		p = q
	}
	if flag {
		v := 1
		if p != nil {
			v = 2
		} else {
			v = 3
		}
		out = v
	}
	return out
}
`
	pkg := buildGoIRFromSource(t, "example.com/phianchor", src)
	check := func(label string, fn goir.Func) {
		var pVar, vVar goir.VarDebug
		var hasP, hasV bool
		for i := range fn.NumVars() {
			vd := fn.Var(i)
			switch vd.Name {
			case "p":
				pVar, hasP = vd, true
			case "v":
				vVar, hasV = vd, true
			}
		}
		if !hasP || !hasV {
			t.Fatalf("%s: missing vars p=%v v=%v", label, hasP, hasV)
		}
		// Empty-branch assignment `if flag { p = q }` must anchor to block end rather than being dropped.
		sawBlockEnd := false
		for _, u := range pVar.Updates {
			if u.AtBlockEnd && u.AnchorID == ssa.NoValue && uint64(u.AnchorBlk) < uint64(fn.NumBlocks()) {
				sawBlockEnd = true
			}
		}
		if !sawBlockEnd {
			t.Fatalf("%s: expected AtBlockEnd update for empty branch assignment `p = q`, got %+v", label, pVar.Updates)
		}
		// Synthetic Mem2Reg Phi merge for `v` must use line-zero Loc while preserving lexical Scope > 0.
		sawPhi := false
		for _, u := range vVar.Updates {
			if fn.Value(u.ValueID).Op() == goir.OpPhi {
				sawPhi = true
				if u.Loc.IsValid() || u.Loc.Line != 0 {
					t.Fatalf("%s: synthetic Phi update must use line-zero location, got %+v", label, u.Loc)
				}
				if u.Scope == 0 || u.Scope != vVar.Scope {
					t.Fatalf("%s: synthetic Phi update lost lexical scope: got %d, want %d", label, u.Scope, vVar.Scope)
				}
			}
		}
		if !sawPhi {
			t.Fatalf("%s: expected synthetic OpPhi update for v, got %+v", label, vVar.Updates)
		}
	}

	fn := pkg.Func("example.com/phianchor.EmptyBranchAndPhi")
	check("direct", fn)

	// Immutability: mutating Updates returned by Func.Var must not mutate registered Func state.
	for i := range fn.NumVars() {
		vd := fn.Var(i)
		if len(vd.Updates) == 0 {
			continue
		}
		origScope := vd.Updates[0].Scope
		vd.Updates[0].Scope = 999
		if got := fn.Var(i).Updates[0].Scope; got != origScope {
			t.Fatalf("Func.Var(%d).Updates aliased internal slice: mutated to %d, want %d", i, got, origScope)
		}
		break
	}

	// Codec round-trip must preserve AtBlockEnd updates and line-zero Phi updates.
	raw, err := goir.EncodeExportedBodies(pkg, map[string]bool{"example.com/phianchor.EmptyBranchAndPhi": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	check("decoded", dec.Func("example.com/phianchor.EmptyBranchAndPhi"))
}
