package preempt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildCallIterLoopPkg(pkgPath, fnName string) *goir.Package {
	p := goir.NewPackage(pkgPath, 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64T)
	nextSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	p.NewFunc(pkgPath+".iterNext", nextSig)
	symNext := p.AddSymbol(pkgPath + ".iterNext")

	sig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder(pkgPath+"."+fnName, sig)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()

	initMem := fb.InitMem()
	iterPtr := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), initMem)
	accPhi := fb.AddPhi(bHdr, i64T, c0)
	res, m1 := fb.Block(bHdr).AddCall(mPhi, symNext, []goir.TypeID{boolT}, iterPtr)
	fb.SetBlock(bHdr, goir.If(res[0].ID(), bBody, bExit))

	accNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, accPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: m1.ID()},
		goir.PhiIncoming{Phi: accPhi, Value: accNext.ID()},
	))

	fb.SetBlock(bExit, goir.Ret(accPhi))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()
	return p
}

func buildAtomicLoadLoopPkg(pkgPath, fnName string) *goir.Package {
	p := goir.NewPackage(pkgPath, 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64T)
	sig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	fb := p.NewFuncBuilder(pkgPath+"."+fnName, sig)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()

	initMem := fb.InitMem()
	ptr := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), initMem)
	res, m1 := fb.Block(bHdr).AddMemOp(goir.OpAtomic, mPhi, 0, 0, 0, []goir.TypeID{i64T}, ptr)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, res[0].ID(), c0)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	fb.SetBlock(bBody, goir.Plain(bHdr, goir.PhiIncoming{Phi: mPhi, Value: m1.ID()}))
	fb.SetBlock(bExit, goir.Ret(res[0].ID()))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()
	return p
}

func TestPreemptSynthCounterAndBackEdgeOnlyPolls(t *testing.T) {
	t.Run("CallIterLoopUsesSynthCounter", func(t *testing.T) {
		src := buildCallIterLoopPkg("example.com/iterloop", "Walk")
		facts := buildActiveLoopPreemptFacts(src)
		work := src.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if err := work.Verify(); err != nil {
			t.Fatalf("work.Verify: %v", err)
		}
		fn := work.Func("example.com/iterloop.Walk")
		if got := countPreemptChecks(fn); got != 1 {
			t.Fatalf("OpPreemptCheck count = %d, want 1", got)
		}
		// Strided synthetic counter emits two FlagUnlikely checks:
		// (cnt & 1023) == 0 guard + rtPreemptFlag != 0 check.
		if got := countUnlikelyFlag(fn); got != 2 {
			t.Fatalf("FlagUnlikely count = %d, want 2 (strided counter + flag check):\n%s", got, fn)
		}
		sawMask := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpAnd {
					sawMask = true
				}
			}
		}
		if !sawMask {
			t.Fatalf("expected synthetic counter bitmask OpAnd in Walk:\n%s", fn)
		}
	})

	t.Run("AtomicLoopUsesBackEdgeOnly", func(t *testing.T) {
		src := buildAtomicLoadLoopPkg("example.com/atomloop", "LoadSpin")
		facts := buildActiveLoopPreemptFacts(src)
		work := src.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if err := work.Verify(); err != nil {
			t.Fatalf("work.Verify: %v", err)
		}
		fn := work.Func("example.com/atomloop.LoadSpin")
		if got := countPreemptChecks(fn); got != 1 {
			t.Fatalf("OpPreemptCheck count = %d, want 1", got)
		}
		// Back-edge-only poll guards the rtPreemptFlag check behind a bool Phi(false, true)
		// without adding a bitmask counter.
		sawBoolPhi := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpAnd {
					t.Fatalf("atomic loop must not stride poll behind OpAnd counter:\n%s", fn)
				}
				if v.Op() == goir.OpPhi && v.Type().Kind() == goir.TypeBool {
					sawBoolPhi = true
				}
			}
		}
		if !sawBoolPhi {
			t.Fatalf("expected bool back-edge guard OpPhi in LoadSpin:\n%s", fn)
		}
	})

	t.Run("CountedChanLoopKeepsIVStride", func(t *testing.T) {
		p := goir.NewPackage("example.com/chanloop", 8, 8)
		i64T := p.AddBasicType(goir.TypeInt64)
		ptrI64 := p.AddPointerType(i64T)
		boolT := p.AddBasicType(goir.TypeBool)
		uptr := p.AddBasicType(goir.TypeUnsafePtr)
		sig := p.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)

		fb := p.NewFuncBuilder("example.com/chanloop.DrainN", sig)
		b0 := fb.AddBlock()
		bHdr := fb.AddBlock()
		bBody := fb.AddBlock()
		bExit := fb.AddBlock()
		c0 := fb.AddConstInt(b0, i64T, 0)
		c1 := fb.AddConstInt(b0, i64T, 1)
		fb.SetBlock(b0, goir.Plain(bHdr))

		mPhi := fb.AddPhi(bHdr, p.MemType(), fb.InitMem())
		iPhi := fb.AddPhi(bHdr, i64T, c0)
		accPhi := fb.AddPhi(bHdr, i64T, c0)
		nVal := fb.Block(bHdr).AddOp(goir.OpLoad, i64T, mPhi, 0, 0, 0, fb.Param(1))
		cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nVal.ID())
		fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

		res, m1 := fb.Block(bBody).AddMemOp(goir.OpChanSelect, mPhi, 0, 0, 0, []goir.TypeID{i64T}, fb.Param(0))
		accNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, accPhi, res[0].ID())
		iNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
		fb.SetBlock(bBody, goir.Plain(bHdr,
			goir.PhiIncoming{Phi: mPhi, Value: m1.ID()},
			goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi, Value: accNext.ID()},
		))
		fb.SetBlock(bExit, goir.Ret(accPhi))
		p.AddFunc(fb)
		p.SetSummary(goir.ComputeSummary(p))
		p.Freeze()

		facts := buildActiveLoopPreemptFacts(p)
		work := p.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if err := work.Verify(); err != nil {
			t.Fatalf("work.Verify: %v", err)
		}
		fn := work.Func("example.com/chanloop.DrainN")
		if got := countUnlikelyFlag(fn); got != 2 {
			t.Fatalf("counted chan loop FlagUnlikely = %d, want 2 (IV stride + flag check):\n%s", got, fn)
		}
	})
}

