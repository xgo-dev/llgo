package inline_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func funcCallsSym(fn goir.Func, target string) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == target {
				return true
			}
		}
	}
	return false
}

func TestInlineRespectsNoRaceOnlyUnderRaceFlag(t *testing.T) {
	// Cross-package //go:norace callee package q.
	q := goir.NewPackage("example.com/q", 8, 8)
	qI64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType([]goir.TypeID{qI64}, []goir.TypeID{qI64}, directive.CallConvGo, false)
	qFB := q.NewFuncBuilder("example.com/q.NoRaceLeaf", qSig)
	qFB.AddPolicy(goir.PolicyNoRace)
	qb := qFB.NewBlock()
	qOne := qb.AddConstInt(qI64, 1)
	qSum := qb.AddOp(goir.OpAdd, qI64, ssa.NoValue, 0, 0, 0, qFB.Param(0), qOne.ID())
	qb.Set(goir.Ret(qSum.ID()))
	qCallee := q.AddFunc(qFB)
	q.Freeze()

	buildCallerPkg := func() *goir.Package {
		p := goir.NewPackage("example.com/p", 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// Local //go:norace callee.
		nrFB := p.NewFuncBuilder("example.com/p.LocalNoRace", sig)
		nrFB.AddPolicy(goir.PolicyNoRace)
		nb := nrFB.NewBlock()
		nTwo := nb.AddConstInt(i64, 2)
		nSum := nb.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, nrFB.Param(0), nTwo.ID())
		nb.Set(goir.Ret(nSum.ID()))
		_ = p.AddFunc(nrFB)

		// Local normal callee.
		normFB := p.NewFuncBuilder("example.com/p.LocalNormal", sig)
		lb := normFB.NewBlock()
		lThree := lb.AddConstInt(i64, 3)
		lSum := lb.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, normFB.Param(0), lThree.ID())
		lb.Set(goir.Ret(lSum.ID()))
		_ = p.AddFunc(normFB)

		addCaller := func(name string, pol goir.FuncPolicy, targetSym string) {
			fb := p.NewFuncBuilder("example.com/p."+name, sig)
			fb.AddPolicy(pol | goir.PolicyExported)
			b := fb.AddBlock()
			mem := fb.InitMem()
			res, _ := fb.AddCall(b, mem, p.AddSymbol(targetSym), []goir.TypeID{i64}, fb.Param(0))
			fb.SetBlock(b, goir.Ret(res[0]))
			_ = p.AddFunc(fb)
		}

		addCaller("NormalCallsLocalNoRace", 0, "example.com/p.LocalNoRace")
		addCaller("NoRaceCallsLocalNoRace", goir.PolicyNoRace, "example.com/p.LocalNoRace")
		addCaller("NoRaceCallsLocalNormal", goir.PolicyNoRace, "example.com/p.LocalNormal")
		addCaller("NormalCallsCrossNoRace", 0, "example.com/q.NoRaceLeaf")
		addCaller("NoRaceCallsCrossNoRace", goir.PolicyNoRace, "example.com/q.NoRaceLeaf")

		p.Freeze()
		return p
	}

	readQ := func(sym string) (goir.Func, bool) {
		if sym == qCallee.Sym() {
			return qCallee, true
		}
		return goir.Func{}, false
	}

	runCase := func(race bool) *goir.Package {
		p := buildCallerPkg()
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
			{
				PkgPath: "example.com/p",
				Funcs: []goir.FuncSummary{
					{Sym: "example.com/p.NormalCallsLocalNoRace", IsRoot: true, DirectCalls: []string{"example.com/p.LocalNoRace"}},
					{Sym: "example.com/p.NoRaceCallsLocalNoRace", IsRoot: true, IsNoRace: true, DirectCalls: []string{"example.com/p.LocalNoRace"}},
					{Sym: "example.com/p.NoRaceCallsLocalNormal", IsRoot: true, IsNoRace: true, DirectCalls: []string{"example.com/p.LocalNormal"}},
					{Sym: "example.com/p.NormalCallsCrossNoRace", IsRoot: true, DirectCalls: []string{"example.com/q.NoRaceLeaf"}},
					{Sym: "example.com/p.NoRaceCallsCrossNoRace", IsRoot: true, IsNoRace: true, DirectCalls: []string{"example.com/q.NoRaceLeaf"}},
				},
			},
			{
				PkgPath: "example.com/q",
				Funcs: []goir.FuncSummary{{
					Sym:             "example.com/q.NoRaceLeaf",
					IsNoRace:        true,
					InlineCandidate: true,
					InlineBodyHash:  goir.FuncBodyHash(qCallee),
				}},
			},
		}, [32]byte{1})
		work := p.Derive()
		if err := inline.Run(work, facts, inline.Options{
			ReadBody: readQ,
			Race:     race,
			Cache:    &ssa.Cache{},
		}); err != nil {
			t.Fatalf("inline.Run(race=%v): %v", race, err)
		}
		return work
	}

	// Under Race: true, normal callers must NOT inline //go:norace callees,
	// whereas norace callers may still inline both norace and normal callees.
	racePkg := runCase(true)
	if !funcCallsSym(racePkg.Func("example.com/p.NormalCallsLocalNoRace"), "example.com/p.LocalNoRace") {
		t.Fatal("Race=true: normal caller must NOT inline local //go:norace callee")
	}
	if !funcCallsSym(racePkg.Func("example.com/p.NormalCallsCrossNoRace"), "example.com/q.NoRaceLeaf") {
		t.Fatal("Race=true: normal caller must NOT inline cross-package //go:norace callee")
	}
	if funcCallsSym(racePkg.Func("example.com/p.NoRaceCallsLocalNoRace"), "example.com/p.LocalNoRace") {
		t.Fatal("Race=true: //go:norace caller should inline local //go:norace callee")
	}
	if funcCallsSym(racePkg.Func("example.com/p.NoRaceCallsCrossNoRace"), "example.com/q.NoRaceLeaf") {
		t.Fatal("Race=true: //go:norace caller should inline cross-package //go:norace callee")
	}
	if funcCallsSym(racePkg.Func("example.com/p.NoRaceCallsLocalNormal"), "example.com/p.LocalNormal") {
		t.Fatal("Race=true: //go:norace caller should inline small local normal callee")
	}

	// Under Race: false, //go:norace must NOT restrict inlining at all.
	noRacePkg := runCase(false)
	if funcCallsSym(noRacePkg.Func("example.com/p.NormalCallsLocalNoRace"), "example.com/p.LocalNoRace") {
		t.Fatal("Race=false: normal caller should freely inline local //go:norace callee")
	}
	if funcCallsSym(noRacePkg.Func("example.com/p.NormalCallsCrossNoRace"), "example.com/q.NoRaceLeaf") {
		t.Fatal("Race=false: normal caller should freely inline cross-package //go:norace callee")
	}
}

