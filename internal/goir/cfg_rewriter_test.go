package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCFGRewriterLoopPhisAndValueRemap(t *testing.T) {
	pkg := goir.NewPackage("example.com/cfgrw", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Build a counted loop with entry -> header -> {body, exit}, body -> header.
	fb := pkg.NewFuncBuilder("example.com/cfgrw.Loop", sig)
	b0 := fb.NewBlock()
	bHdr := fb.NewBlock()
	bBody := fb.NewBlock()
	bExit := fb.NewBlock()

	m0 := fb.InitMem()
	nArg := fb.Param(0)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bHdr.BlockID()))

	iv := bHdr.AddPhi(i64, c0.ID())
	acc := bHdr.AddPhi(i64, c0.ID())
	mPhi := bHdr.AddPhi(pkg.MemType(), m0)
	cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iv.ID(), nArg)
	bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	ivNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iv.ID(), c1.ID())
	accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc.ID(), iv.ID())
	bBody.Set(goir.Plain(bHdr.BlockID(),
		goir.PhiIncoming{Phi: iv.ID(), Value: ivNext.ID()},
		goir.PhiIncoming{Phi: acc.ID(), Value: accNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: mPhi.ID()},
	))
	bExit.Set(goir.Ret(acc.ID()))
	fb.SetVars([]goir.VarDebug{{Name: "n", TypeID: i64, ArgIdx: 1, ValueID: nArg}})
	pkg.AddFunc(fb)
	pkg.Freeze()

	// Rewrite via CFGRewriter replacing c1 with constant 2.
	work := pkg.Derive()
	fn := work.Func("example.com/cfgrw.Loop")
	rw := goir.NewCFGRewriter(work, fn, nil)
	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			if v.ID() == c1.ID() {
				rw.MapValue(v.ID(), curBlk.AddConstInt(i64, 2).ID())
				continue
			}
			rw.CloneValue(curBlk.BlockID(), v)
		}
		rw.WireTerminator(oldBid, curBlk.BlockID())
	}
	rw.Finish(work, nil, "test")

	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed after CFGRewriter loop rebuild: %v", err)
	}
	rebuilt := work.Func("example.com/cfgrw.Loop")
	if rebuilt.NumBlocks() != 4 {
		t.Fatalf("expected 4 blocks, got %d", rebuilt.NumBlocks())
	}
	if rebuilt.NumVars() != 1 || rebuilt.Var(0).ValueID == ssa.NoValue {
		t.Fatalf("expected VarDebug remapped, got %d vars", rebuilt.NumVars())
	}
	if !strings.Contains(rebuilt.String(), "ConstInt <int64> [2]") {
		t.Fatalf("expected rewritten constant 2 in rebuilt func:\n%s", rebuilt.String())
	}
}

func TestCFGRewriterDeadBlockPruningAndStrictMeta(t *testing.T) {
	pkg := goir.NewPackage("example.com/prune", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/prune.F", sig)
	b0 := fb.NewBlock()
	bDead := fb.NewBlock()
	bLive := fb.NewBlock()
	bJoin := fb.NewBlock()

	_ = fb.InitMem()
	cond := fb.Param(0)
	b0.Set(goir.If(cond, bDead.BlockID(), bLive.BlockID()))

	deadC := bDead.AddConstInt(i64, 99)
	bDead.Set(goir.Plain(bJoin.BlockID()))

	liveC := bLive.AddConstInt(i64, 7)
	bLive.Set(goir.Plain(bJoin.BlockID()))

	phi := bJoin.AddPhi(i64, deadC.ID(), liveC.ID())
	bJoin.Set(goir.Ret(phi.ID()))
	fb.SetVars([]goir.VarDebug{
		{Name: "deadLocal", TypeID: i64, ValueID: deadC.ID()},
		{Name: "liveLocal", TypeID: i64, ValueID: liveC.ID()},
	})
	pkg.AddFunc(fb)
	pkg.Freeze()

	work := pkg.Derive()
	fn := work.Func("example.com/prune.F")
	// Pruned RPO omits bDead; b0 folds to edge 1 (bLive).
	prunedRPO := []ssa.BlockID{0, bLive.BlockID(), bJoin.BlockID()}
	rw := goir.NewCFGRewriter(work, fn, prunedRPO)
	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			rw.CloneValue(curBlk.BlockID(), v)
		}
		if oldBid == 0 {
			rw.WireFoldedEdge(oldBid, curBlk.BlockID(), 1)
		} else {
			rw.WireTerminator(oldBid, curBlk.BlockID())
		}
	}
	rw.Finish(work, nil, "prune")

	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze after pruning failed: %v", err)
	}
	rebuilt := work.Func("example.com/prune.F")
	if rebuilt.NumBlocks() != 3 {
		t.Fatalf("expected 3 surviving blocks, got %d", rebuilt.NumBlocks())
	}
	if rebuilt.NumVars() != 1 || rebuilt.Var(0).Name != "liveLocal" {
		t.Fatalf("expected only liveLocal VarDebug to survive, got %d vars", rebuilt.NumVars())
	}

	// Verify RemapValueStrict panics on missing live value and allows unreachable values.
	work2 := pkg.Derive()
	fn2 := work2.Func("example.com/prune.F")
	rw2 := goir.NewCFGRewriter(work2, fn2, prunedRPO)
	if got := rw2.RemapValueStrict(deadC.ID(), nil, "strict"); got != ssa.NoValue {
		t.Fatalf("expected NoValue for pruned block value, got %v", got)
	}
	var panicked string
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked, _ = r.(string)
			}
		}()
		_ = rw2.RemapValueStrict(liveC.ID(), nil, "strict")
	}()
	if !strings.Contains(panicked, "missing value remap for live value") {
		t.Fatalf("expected panic on missing live remap, got %q", panicked)
	}
}

