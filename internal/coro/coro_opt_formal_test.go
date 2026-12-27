package coro_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"math/rand"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestCoroSingleSiteNoDeadStateLoadOrSwitch verifies that a single-site $resume
// emits zero BlockSwitch terminators, zero unreachable default blocks, and zero
// dead OpLoad instructions reading frame.State (field 2).
func TestCoroSingleSiteNoDeadStateLoadOrSwitch(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("demo.SingleSite", sig)
	b0 := fb.NewBlock()
	r, _ := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
	b0.Set(goir.Ret(r[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.SingleSite", LocalSuspend: true})
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fRes := out.Func("demo.SingleSite$resume")
	if !fRes.Valid() {
		t.Fatal("missing demo.SingleSite$resume")
	}

	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		if b.Kind() == goir.BlockSwitch {
			t.Fatalf("single-site $resume must not emit BlockSwitch (b%d):\n%s", bi, fRes.String())
		}
		if b.Kind() == goir.BlockUnreachable {
			t.Fatalf("single-site $resume must not emit unreachable default block (b%d):\n%s", bi, fRes.String())
		}
		for vi := range b.NumValues() {
			v := fRes.Value(b.ValueID(vi))
			if v.Op() == goir.OpLoad && v.NumArgs() > 0 {
				addr := v.Arg(0)
				if addr.Op() == goir.OpFieldAddr && addr.AuxInt() == 2 &&
					addr.Arg(0).Type().Kind() == goir.TypePointer &&
					addr.Arg(0).Type().Elem().Name() == "demo.SingleSite$frame" {
					t.Fatalf("single-site $resume b%d emitted dead load of frame.State (%s):\n%s",
						bi, v, fRes.String())
				}
			}
		}
	}
}

// TestCoroUnusedTupleProjectionElidesDeadLoad verifies that when a multi-return
// suspend site only consumes result 0 (leaving result 1 unused), emitChildDone
// does NOT emit a dead OpFieldAddr/OpLoad for unused tuple element 1.
func TestCoroUnusedTupleProjectionElidesDeadLoad(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("demo.UnusedOkProj", sig)
	b0 := fb.NewBlock()
	// Emit 2-result tuple (int64, bool, mem), consume ONLY result 0 (int64).
	res, _ := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64, boolT}, fb.Param(0))
	b0.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.UnusedOkProj", LocalSuspend: true})
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fRes := out.Func("demo.UnusedOkProj$resume")
	if !fRes.Valid() {
		t.Fatal("missing demo.UnusedOkProj$resume")
	}

	// Count loads of bool from the multi-ret retSlot: must be 0!
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fRes.Value(b.ValueID(vi))
			if v.Op() == goir.OpLoad && v.Type().IsTuple() && v.Type().TupleElem(0).Kind() == goir.TypeBool {
				t.Fatalf("emitChildDone emitted dead load of unused bool tuple projection %s:\n%s",
					v, fRes.String())
			}
		}
	}
}