func TestInlineRuntimeNoSplitOpAllocBoundary(t *testing.T) {
	buildPkg := func(pkgPath string) *goir.Package {
		p := goir.NewPackage(pkgPath, 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		i64Ptr := p.AddPointerType(i64)
		sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// //go:nosplit callee containing goir.OpAlloc (stack local).
		allocFB := p.NewFuncBuilder(pkgPath+".noSplitWithAlloc", sig)
		allocFB.AddPolicy(goir.PolicyNoSplit)
		ab := allocFB.NewBlock()
		slot, m1 := ab.AddMemOp(goir.OpAlloc, allocFB.InitMem(), 0, 0, i64, []goir.TypeID{i64Ptr})
		_, m2 := ab.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, slot[0].ID(), allocFB.Param(0))
		loaded := ab.AddOp(goir.OpLoad, i64, m2.ID(), 0, 0, 0, slot[0].ID())
		ab.Set(goir.Ret(loaded.ID()))
		_ = p.AddFunc(allocFB)

		// //go:nosplit callee without goir.OpAlloc.
		pureFB := p.NewFuncBuilder(pkgPath+".noSplitPure", sig)
		pureFB.AddPolicy(goir.PolicyNoSplit)
		pb := pureFB.NewBlock()
		one := pb.AddConstInt(i64, 1)
		sum := pb.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, pureFB.Param(0), one.ID())
		pb.Set(goir.Ret(sum.ID()))
		_ = p.AddFunc(pureFB)

		addCaller := func(name string, pol goir.FuncPolicy, targetSym string) {
			fb := p.NewFuncBuilder(pkgPath+"."+name, sig)
			fb.AddPolicy(pol | goir.PolicyExported)
			b := fb.AddBlock()
			mem := fb.InitMem()
			res, _ := fb.AddCall(b, mem, p.AddSymbol(targetSym), []goir.TypeID{i64}, fb.Param(0))
			fb.SetBlock(b, goir.Ret(res[0]))
			_ = p.AddFunc(fb)
		}

		addCaller("NormalCallsAlloc", 0, pkgPath+".noSplitWithAlloc")
		addCaller("NoSplitCallsAlloc", goir.PolicyNoSplit, pkgPath+".noSplitWithAlloc")
		addCaller("NormalCallsPure", 0, pkgPath+".noSplitPure")

		p.Freeze()
		return p
	}

	run := func(pkgPath string) *goir.Package {
		p := buildPkg(pkgPath)
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{p.Summary()}, [32]byte{2})
		work := p.Derive()
		if err := inline.Run(work, facts, inline.Options{Cache: &ssa.Cache{}}); err != nil {
			t.Fatalf("inline.Run(%s): %v", pkgPath, err)
		}
		return work
	}

	rt := run("runtime")
	if !funcCallsSym(rt.Func("runtime.NormalCallsAlloc"), "runtime.noSplitWithAlloc") {
		t.Fatal("runtime: non-nosplit caller must NOT inline //go:nosplit callee containing OpAlloc")
	}
	if funcCallsSym(rt.Func("runtime.NoSplitCallsAlloc"), "runtime.noSplitWithAlloc") {
		t.Fatal("runtime: //go:nosplit caller should inline //go:nosplit callee containing OpAlloc")
	}
	if funcCallsSym(rt.Func("runtime.NormalCallsPure"), "runtime.noSplitPure") {
		t.Fatal("runtime: non-nosplit caller should still inline //go:nosplit callee without OpAlloc")
	}

	user := run("example.com/user")
	if funcCallsSym(user.Func("example.com/user.NormalCallsAlloc"), "example.com/user.noSplitWithAlloc") {
		t.Fatal("non-runtime package should not be restricted by runtime //go:nosplit OpAlloc rule")
	}
}