func TestPreemptStridedLatchPlacementAndNonBlockForeignStripMine(t *testing.T) {
	buildForeignLoop := func(pkgPath string, nonBlock bool) *goir.Package {
		p := goir.NewPackage(pkgPath, 8, 8)
		i64T := p.AddBasicType(goir.TypeInt64)
		boolT := p.AddBasicType(goir.TypeBool)
		cSym := p.AddSymbol("c_noop_add")
		sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

		fb := p.NewFuncBuilder(pkgPath+".Run", sig)
		b0, bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
		m0 := fb.InitMem()
		nParam := fb.Param(0)
		c0 := fb.AddConstInt(b0, i64T, 0)
		c1 := fb.AddConstInt(b0, i64T, 1)
		fb.SetBlock(b0, goir.Plain(bHdr))

		mPhi := fb.AddPhi(bHdr, p.MemType(), m0)
		iPhi := fb.AddPhi(bHdr, i64T, c0)
		accPhi := fb.AddPhi(bHdr, i64T, c0)
		cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nParam)
		fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

		res, m1 := fb.Block(bBody).AddMemOp(goir.OpForeignCall, mPhi, 0, cSym, 0, []goir.TypeID{i64T}, accPhi)
		if nonBlock {
			fb.Value(res[0].ArgID(0)).AddFlags(goir.FlagNonBlock)
		}
		iNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
		fb.SetBlock(bBody, goir.Plain(bHdr,
			goir.PhiIncoming{Phi: mPhi, Value: m1.ID()},
			goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi, Value: res[0].ID()},
		))
		fb.SetBlock(bExit, goir.Ret(accPhi))
		p.AddFunc(fb)
		p.SetSummary(goir.ComputeSummary(p))
		p.Freeze()
		return p
	}

	t.Run("NonBlockingForeignCallIsStripMinedChunk1024", func(t *testing.T) {
		src := buildForeignLoop("example.com/ffism", true)
		facts := buildActiveLoopPreemptFacts(src)
		work := src.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if err := work.Verify(); err != nil {
			t.Fatalf("work.Verify: %v", err)
		}
		fn := work.Func("example.com/ffism.Run")
		if got := countPreemptChecks(fn); got != 1 {
			t.Fatalf("expected 1 outer OpPreemptCheck, got %d:\n%s", got, fn)
		}
		if got := len(fn.Loops()); got != 2 {
			t.Fatalf("expected //llgo:nonblocking C-call loop strip-mined into 2 loops, got %d:\n%s", got, fn)
		}
		// Verify chunk span = 1024 - 1 = 1023 appears in strip limit computation.
		sawSpan1023 := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpConstInt && v.AuxInt() == 1023 {
					sawSpan1023 = true
				}
			}
		}
		if !sawSpan1023 {
			t.Fatalf("expected chunk=1024 (stepSpan=1023) in nonblocking C-call strip-mine:\n%s", fn)
		}
	})

	t.Run("BlockingForeignCallUsesLatchBackEdgeStridedPoll", func(t *testing.T) {
		src := buildForeignLoop("example.com/ffiblk", false)
		facts := buildActiveLoopPreemptFacts(src)
		work := src.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if err := work.Verify(); err != nil {
			t.Fatalf("work.Verify: %v", err)
		}
		fn := work.Func("example.com/ffiblk.Run")
		if got := countPreemptChecks(fn); got != 1 {
			t.Fatalf("expected 1 OpPreemptCheck, got %d:\n%s", got, fn)
		}
		if got := len(fn.Loops()); got != 1 {
			t.Fatalf("blocking C-call loop must NOT be strip-mined, got %d loops:\n%s", got, fn)
		}
		// Header block must contain ONLY the loop exit compare (zero OpAnd stride mask).
		hdr := fn.Loops()[0].Header
		hb := fn.Block(hdr)
		for vi := range hb.NumValues() {
			if hb.Value(vi).Op() == goir.OpAnd {
				t.Fatalf("stridedPollIV must place stride mask on latch back-edge, not loop header:\n%s", fn)
			}
		}
		// Re-running preempt must recognize the latch poll and stay idempotent.
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("second preempt.Run: %v", err)
		}
		if got := countPreemptChecks(work.Func("example.com/ffiblk.Run")); got != 1 {
			t.Fatalf("second preempt.Run duplicated poll, got %d", got)
		}
	})
}
