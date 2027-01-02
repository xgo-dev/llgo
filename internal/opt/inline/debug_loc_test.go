package inline_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestInlinePreservesLocationsAndInlSiteAcrossExportCodec(t *testing.T) {
	// Build callee package Q with interned source file and locations, then
	// round-trip Q through L2 export codec (simulating fresh process / L2 cache hit).
	q := goir.NewPackage("example.com/q", 8, 8)
	qFile := q.InternSrcFile("/src/q/helper.go")
	qI64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType([]goir.TypeID{qI64}, []goir.TypeID{qI64}, directive.CallConvGo, false)
	qFB := q.NewFuncBuilder("example.com/q.AddOne", qSig)
	qFB.SetLoc(goir.SrcLoc{FileIdx: qFile, Line: 10, Col: 1})
	qb := qFB.AddBlock()
	qp0 := qFB.Param(0)
	qc1 := qFB.AddConstInt(qb, qI64, 1)
	qAdd := qFB.Block(qb).AddOp(goir.OpAdd, qI64, ssa.NoValue, 0, 0, 0, qp0, qc1)
	qAdd.SetLoc(goir.SrcLoc{FileIdx: qFile, Line: 11, Col: 9})
	qFB.SetBlock(qb, goir.Ret(qAdd.ID()))
	qFB.SetBlockLoc(qb, goir.SrcLoc{FileIdx: qFile, Line: 11, Col: 2}, 0)
	qFB.SetVars([]goir.VarDebug{{
		Name:    "x",
		TypeID:  qI64,
		ArgIdx:  1,
		Loc:     goir.SrcLoc{FileIdx: qFile, Line: 10, Col: 13},
		ValueID: qp0,
	}})
	qAddOne := q.AddFunc(qFB)
	q.Freeze()

	rawQ, err := goir.EncodeExportedBodies(q, map[string]bool{"example.com/q.AddOne": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies(q): %v", err)
	}
	decodedQ, err := goir.DecodeExportedBodies(rawQ)
	if err != nil {
		t.Fatalf("DecodeExportedBodies(q): %v", err)
	}
	decCallee := decodedQ.Func("example.com/q.AddOne")

	// Build caller package P calling example.com/q.AddOne.
	p := goir.NewPackage("example.com/p", 8, 8)
	pFile := p.InternSrcFile("/src/p/caller.go")
	pI64 := p.AddBasicType(goir.TypeInt64)
	pSig := p.AddFuncType([]goir.TypeID{pI64}, []goir.TypeID{pI64}, directive.CallConvGo, false)
	symQ := p.AddSymbol("example.com/q.AddOne")
	pFB := p.NewFuncBuilder("example.com/p.Caller", pSig)
	pFB.SetLoc(goir.SrcLoc{FileIdx: pFile, Line: 20, Col: 1})
	pb := pFB.AddBlock()
	pmem := pFB.InitMem()
	pp0 := pFB.Param(0)
	res, nextMem := pFB.AddCall(pb, pmem, symQ, []goir.TypeID{pI64}, pp0)
	callOp := pFB.Value(res[0]).Arg(0)
	callOp.SetLoc(goir.SrcLoc{FileIdx: pFile, Line: 21, Col: 10})
	_ = nextMem
	pFB.SetBlock(pb, goir.Ret(res[0]))
	pFB.SetBlockLoc(pb, goir.SrcLoc{FileIdx: pFile, Line: 21, Col: 2}, 0)
	pFB.SetVars([]goir.VarDebug{{
		Name:    "n",
		TypeID:  pI64,
		ArgIdx:  1,
		Loc:     goir.SrcLoc{FileIdx: pFile, Line: 20, Col: 13},
		ValueID: pp0,
	}})
	_ = p.AddFunc(pFB)
	p.Freeze()

	// Populate IPA facts with q.AddOne inline candidate.
	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/p",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/p.Caller", DirectCalls: []string{"example.com/q.AddOne"}}},
		},
		{
			PkgPath: "example.com/q",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/q.AddOne",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(qAddOne),
			}},
		},
	}, salt)
	work := p.Derive()
	err = inline.Run(work, facts, inline.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			if sym == decCallee.Sym() {
				return decCallee, true
			}
			return goir.Func{}, false
		},
	})
	if err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	work.Freeze()

	caller := work.Func("example.com/p.Caller")
	if caller.NumInlSites() != 1 {
		t.Fatalf("expected 1 InlSite on Caller after inlining, got %d", caller.NumInlSites())
	}
	site := caller.InlSite(0)
	if site.CalleeSym != qAddOne.Sym() || site.Parent != -1 {
		t.Fatalf("unexpected InlSite: %+v", site)
	}
	cf, cl, _ := work.ResolveLoc(site.CalleeLoc)
	if cf != "/src/q/helper.go" || cl != 10 {
		t.Fatalf("InlSite.CalleeLoc = (%q, %d), want (/src/q/helper.go, 10)", cf, cl)
	}
	callF, callL, _ := work.ResolveLoc(site.CallLoc)
	if callF != "/src/p/caller.go" || callL != 21 {
		t.Fatalf("InlSite.CallLoc = (%q, %d), want (/src/p/caller.go, 21)", callF, callL)
	}
	if caller.NumVars() != 1 || caller.Var(0).Name != "n" || caller.Var(0).ArgIdx != 1 {
		t.Fatalf("caller Vars not preserved: %d", caller.NumVars())
	}
	var sawInlinedAdd bool
	for bi := range caller.NumBlocks() {
		blk := caller.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpAdd {
				f, l, _ := work.ResolveLoc(v.Loc())
				if f == "/src/q/helper.go" && l == 11 && v.InlSite() == 1 {
					sawInlinedAdd = true
				}
			}
		}
	}
	if !sawInlinedAdd {
		t.Fatalf("expected inlined OpAdd stamped with (/src/q/helper.go, 11) and InlSite=1")
	}

	// Now inline a caller that ALREADY contains an InlSite into an outer caller
	// (2-level nested inlining across packages -> exercises nested Parent remapping).
	outer := goir.NewPackage("example.com/outer", 8, 8)
	oFile := outer.InternSrcFile("/src/outer/main.go")
	oI64 := outer.AddBasicType(goir.TypeInt64)
	oSig := outer.AddFuncType([]goir.TypeID{oI64}, []goir.TypeID{oI64}, directive.CallConvGo, false)
	symP := outer.AddSymbol("example.com/p.Caller")
	oFB := outer.NewFuncBuilder("example.com/outer.Entry", oSig)
	oFB.SetLoc(goir.SrcLoc{FileIdx: oFile, Line: 30, Col: 1})
	ob := oFB.AddBlock()
	omem := oFB.InitMem()
	op0 := oFB.Param(0)
	oRes, _ := oFB.AddCall(ob, omem, symP, []goir.TypeID{oI64}, op0)
	oFB.Value(oRes[0]).Arg(0).SetLoc(goir.SrcLoc{FileIdx: oFile, Line: 31, Col: 9})
	oFB.SetBlock(ob, goir.Ret(oRes[0]))
	_ = outer.AddFunc(oFB)
	outer.Freeze()

	outerFacts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/outer",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/outer.Entry", DirectCalls: []string{"example.com/p.Caller"}}},
		},
		{
			PkgPath: "example.com/p",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/p.Caller",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(caller),
			}},
		},
	}, salt)
	workOuter := outer.Derive()
	err = inline.Run(workOuter, outerFacts, inline.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			if sym == caller.Sym() {
				return caller, true
			}
			return goir.Func{}, false
		},
	})
	if err != nil {
		t.Fatalf("nested inline.Run: %v", err)
	}
	workOuter.Freeze()
	entry := workOuter.Func("example.com/outer.Entry")
	if entry.NumInlSites() != 2 || entry.InlSite(0).Parent != -1 || entry.InlSite(1).Parent != 0 {
		t.Fatalf("expected 2 nested InlSites with Parents [-1, 0], got count=%d", entry.NumInlSites())
	}
}