func TestCFGRewriterLiveMemBypassAndTupleExpand(t *testing.T) {
	pkg := goir.NewPackage("example.com/livemem", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/livemem.F", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	arg := fb.Param(0)
	allocRes, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	allocID := allocRes[0].Arg(0).ID()
	ptrID := allocRes[0].ID()
	memOutID := m1.ID()
	_, m2 := b0.AddMemOp(goir.OpStore, memOutID, 0, 0, 0, nil, ptrID, arg)
	ld := b0.AddOp(goir.OpLoad, i64, m2.ID(), 0, 0, 0, ptrID)
	b0.Set(goir.Ret(ld.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	// Drop alloc+store+load using EnableLiveMem + BypassMem and map load -> arg.
	work := pkg.Derive()
	fn := work.Func("example.com/livemem.F")
	rw := goir.NewCFGRewriter(work, fn, nil)
	rw.EnableLiveMem()
	drop := map[ssa.ValueID]bool{allocID: true, ptrID: true}
	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			switch {
			case drop[vid]:
				continue
			case vid == memOutID:
				rw.BypassMem(vid, fn.Value(allocID).MemoryArg())
			case vid == m2.ID():
				rw.BypassMem(vid, v.MemoryArg())
			case vid == ld.ID():
				rw.MapValue(vid, rw.Lookup(arg))
			default:
				rw.CloneValue(curBlk.BlockID(), v)
			}
		}
		rw.WireTerminator(oldBid, curBlk.BlockID())
	}
	rw.Finish(work, func(id ssa.ValueID) bool { return drop[id] }, "livemem")

	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed after live-mem bypass: %v", err)
	}
	rebuilt := work.Func("example.com/livemem.F")
	if strings.Contains(rebuilt.String(), "Alloc") || strings.Contains(rebuilt.String(), "Store") {
		t.Fatalf("expected Alloc/Store eliminated:\n%s", rebuilt.String())
	}
}