// TestGoIRSingleValueChanRecvElidesUnusedOk verifies that lowering `return <-ch`
// (non-comma-ok channel receive) emits a 1-data-result OpChanRecv (T, mem)
// instead of widening to (T, bool, mem), keeping retSlot minimal and hasOk=false.
func TestGoIRSingleValueChanRecvElidesUnusedOk(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	const src = `package recvopt

func RecvSingle(ch chan int64) int64 {
	return <-ch
}

func RecvCommaOk(ch chan int64) (int64, bool) {
	v, ok := <-ch
	return v, ok
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "recvopt.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeUser, GoVersion: "go1.27"}).Check(
		fset, "recvopt", []*ast.File{f}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeUser,
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}

	checkRecvTupleElems := func(sym string, wantDataElems int) {
		fn := goPkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing %s", sym)
		}
		found := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() == goir.OpChanRecv {
					found++
					gotData := v.Type().NumTupleElems() - 1
					if gotData != wantDataElems {
						t.Fatalf("%s OpChanRecv data results = %d, want %d:\n%s",
							sym, gotData, wantDataElems, fn.String())
					}
				}
			}
		}
		if found != 1 {
			t.Fatalf("%s expected 1 OpChanRecv, got %d", sym, found)
		}
	}
	checkRecvTupleElems("recvopt.RecvSingle", 1)
	checkRecvTupleElems("recvopt.RecvCommaOk", 2)
}

// referenceFullCFGLiveSets computes per-suspend-site live sets using full-CFG
// ssa.BuildLiveness as an independent oracle for TestFormalCoroROILivenessEquivalence.
func referenceFullCFGLiveSets(fn goir.Func, sites []coro.SuspendSite) [][]ssa.ValueID {
	isUncond := func(op goir.Op) bool {
		switch op {
		case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
			goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
			goir.OpGlobalAddr, goir.OpFuncAddr:
			return true
		}
		return false
	}
	isTracked := func(vid ssa.ValueID) bool {
		if vid == ssa.NoValue || int(vid) >= fn.NumValues() {
			return false
		}
		v := fn.Value(vid)
		if v.Op() == goir.OpInvalid || v.IsMemory() {
			return false
		}
		t := v.Type()
		if !t.Valid() || t.IsTuple() || t.Kind() == goir.TypeVoid || t.Size() == 0 {
			return false
		}
		return !isUncond(v.Op())
	}
	lv := ssa.BuildLiveness(fn, isTracked)
	out := make([][]ssa.ValueID, len(sites))
	for si, s := range sites {
		b := fn.Block(s.Block)
		callPos := -1
		for pos := range b.NumValues() {
			if b.ValueID(pos) == s.CallValue {
				callPos = pos
				break
			}
		}
		splitEnd := callPos
		var projs []ssa.ValueID
		cv := fn.Value(s.CallValue)
		if cv.Type().IsTuple() {
			for j := callPos + 1; j < b.NumValues(); j++ {
				pv := fn.Value(b.ValueID(j))
				if pv.Op() == goir.OpSelectN && pv.ArgID(0) == s.CallValue {
					if !pv.IsMemory() {
						projs = append(projs, pv.ID())
					}
					splitEnd = j
				} else if pv.Op() != goir.OpSelectN {
					break
				}
			}
		} else if !cv.IsMemory() {
			projs = append(projs, s.CallValue)
		}

		live := bitvec.New(int32(fn.NumValues()))
		lv.ForEachLiveOut(s.Block, func(u ssa.ValueID) { live.Set(int32(u)) })
		for ci := range b.NumControls() {
			if c := b.Control(ci); isTracked(c) {
				live.Set(int32(c))
			}
		}
		for pos := b.NumValues() - 1; pos > splitEnd; pos-- {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				continue
			}
			if isTracked(vid) {
				live.Unset(int32(vid))
			}
			for ai := range v.NumArgs() {
				if a := v.ArgID(ai); isTracked(a) {
					live.Set(int32(a))
				}
			}
		}
		if isTracked(s.CallValue) {
			live.Unset(int32(s.CallValue))
		}
		for _, rp := range projs {
			if isTracked(rp) {
				live.Unset(int32(rp))
			}
		}
		var list []ssa.ValueID
		for u := live.Next(0); u >= 0; u = live.Next(u + 1) {
			list = append(list, ssa.ValueID(u))
		}
		out[si] = list
	}
	return out
}

func buildRandomLargePreSuspendPkg(seed int64, preBlocks, nSites int) (*goir.Package, *ipa.ProgramFacts, string) {
	rng := rand.New(rand.NewSource(seed))
	pkg := goir.NewPackage("roi", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sym := fmt.Sprintf("roi.Synth_%d", seed)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder(sym, sig)

	bEntry := fb.NewBlock()
	ch, x0, x1, cond := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)
	cur := bEntry
	curMem := fb.InitMem()
	pool := []ssa.ValueID{x0, x1}

	// Build a chain of pre-suspend diamond/straight blocks with many local values.
	c1 := bEntry.AddConstInt(i64, 1).ID()
	for i := range preBlocks {
		vA := cur.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, pool[rng.Intn(len(pool))], c1).ID()
		vB := cur.AddOp(goir.OpXor, i64, ssa.NoValue, 0, 0, 0, vA, pool[rng.Intn(len(pool))]).ID()
		if i%3 == 0 {
			bT, bF, bJ := fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
			cur.Set(goir.If(cond, bT.BlockID(), bF.BlockID()))
			tVal := bT.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vA, vB).ID()
			bT.Set(goir.Plain(bJ.BlockID()))
			fVal := bF.AddOp(goir.OpSub, i64, ssa.NoValue, 0, 0, 0, vA, vB).ID()
			bF.Set(goir.Plain(bJ.BlockID()))
			merged := bJ.AddPhi(i64, tVal, fVal).ID()
			pool = append(pool, merged)
			cur = bJ
		} else {
			next := fb.NewBlock()
			cur.Set(goir.Plain(next.BlockID()))
			pool = append(pool, vB)
			cur = next
		}
	}

	// Pick a few surviving values to use across 1..nSites suspend sites (including a loop).
	acc := pool[len(pool)-1]
	keep1 := pool[rng.Intn(len(pool))]
	keep2 := pool[rng.Intn(len(pool))]

	for si := range nSites {
		r, mNext := cur.AddMemOp(goir.OpChanRecv, curMem, 0, 0, 0, []goir.TypeID{i64}, ch)
		curMem = mNext.ID()
		acc = cur.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, r[0].ID()).ID()
		if si%2 == 0 {
			acc = cur.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, keep1).ID()
		}
		if si == nSites-1 && rng.Intn(2) == 0 {
			// Append a post-suspend loop with an extra suspend site.
			bHdr, bBody, bExit := fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
			cur.Set(goir.Plain(bHdr.BlockID()))
			mPhi := bHdr.AddPhi(pkg.MemType(), curMem)
			aPhi := bHdr.AddPhi(i64, acc)
			iPhi := bHdr.AddPhi(i64, bEntry.AddConstInt(i64, 0).ID())
			cmp := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), x1)
			bHdr.Set(goir.If(cmp.ID(), bBody.BlockID(), bExit.BlockID()))
			lr, lm := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
			aNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, aPhi.ID(), lr[0].ID()).ID()
			aNext = bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, aNext, keep2).ID()
			iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1).ID()
			bBody.Set(goir.Plain(bHdr.BlockID(),
				goir.PhiIncoming{Phi: mPhi.ID(), Value: lm.ID()},
				goir.PhiIncoming{Phi: aPhi.ID(), Value: aNext},
				goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext},
			))
			bExit.Set(goir.Ret(bExit.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, aPhi.ID(), keep2).ID()))
			pkg.AddFunc(fb)
			pkg.Freeze()
			return pkg, makeFacts("roi", goir.FuncSummary{Sym: sym, LocalSuspend: true}), sym
		}
		bNext := fb.NewBlock()
		cur.Set(goir.Plain(bNext.BlockID()))
		cur = bNext
	}
	cur.Set(goir.Ret(cur.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, keep2).ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()
	return pkg, makeFacts("roi", goir.FuncSummary{Sym: sym, LocalSuspend: true}), sym
}

// TestFormalCoroROILivenessEquivalence compares AnalyzeFrame's post-suspend ROI
// liveness against the full-CFG ssa.BuildLiveness oracle across 60 diverse
// randomized CFGs (large pre-suspend subgraphs, diamonds, multi-site, loops),
// asserting 100% bit-identical LiveAcross spill sets for every suspend site.
func TestFormalCoroROILivenessEquivalence(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		preBlocks := 4 + int(seed%25)
		nSites := 1 + int(seed%4)
		pkg, facts, sym := buildRandomLargePreSuspendPkg(seed, preBlocks, nSites)
		fn := pkg.Func(sym)
		rawSites, gotRaw := coro.ComputeROIRawLiveSetsForTest(pkg, fn, facts)
		if len(rawSites) == 0 {
			t.Fatalf("seed=%d expected non-empty sites", seed)
		}
		want := referenceFullCFGLiveSets(fn, rawSites)
		for si := range rawSites {
			if !slices.Equal(gotRaw[si], want[si]) {
				t.Fatalf("seed=%d site %d raw ROI LiveAcross mismatch:\n  got:  %v\n  want: %v",
					seed, si, gotRaw[si], want[si])
			}
		}
		// Also verify full pre-split compression + remat AnalyzeFrame & Lower stay sound
		// and never inflate per-site spill count beyond raw ROI liveness.
		fl, err := coro.AnalyzeFrame(pkg, fn, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("seed=%d AnalyzeFrame: %v", seed, err)
		}
		if fl == nil || len(fl.Sites) != len(rawSites) {
			t.Fatalf("seed=%d AnalyzeFrame sites=%v, want %d", seed, fl, len(rawSites))
		}
		for si, site := range fl.Sites {
			if len(site.LiveAcross) > len(want[si]) {
				t.Fatalf("seed=%d site %d post-remat spill count %d > raw %d", seed, si, len(site.LiveAcross), len(want[si]))
			}
		}
		if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
			t.Fatalf("seed=%d coro.Lower: %v", seed, err)
		}
	}
}

// BenchmarkAnalyzeFrameLargePreSuspendCFG benchmarks Stage 5 AnalyzeFrame on a
// 240-block pre-suspend CFG with 2 trailing suspend sites to measure post-suspend
// ROI liveness pruning speedup.
func BenchmarkAnalyzeFrameLargePreSuspendCFG(b *testing.B) {
	pkg, facts, sym := buildRandomLargePreSuspendPkg(42, 240, 2)
	fn := pkg.Func(sym)
	b.ResetTimer()
	for range b.N {
		fl, err := coro.AnalyzeFrame(pkg, fn, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil || fl == nil {
			b.Fatalf("AnalyzeFrame failed: %v", err)
		}
	}
}