func TestInlinePreservesCallerLexicalScopesAndCallScope(t *testing.T) {
	// Callee has its own lexical scope (must NOT leak into caller).
	pkg := goir.NewPackage("example.com/scinl", 8, 8)
	fidx := pkg.InternSrcFile("/src/scinl/scinl.go")
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	cfb := pkg.NewFuncBuilder("example.com/scinl.Helper", sig)
	cfb.SetLoc(goir.SrcLoc{FileIdx: fidx, Line: 5, Col: 1})
	cfb.SetScopes([]goir.LexicalScope{{Parent: 0, Loc: goir.SrcLoc{FileIdx: fidx, Line: 6, Col: 2}}})
	cb := cfb.AddBlock()
	cp0 := cfb.Param(0)
	cc1 := cfb.AddConstInt(cb, i64, 1)
	cAdd := cfb.Block(cb).AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cp0, cc1)
	cAdd.SetLoc(goir.SrcLoc{FileIdx: fidx, Line: 6, Col: 9})
	cAdd.SetScope(1)
	cfb.SetBlock(cb, goir.Ret(cAdd.ID()))
	callee := pkg.AddFunc(cfb)

	// Caller has a lexical scope 1 containing both an unchanged caller instruction
	// (OpMul) and a direct call to Helper.
	symH := pkg.AddSymbol("example.com/scinl.Helper")
	pfb := pkg.NewFuncBuilder("example.com/scinl.Caller", sig)
	pfb.SetLoc(goir.SrcLoc{FileIdx: fidx, Line: 10, Col: 1})
	pfb.SetScopes([]goir.LexicalScope{{Parent: 0, Loc: goir.SrcLoc{FileIdx: fidx, Line: 11, Col: 2}}})
	pb := pfb.AddBlock()
	pmem := pfb.InitMem()
	pp0 := pfb.Param(0)
	pc2 := pfb.AddConstInt(pb, i64, 2)
	mul := pfb.Block(pb).AddOp(goir.OpMul, i64, ssa.NoValue, 0, 0, 0, pp0, pc2)
	mul.SetLoc(goir.SrcLoc{FileIdx: fidx, Line: 12, Col: 7})
	mul.SetScope(1)
	res, _ := pfb.AddCall(pb, pmem, symH, []goir.TypeID{i64}, mul.ID())
	callOp := pfb.Value(res[0]).Arg(0)
	callOp.SetLoc(goir.SrcLoc{FileIdx: fidx, Line: 13, Col: 9})
	callOp.SetScope(1)
	pfb.SetBlock(pb, goir.Ret(res[0]))
	pfb.SetBlockLoc(pb, goir.SrcLoc{FileIdx: fidx, Line: 13, Col: 2}, 0)
	pfb.Block(pb).SetTermScope(1)
	pfb.SetVars([]goir.VarDebug{{
		Name:    "x",
		TypeID:  i64,
		Loc:     goir.SrcLoc{FileIdx: fidx, Line: 12, Col: 3},
		Scope:   1,
		ValueID: mul.ID(),
	}})
	pkg.AddFunc(pfb)
	pkg.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/scinl",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/scinl.Caller", DirectCalls: []string{"example.com/scinl.Helper"}},
			{Sym: "example.com/scinl.Helper", InlineCandidate: true, InlineBodyHash: goir.FuncBodyHash(callee)},
		},
	}}, salt)

	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	got := work.Func("example.com/scinl.Caller")
	if got.NumInlSites() != 1 {
		t.Fatalf("expected 1 InlSite, got %d", got.NumInlSites())
	}
	site := got.InlSite(0)
	if site.Parent != -1 || site.CallScope != 1 {
		t.Fatalf("root InlSite = %+v, want Parent=-1 CallScope=1", site)
	}
	var sawScopedMul, sawInlinedAdd bool
	for bi := range got.NumBlocks() {
		blk := got.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op() {
			case goir.OpMul:
				if v.Scope() != 1 || v.InlSite() != 0 {
					t.Fatalf("caller OpMul lost lexical scope: scope=%d inlSite=%d", v.Scope(), v.InlSite())
				}
				sawScopedMul = true
			case goir.OpAdd:
				if v.InlSite() != 1 || v.Scope() != 0 {
					t.Fatalf("inlined OpAdd should have InlSite=1 Scope=0, got InlSite=%d Scope=%d", v.InlSite(), v.Scope())
				}
				sawInlinedAdd = true
			}
		}
	}
	if !sawScopedMul || !sawInlinedAdd {
		t.Fatalf("missing expected ops: sawScopedMul=%v sawInlinedAdd=%v", sawScopedMul, sawInlinedAdd)
	}
}