func TestCFGRewriterTupleAndCrossPkgClone(t *testing.T) {
	srcPkg := goir.NewPackage("example.com/src", 8, 8)
	sI64 := srcPkg.AddBasicType(goir.TypeInt64)
	sSig := srcPkg.AddFuncType([]goir.TypeID{sI64}, []goir.TypeID{sI64}, directive.CallConvGo, false)
	calleeSym := srcPkg.InternSymbol("example.com/src.Leaf")
	srcPkg.AddFunc(srcPkg.NewFuncBuilder("example.com/src.Leaf", sSig))
	sfb := srcPkg.NewFuncBuilder("example.com/src.CallLeaf", sSig)
	sb0 := sfb.NewBlock()
	sRes, _ := sb0.AddCall(sfb.InitMem(), calleeSym, []goir.TypeID{sI64}, sfb.Param(0))
	sb0.Set(goir.Ret(sRes[0].ID()))
	srcPkg.AddFunc(sfb)
	srcPkg.Freeze()

	dstPkg := goir.NewPackage("example.com/dst", 8, 8)
	dI64 := dstPkg.AddBasicType(goir.TypeInt64)
	dSig := dstPkg.AddFuncType([]goir.TypeID{dI64}, []goir.TypeID{dI64}, directive.CallConvGo, false)
	dfb := dstPkg.NewFuncBuilder("example.com/dst.Cloned", dSig)
	tm := goir.NewTypeMapper(dstPkg)

	srcFn := srcPkg.Func("example.com/src.CallLeaf")
	rw := goir.NewCFGRewriterInto(dfb, srcFn, nil, ssa.NoBlock)
	opts := goir.ValueCloneOpts{
		DstPkg:    dstPkg,
		CrossPkg:  true,
		EmitCalls: true,
		MapType: func(ty goir.Type) (goir.TypeID, error) {
			return tm.MapType(ty, true, nil)
		},
	}
	for _, oldBid := range rw.RPO() {
		ob := srcFn.Block(oldBid)
		nb := rw.Block(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if elem, ok := rw.ResolveSelectN(v); ok {
				rw.MapValue(v.ID(), elem)
				continue
			}
			newID, elems, err := rw.CloneValueMapped(nb, v, opts)
			if err != nil {
				t.Fatalf("CloneValueMapped: %v", err)
			}
			if elems != nil {
				rw.MapTuple(v.ID(), elems)
			} else {
				rw.MapValue(v.ID(), newID)
			}
		}
		rw.WireTerminatorWith(oldBid, nb, goir.TermWireOpts{SkipTermLoc: true})
	}
	dstPkg.AddFunc(dfb)
	if err := dstPkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze cross-pkg clone failed: %v", err)
	}
	if !strings.Contains(dstPkg.Func("example.com/dst.Cloned").String(), "[example.com/src.Leaf]") {
		t.Fatalf("expected interned cross-pkg call symbol in cloned func:\n%s", dstPkg.Func("example.com/dst.Cloned").String())
	}
}

func TestCFGRewriterCrossFuncSpliceDoesNotCopyScopes(t *testing.T) {
	pkg := goir.NewPackage("example.com/splice", 8, 8)
	fidx := pkg.InternSrcFile("splice.go")
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Callee has one lexical scope and stamps both an instruction and block terminator with Scope 1.
	cfb := pkg.NewFuncBuilder("example.com/splice.Callee", sig)
	cfb.SetScopes([]goir.LexicalScope{{Parent: 0, Loc: goir.SrcLoc{FileIdx: fidx, Line: 10, Col: 1}}})
	cb0 := cfb.NewBlock()
	_ = cfb.InitMem()
	p := cfb.Param(0)
	c1 := cb0.AddConstInt(i64, 1)
	add := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, p, c1.ID())
	add.SetScope(1)
	cb0.Set(goir.Ret(add.ID()))
	cb0.SetTermScope(1)
	pkg.AddFunc(cfb)
	pkg.Freeze()

	// Splice Callee into Caller (which has 0 scopes) using NewCFGRewriterInto.
	work := pkg.Derive()
	callee := work.Func("example.com/splice.Callee")
	callerFB := work.NewFuncBuilder("example.com/splice.Caller", sig)
	callerEntry := callerFB.NewBlock()
	_ = callerFB.InitMem()
	callerP := callerFB.Param(0)
	srw := goir.NewCFGRewriterInto(callerFB, callee, nil, callerEntry.BlockID())
	for _, oldBid := range srw.RPO() {
		ob := callee.Block(oldBid)
		nb := srw.Block(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpParam {
				srw.MapValue(v.ID(), callerP)
				continue
			}
			if v.Op() == goir.OpInitMem {
				srw.MapValue(v.ID(), callerFB.InitMem())
				continue
			}
			srw.CloneValue(nb, v)
		}
		srw.WireTerminator(oldBid, nb)
	}
	work.AddFunc(callerFB)
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed after cross-func splice: %v", err)
	}
	caller := work.Func("example.com/splice.Caller")
	for vi := range caller.NumValues() {
		if sc := caller.Value(ssa.ValueID(vi)).Scope(); sc != 0 {
			t.Fatalf("spliced value v%d leaked callee scope %d", vi, sc)
		}
	}
	for bi := range caller.NumBlocks() {
		if sc := caller.Block(ssa.BlockID(bi)).TermScope(); sc != 0 {
			t.Fatalf("spliced block b%d leaked callee termScope %d", bi, sc)
		}
	}
}

func TestCFGRewriterRemapsTupleAndDroppedVarUpdateAnchors(t *testing.T) {
	pkg := goir.NewPackage("example.com/anchor", 8, 8)
	fidx := pkg.InternSrcFile("anchor.go")
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	calleeSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	calleeSym := pkg.InternSymbol("example.com/anchor.Callee")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/anchor.Callee", calleeSig))

	fb := pkg.NewFuncBuilder("example.com/anchor.Caller", sig)
	b0 := fb.NewBlock()
	bThen := fb.NewBlock()
	bJoin := fb.NewBlock()
	m0 := fb.InitMem()
	flag := fb.Param(0)
	x := fb.Param(1)
	callRes, callMem := b0.AddCall(m0, calleeSym, []goir.TypeID{i64}, x)
	callOpID := fb.Value(callRes[0].ID()).ArgID(0)
	deadAdd := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, callRes[0].ID())
	b0.Set(goir.If(flag, bThen.BlockID(), bJoin.BlockID()))

	bThen.Set(goir.Plain(bJoin.BlockID()))
	bJoin.Set(goir.Ret(callRes[0].ID()))
	fb.SetVars([]goir.VarDebug{{
		Name:    "x",
		TypeID:  i64,
		ArgIdx:  2,
		ValueID: x,
		Updates: []goir.VarUpdate{
			// Anchored to tuple-producing OpCall (expanded via MapTuple, like devirtualize).
			{ValueID: callRes[0].ID(), AnchorID: callOpID, AnchorBlk: ssa.NoBlock, Loc: goir.SrcLoc{FileIdx: fidx, Line: 10, Col: 2}},
			// Anchored to an instruction dropped by the rewrite pass.
			{ValueID: callRes[0].ID(), AnchorID: deadAdd.ID(), AnchorBlk: ssa.NoBlock, Loc: goir.SrcLoc{FileIdx: fidx, Line: 11, Col: 2}},
			// Anchored to the end of an empty branch block.
			{ValueID: callRes[0].ID(), AnchorID: ssa.NoValue, AnchorBlk: bThen.BlockID(), AtBlockEnd: true, Loc: goir.SrcLoc{FileIdx: fidx, Line: 12, Col: 2}},
		},
	}})
	_ = callMem
	pkg.AddFunc(fb)
	pkg.Freeze()

	work := pkg.Derive()
	fn := work.Func("example.com/anchor.Caller")
	rw := goir.NewCFGRewriter(work, fn, nil)
	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			if elem, ok := rw.ResolveSelectN(v); ok {
				rw.MapValue(v.ID(), elem)
				continue
			}
			if v.ID() == callOpID {
				res, nextMem := curBlk.AddCall(rw.Lookup(v.MemoryArg()), calleeSym, []goir.TypeID{i64}, rw.Lookup(v.ArgID(0)))
				rw.MapTuple(v.ID(), []ssa.ValueID{res[0].ID(), nextMem.ID()})
				continue
			}
			if v.ID() == deadAdd.ID() {
				// Intentionally drop deadAdd without adding it to allowMissing.
				continue
			}
			rw.CloneValue(curBlk.BlockID(), v)
		}
		rw.WireTerminator(oldBid, curBlk.BlockID())
	}
	// Strict mode must NOT panic on tuple-expanded or dropped debug anchor IDs.
	rw.Finish(work, nil, "devirtualize")
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze after tuple/dropped anchor rewrite failed: %v", err)
	}
	rebuilt := work.Func("example.com/anchor.Caller")
	if rebuilt.NumVars() != 1 || len(rebuilt.Var(0).Updates) != 3 {
		t.Fatalf("expected all 3 updates preserved across rewrite, got %+v", rebuilt.Var(0).Updates)
	}
	ups := rebuilt.Var(0).Updates
	if ups[0].AtBlockEnd || ups[0].AnchorID == ssa.NoValue {
		t.Fatalf("tuple-expanded anchor update lost: %+v", ups[0])
	}
	if ups[1].AtBlockEnd || ups[1].AnchorID == ssa.NoValue {
		t.Fatalf("dropped anchor update was not relocated to surviving neighbor: %+v", ups[1])
	}
	if !ups[2].AtBlockEnd || ups[2].AnchorID != ssa.NoValue || ups[2].AnchorBlk != rw.ExitBlock(bThen.BlockID()) {
		t.Fatalf("block-end anchor update mismatch: %+v (want blk=%v)", ups[2], rw.ExitBlock(bThen.BlockID()))
	}
}
