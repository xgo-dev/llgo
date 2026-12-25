package prove_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestProveGuardsFrozenAndNil(t *testing.T) {
	if err := prove.Run(nil, prove.Options{}); err == nil {
		t.Fatal("expected error on nil package")
	}
	p := goir.NewPackage("example.com/p", 8, 8)
	p.Freeze()
	if err := prove.Run(p, prove.Options{}); err == nil {
		t.Fatal("expected error on frozen package")
	}
}

func TestProveNilCheckEliminationAndPreservation(t *testing.T) {
	p := goir.NewPackage("example.com/nilchk", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)

	// 1. Alloc -> OpNilCheck eliminated; OpLoad tagged FlagNonNil.
	f1Sig := p.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/nilchk.AllocNonNil", f1Sig)
	b1 := fb1.NewBlock()
	allocRes, m1 := b1.AddMemOp(goir.OpAlloc, fb1.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b1.AddMemOp(goir.OpNilCheck, m1.ID(), 0, 0, 0, nil, allocRes[0].ID())
	ld1, _ := b1.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, allocRes[0].ID())
	b1.Set(goir.Ret(ld1[0].ID()))
	_ = p.AddFunc(fb1)

	// 2. Branch-guarded: if p != nil { NilCheck(p) -> ELIMINATED } else { NilCheck(p) -> PRESERVED }
	f2Sig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/nilchk.BranchGuarded", f2Sig)
	b20 := fb2.NewBlock()
	b2True := fb2.NewBlock()
	b2False := fb2.NewBlock()
	mem20 := fb2.InitMem()
	pArg := fb2.Param(0)
	nilPtr := b20.AddConstNil(ptrI64)
	ne := b20.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, pArg, nilPtr.ID())
	b20.Set(goir.If(ne.ID(), b2True.BlockID(), b2False.BlockID()))

	// True branch: p != nil -> NilCheck MUST be eliminated!
	_, mT1 := b2True.AddMemOp(goir.OpNilCheck, mem20, 0, 0, 0, nil, pArg)
	ldT, _ := b2True.AddMemOp(goir.OpLoad, mT1.ID(), 0, 0, 0, []goir.TypeID{i64}, pArg)
	b2True.Set(goir.Ret(ldT[0].ID()))

	// False branch: p == nil -> NilCheck MUST be preserved!
	_, mF1 := b2False.AddMemOp(goir.OpNilCheck, mem20, 0, 0, 0, nil, pArg)
	ldF, _ := b2False.AddMemOp(goir.OpLoad, mF1.ID(), 0, 0, 0, []goir.TypeID{i64}, pArg)
	b2False.Set(goir.Ret(ldF[0].ID()))
	_ = p.AddFunc(fb2)

	// 3. Repeated NilCheck on unguarded param: first PRESERVED, second ELIMINATED.
	fb3 := p.NewFuncBuilder("example.com/nilchk.DominatedRepeat", f2Sig)
	b3 := fb3.NewBlock()
	_, m31 := b3.AddMemOp(goir.OpNilCheck, fb3.InitMem(), 0, 0, 0, nil, fb3.Param(0))
	_, m32 := b3.AddMemOp(goir.OpNilCheck, m31.ID(), 0, 0, 0, nil, fb3.Param(0))
	ld3, _ := b3.AddMemOp(goir.OpLoad, m32.ID(), 0, 0, 0, []goir.TypeID{i64}, fb3.Param(0))
	b3.Set(goir.Ret(ld3[0].ID()))
	_ = p.AddFunc(fb3)

	// 4. Tuple-returning OpNilCheck (ptr, mem) after dereference -> eliminated cleanly.
	fb4 := p.NewFuncBuilder("example.com/nilchk.PostDerefTuple", f2Sig)
	b4 := fb4.NewBlock()
	ld4a, m41 := b4.AddMemOp(goir.OpLoad, fb4.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb4.Param(0))
	chkRes, m42 := b4.AddMemOp(goir.OpNilCheck, m41.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, fb4.Param(0))
	ld4b, _ := b4.AddMemOp(goir.OpLoad, m42.ID(), 0, 0, 0, []goir.TypeID{i64}, chkRes[0].ID())
	sum4 := b4.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, ld4a[0].ID(), ld4b[0].ID())
	b4.Set(goir.Ret(sum4.ID()))
	_ = p.AddFunc(fb4)

	// 5. Untouched function -> zero-cloned.
	uSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb5 := p.NewFuncBuilder("example.com/nilchk.Untouched", uSig)
	b5 := fb5.NewBlock()
	b5.Set(goir.Ret(fb5.Param(0)))
	_ = p.AddFunc(fb5)
	p.Freeze()

	var diag bytes.Buffer
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}, Debug: 1, DiagWriter: &diag}); err != nil {
		t.Fatalf("prove.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	if strings.Contains(work.Func("example.com/nilchk.AllocNonNil").String(), "NilCheck") {
		t.Fatalf("AllocNonNil should eliminate NilCheck:\n%s", work.Func("example.com/nilchk.AllocNonNil").String())
	}

	// BranchGuarded should have exactly 1 surviving NilCheck (on the false/nil branch).
	bgDump := work.Func("example.com/nilchk.BranchGuarded").String()
	if got := strings.Count(bgDump, "NilCheck"); got != 1 {
		t.Fatalf("BranchGuarded should keep exactly 1 NilCheck (false branch), got %d:\n%s", got, bgDump)
	}

	// DominatedRepeat should have exactly 1 surviving NilCheck (the first).
	drDump := work.Func("example.com/nilchk.DominatedRepeat").String()
	if got := strings.Count(drDump, "NilCheck"); got != 1 {
		t.Fatalf("DominatedRepeat should keep exactly 1 NilCheck, got %d:\n%s", got, drDump)
	}

	// PostDerefTuple should have 0 NilChecks.
	pdDump := work.Func("example.com/nilchk.PostDerefTuple").String()
	if strings.Contains(pdDump, "NilCheck") {
		t.Fatalf("PostDerefTuple should eliminate post-deref NilCheck:\n%s", pdDump)
	}

	if work.OwnsFunc(work.Func("example.com/nilchk.Untouched")) {
		t.Fatal("untouched function must remain zero-cloned")
	}
	if !strings.Contains(diag.String(), "eliminated redundant NilCheck") {
		t.Fatalf("expected prove diagnostics, got %q", diag.String())
	}
}

func TestProveBranchBoundsChecksAndPreservation(t *testing.T) {
	p := goir.NewPackage("example.com/bce", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceI64 := p.AddSliceType(i64)
	ptrI64 := p.AddPointerType(i64)

	sig := p.AddFuncType([]goir.TypeID{sliceI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Proven: if (i >= 0) && (i < len(s)) { BoundsCheck(i, len(s)) -> ELIMINATED }
	fb1 := p.NewFuncBuilder("example.com/bce.GuardedAnd", sig)
	b10 := fb1.NewBlock()
	b1In := fb1.NewBlock()
	b1Out := fb1.NewBlock()
	m10 := fb1.InitMem()
	s1, i1 := fb1.Param(0), fb1.Param(1)
	c0 := b10.AddConstInt(i64, 0)
	n1 := b10.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, s1)
	ge0 := b10.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, i1, c0.ID())
	ltN := b10.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, i1, n1.ID())
	both := b10.AddOp(goir.OpAnd, boolT, 0, 0, 0, 0, ge0.ID(), ltN.ID())
	b10.Set(goir.If(both.ID(), b1In.BlockID(), b1Out.BlockID()))

	_, m11 := b1In.AddMemOp(goir.OpBoundsCheck, m10, 0, 0, 0, nil, i1, n1.ID())
	addr1 := b1In.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, s1, i1)
	ld1, _ := b1In.AddMemOp(goir.OpLoad, m11.ID(), 0, 0, 0, []goir.TypeID{i64}, addr1.ID())
	b1In.Set(goir.Ret(ld1[0].ID()))
	b1Out.Set(goir.Ret(c0.ID()))
	_ = p.AddFunc(fb1)

	// 2. Unproven (missing i >= 0): if i < len(s) { BoundsCheck(i, len(s)) -> PRESERVED! }
	fb2 := p.NewFuncBuilder("example.com/bce.MissingNonNeg", sig)
	b20 := fb2.NewBlock()
	b2In := fb2.NewBlock()
	b2Out := fb2.NewBlock()
	m20 := fb2.InitMem()
	s2, i2 := fb2.Param(0), fb2.Param(1)
	c20 := b20.AddConstInt(i64, 0)
	n2 := b20.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, s2)
	ltN2 := b20.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, i2, n2.ID())
	b20.Set(goir.If(ltN2.ID(), b2In.BlockID(), b2Out.BlockID()))

	_, m21 := b2In.AddMemOp(goir.OpBoundsCheck, m20, 0, 0, 0, nil, i2, n2.ID())
	addr2 := b2In.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, s2, i2)
	ld2, _ := b2In.AddMemOp(goir.OpLoad, m21.ID(), 0, 0, 0, []goir.TypeID{i64}, addr2.ID())
	b2In.Set(goir.Ret(ld2[0].ID()))
	b2Out.Set(goir.Ret(c20.ID()))
	_ = p.AddFunc(fb2)

	// 3. Unproven (off-by-one): if i >= 0 && i <= len(s) { BoundsCheck -> PRESERVED! }
	fb3 := p.NewFuncBuilder("example.com/bce.OffByOne", sig)
	b30 := fb3.NewBlock()
	b3In := fb3.NewBlock()
	b3Out := fb3.NewBlock()
	m30 := fb3.InitMem()
	s3, i3 := fb3.Param(0), fb3.Param(1)
	c30 := b30.AddConstInt(i64, 0)
	n3 := b30.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, s3)
	ge30 := b30.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, i3, c30.ID())
	leN3 := b30.AddOp(goir.OpCmpLE, boolT, 0, 0, 0, 0, i3, n3.ID())
	both3 := b30.AddOp(goir.OpAnd, boolT, 0, 0, 0, 0, ge30.ID(), leN3.ID())
	b30.Set(goir.If(both3.ID(), b3In.BlockID(), b3Out.BlockID()))

	_, m31 := b3In.AddMemOp(goir.OpBoundsCheck, m30, 0, 0, 0, nil, i3, n3.ID())
	addr3 := b3In.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, s3, i3)
	ld3, _ := b3In.AddMemOp(goir.OpLoad, m31.ID(), 0, 0, 0, []goir.TypeID{i64}, addr3.ID())
	b3In.Set(goir.Ret(ld3[0].ID()))
	b3Out.Set(goir.Ret(c30.ID()))
	_ = p.AddFunc(fb3)

	// 4. SliceBoundsCheck: if 0 <= i && i <= len(s) -> SliceBoundsCheck(0, i, cap(s)) ELIMINATED!
	fb4 := p.NewFuncBuilder("example.com/bce.SliceCapTransitive", sig)
	b40 := fb4.NewBlock()
	b4In := fb4.NewBlock()
	b4Out := fb4.NewBlock()
	m40 := fb4.InitMem()
	s4, i4 := fb4.Param(0), fb4.Param(1)
	c40 := b40.AddConstInt(i64, 0)
	len4 := b40.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, s4)
	cap4 := b40.AddOp(goir.OpSliceCap, i64, 0, 0, 0, 0, s4)
	ge40 := b40.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, i4, c40.ID())
	le4 := b40.AddOp(goir.OpCmpLE, boolT, 0, 0, 0, 0, i4, len4.ID())
	both4 := b40.AddOp(goir.OpAnd, boolT, 0, 0, 0, 0, ge40.ID(), le4.ID())
	b40.Set(goir.If(both4.ID(), b4In.BlockID(), b4Out.BlockID()))

	_, _ = b4In.AddMemOp(goir.OpSliceBoundsCheck, m40, 0, 0, 0, nil, c40.ID(), i4, cap4.ID())
	b4In.Set(goir.Ret(i4))
	b4Out.Set(goir.Ret(c40.ID()))
	_ = p.AddFunc(fb4)

	// 5. Unsigned index: if u < uint64(len(s)) -> BoundsCheck(u, len) ELIMINATED!
	u64 := p.AddBasicType(goir.TypeUint64)
	uSig := p.AddFuncType([]goir.TypeID{u64, u64}, []goir.TypeID{u64}, directive.CallConvGo, false)
	fb5 := p.NewFuncBuilder("example.com/bce.UnsignedLT", uSig)
	b50 := fb5.NewBlock()
	b5In := fb5.NewBlock()
	b5Out := fb5.NewBlock()
	m50 := fb5.InitMem()
	uIdx, uLen := fb5.Param(0), fb5.Param(1)
	u0 := b50.AddConstInt(u64, 0)
	ult := b50.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, uIdx, uLen)
	b50.Set(goir.If(ult.ID(), b5In.BlockID(), b5Out.BlockID()))
	_, _ = b5In.AddMemOp(goir.OpBoundsCheck, m50, 0, 0, 0, nil, uIdx, uLen)
	b5In.Set(goir.Ret(uIdx))
	b5Out.Set(goir.Ret(u0.ID()))
	_ = p.AddFunc(fb5)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	if strings.Contains(work.Func("example.com/bce.GuardedAnd").String(), "BoundsCheck") {
		t.Fatalf("GuardedAnd should eliminate BoundsCheck:\n%s", work.Func("example.com/bce.GuardedAnd").String())
	}
	if !strings.Contains(work.Func("example.com/bce.MissingNonNeg").String(), "BoundsCheck") {
		t.Fatalf("MissingNonNeg MUST preserve BoundsCheck (signed i could be negative):\n%s", work.Func("example.com/bce.MissingNonNeg").String())
	}
	if !strings.Contains(work.Func("example.com/bce.OffByOne").String(), "BoundsCheck") {
		t.Fatalf("OffByOne MUST preserve BoundsCheck (i == len(s) is out of bounds):\n%s", work.Func("example.com/bce.OffByOne").String())
	}
	if strings.Contains(work.Func("example.com/bce.SliceCapTransitive").String(), "SliceBoundsCheck") {
		t.Fatalf("SliceCapTransitive should eliminate SliceBoundsCheck via len<=cap:\n%s", work.Func("example.com/bce.SliceCapTransitive").String())
	}
	if strings.Contains(work.Func("example.com/bce.UnsignedLT").String(), "BoundsCheck") {
		t.Fatalf("UnsignedLT should eliminate unsigned BoundsCheck:\n%s", work.Func("example.com/bce.UnsignedLT").String())
	}
}

func TestProveLoopInductionVariableBoundsCheckElimination(t *testing.T) {
	p := goir.NewPackage("example.com/loopbce", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceI64 := p.AddSliceType(i64)
	ptrI64 := p.AddPointerType(i64)

	sig := p.AddFuncType([]goir.TypeID{sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	buildAscLoop := func(sym string, startIdx int64, cmpOp goir.Op) {
		fb := p.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		bHead := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		s := fb.Param(0)
		cStart := b0.AddConstInt(i64, startIdx)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		n := b0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, s)
		b0.Set(goir.Plain(bHead.BlockID()))

		iPhi := bHead.AddPhi(i64, cStart.ID())
		sumPhi := bHead.AddPhi(i64, c0.ID())
		memPhi := bHead.AddPhi(p.MemType(), m0)
		cond := bHead.AddOp(cmpOp, boolT, 0, 0, 0, 0, iPhi.ID(), n.ID())
		bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		_, m1 := bBody.AddMemOp(goir.OpBoundsCheck, memPhi.ID(), 0, 0, 0, nil, iPhi.ID(), n.ID())
		addr := bBody.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, s, iPhi.ID())
		elem, m2 := bBody.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, addr.ID())
		sumNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, sumPhi.ID(), elem[0].ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHead.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: sumPhi.ID(), Value: sumNext.ID()},
			goir.PhiIncoming{Phi: memPhi.ID(), Value: m2.ID()},
		))

		bExit.Set(goir.Ret(sumPhi.ID()))
		_ = p.AddFunc(fb)
	}

	// 1. Proven: for i := 0; i < len(s); i++
	buildAscLoop("example.com/loopbce.SumSlice", 0, goir.OpCmpLT)
	// 2. Unproven: for i := -1; i < len(s); i++
	buildAscLoop("example.com/loopbce.NegStart", -1, goir.OpCmpLT)
	// 3. Unproven: for i := 0; i <= len(s); i++
	buildAscLoop("example.com/loopbce.OffByOneLoop", 0, goir.OpCmpLE)

	// 4. Proven descending loop: for i := len(s) - 1; i >= 0; i--
	dfb := p.NewFuncBuilder("example.com/loopbce.SumReverse", sig)
	db0 := dfb.NewBlock()
	dbHead := dfb.NewBlock()
	dbBody := dfb.NewBlock()
	dbExit := dfb.NewBlock()

	dm0 := dfb.InitMem()
	ds := dfb.Param(0)
	dc0 := db0.AddConstInt(i64, 0)
	dc1 := db0.AddConstInt(i64, 1)
	dn := db0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, ds)
	dInit := db0.AddOp(goir.OpSub, i64, 0, 0, 0, 0, dn.ID(), dc1.ID())
	db0.Set(goir.Plain(dbHead.BlockID()))

	diPhi := dbHead.AddPhi(i64, dInit.ID())
	dSumPhi := dbHead.AddPhi(i64, dc0.ID())
	dMemPhi := dbHead.AddPhi(p.MemType(), dm0)
	dCond := dbHead.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, diPhi.ID(), dc0.ID())
	dbHead.Set(goir.If(dCond.ID(), dbBody.BlockID(), dbExit.BlockID()))

	_, dm1 := dbBody.AddMemOp(goir.OpBoundsCheck, dMemPhi.ID(), 0, 0, 0, nil, diPhi.ID(), dn.ID())
	dAddr := dbBody.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, ds, diPhi.ID())
	dElem, dm2 := dbBody.AddMemOp(goir.OpLoad, dm1.ID(), 0, 0, 0, []goir.TypeID{i64}, dAddr.ID())
	dSumNext := dbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, dSumPhi.ID(), dElem[0].ID())
	diNext := dbBody.AddOp(goir.OpSub, i64, 0, 0, 0, 0, diPhi.ID(), dc1.ID())
	dbBody.Set(goir.Plain(dbHead.BlockID(),
		goir.PhiIncoming{Phi: diPhi.ID(), Value: diNext.ID()},
		goir.PhiIncoming{Phi: dSumPhi.ID(), Value: dSumNext.ID()},
		goir.PhiIncoming{Phi: dMemPhi.ID(), Value: dm2.ID()},
	))
	dbExit.Set(goir.Ret(dSumPhi.ID()))
	_ = p.AddFunc(dfb)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	sumFn := work.Func("example.com/loopbce.SumSlice")
	if strings.Contains(sumFn.String(), "BoundsCheck") {
		t.Fatalf("SumSlice loop should eliminate BoundsCheck:\n%s", sumFn.String())
	}
	// Verify IndexAddr was tagged FlagInBounds!
	foundInBounds := false
	for bi := range sumFn.NumBlocks() {
		b := sumFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIndexAddr && v.IsInBounds() {
				foundInBounds = true
			}
		}
	}
	if !foundInBounds {
		t.Fatalf("expected IndexAddr inside SumSlice loop to be tagged FlagInBounds:\n%s", sumFn.String())
	}

	if !strings.Contains(work.Func("example.com/loopbce.NegStart").String(), "BoundsCheck") {
		t.Fatalf("NegStart loop MUST preserve BoundsCheck:\n%s", work.Func("example.com/loopbce.NegStart").String())
	}
	if !strings.Contains(work.Func("example.com/loopbce.OffByOneLoop").String(), "BoundsCheck") {
		t.Fatalf("OffByOneLoop MUST preserve BoundsCheck:\n%s", work.Func("example.com/loopbce.OffByOneLoop").String())
	}
	if strings.Contains(work.Func("example.com/loopbce.SumReverse").String(), "BoundsCheck") {
		t.Fatalf("SumReverse descending loop should eliminate BoundsCheck:\n%s", work.Func("example.com/loopbce.SumReverse").String())
	}
}

func TestProveDescendingIVMinIntGuardAndIndexedRelationalChain(t *testing.T) {
	p := goir.NewPackage("example.com/provreg", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceI64 := p.AddSliceType(i64)

	// 1. Unsafe descending loop on unguarded int64 param n (could be math.MinInt64,
	//    where n - 1 wraps to math.MaxInt64): BoundsCheck(i, n) MUST be preserved!
	sigParam := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbUn := p.NewFuncBuilder("example.com/provreg.UnsafeDescMinInt", sigParam)
	ub0 := fbUn.NewBlock()
	ubHead := fbUn.NewBlock()
	ubBody := fbUn.NewBlock()
	ubExit := fbUn.NewBlock()
	um0 := fbUn.InitMem()
	un := fbUn.Param(0)
	uc0 := ub0.AddConstInt(i64, 0)
	uc1 := ub0.AddConstInt(i64, 1)
	uInit := ub0.AddOp(goir.OpSub, i64, 0, 0, 0, 0, un, uc1.ID())
	ub0.Set(goir.Plain(ubHead.BlockID()))

	uiPhi := ubHead.AddPhi(i64, uInit.ID())
	umPhi := ubHead.AddPhi(p.MemType(), um0)
	uCond := ubHead.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, uiPhi.ID(), uc0.ID())
	ubHead.Set(goir.If(uCond.ID(), ubBody.BlockID(), ubExit.BlockID()))

	_, um1 := ubBody.AddMemOp(goir.OpBoundsCheck, umPhi.ID(), 0, 0, 0, nil, uiPhi.ID(), un)
	uiNext := ubBody.AddOp(goir.OpSub, i64, 0, 0, 0, 0, uiPhi.ID(), uc1.ID())
	ubBody.Set(goir.Plain(ubHead.BlockID(),
		goir.PhiIncoming{Phi: uiPhi.ID(), Value: uiNext.ID()},
		goir.PhiIncoming{Phi: umPhi.ID(), Value: um1.ID()},
	))
	ubExit.Set(goir.Ret(uiPhi.ID()))
	_ = p.AddFunc(fbUn)

	// 2. Guarded descending loop: if n > math.MinInt64 { for i := n-1; i >= 0; i-- { BoundsCheck(i, n) } }
	//    limit > MinInt64 is proven, so BoundsCheck IS eliminated!
	fbSafe := p.NewFuncBuilder("example.com/provreg.SafeDescGuarded", sigParam)
	sb0 := fbSafe.NewBlock()
	sbPre := fbSafe.NewBlock()
	sbHead := fbSafe.NewBlock()
	sbBody := fbSafe.NewBlock()
	sbExit := fbSafe.NewBlock()
	sm0 := fbSafe.InitMem()
	sn := fbSafe.Param(0)
	sc0 := sb0.AddConstInt(i64, 0)
	sc1 := sb0.AddConstInt(i64, 1)
	scMin := sb0.AddConstInt(i64, -1<<63)
	sGuard := sb0.AddOp(goir.OpCmpGT, boolT, 0, 0, 0, 0, sn, scMin.ID())
	sb0.Set(goir.If(sGuard.ID(), sbPre.BlockID(), sbExit.BlockID()))

	sInit := sbPre.AddOp(goir.OpSub, i64, 0, 0, 0, 0, sn, sc1.ID())
	sbPre.Set(goir.Plain(sbHead.BlockID()))

	siPhi := sbHead.AddPhi(i64, sInit.ID())
	smPhi := sbHead.AddPhi(p.MemType(), sm0)
	sCond := sbHead.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, siPhi.ID(), sc0.ID())
	sbHead.Set(goir.If(sCond.ID(), sbBody.BlockID(), sbExit.BlockID()))

	_, sm1 := sbBody.AddMemOp(goir.OpBoundsCheck, smPhi.ID(), 0, 0, 0, nil, siPhi.ID(), sn)
	siNext := sbBody.AddOp(goir.OpSub, i64, 0, 0, 0, 0, siPhi.ID(), sc1.ID())
	sbBody.Set(goir.Plain(sbHead.BlockID(),
		goir.PhiIncoming{Phi: siPhi.ID(), Value: siNext.ID()},
		goir.PhiIncoming{Phi: smPhi.ID(), Value: sm1.ID()},
	))
	sbExit.Set(goir.Ret(sc0.ID()))
	_ = p.AddFunc(fbSafe)

	// 3. Long transitive chain via endpoint-indexed adjacency + LIFO scope pop check:
	//    if 0 <= p0 && p0 < p1 && ... && p7 < len(s) { BoundsCheck(p0, len(s)) -> ELIMINATED }
	//    else { BoundsCheck(p0, len(s)) -> PRESERVED }
	const chainLen = 8
	params := make([]goir.TypeID, chainLen+1)
	params[0] = sliceI64
	for k := range chainLen {
		params[k+1] = i64
	}
	chainSig := p.AddFuncType(params, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbCh := p.NewFuncBuilder("example.com/provreg.LongChainAndPop", chainSig)
	ch0 := fbCh.NewBlock()
	chIn := fbCh.NewBlock()
	chOut := fbCh.NewBlock()
	chMem := fbCh.InitMem()
	chS := fbCh.Param(0)
	chLen := ch0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, chS)
	chZero := ch0.AddConstInt(i64, 0)
	cond := ch0.AddOp(goir.OpCmpGE, boolT, 0, 0, 0, 0, fbCh.Param(1), chZero.ID())
	for k := 1; k < chainLen; k++ {
		step := ch0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, fbCh.Param(k), fbCh.Param(k+1))
		cond = ch0.AddOp(goir.OpAnd, boolT, 0, 0, 0, 0, cond.ID(), step.ID())
	}
	lastStep := ch0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, fbCh.Param(chainLen), chLen.ID())
	cond = ch0.AddOp(goir.OpAnd, boolT, 0, 0, 0, 0, cond.ID(), lastStep.ID())
	ch0.Set(goir.If(cond.ID(), chIn.BlockID(), chOut.BlockID()))

	_, _ = chIn.AddMemOp(goir.OpBoundsCheck, chMem, 0, 0, 0, nil, fbCh.Param(1), chLen.ID())
	chIn.Set(goir.Ret(fbCh.Param(1)))

	_, _ = chOut.AddMemOp(goir.OpBoundsCheck, chMem, 0, 0, 0, nil, fbCh.Param(1), chLen.ID())
	chOut.Set(goir.Ret(chZero.ID()))
	_ = p.AddFunc(fbCh)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	if !strings.Contains(work.Func("example.com/provreg.UnsafeDescMinInt").String(), "BoundsCheck") {
		t.Fatalf("UnsafeDescMinInt MUST preserve BoundsCheck when limit could be math.MinInt64:\n%s",
			work.Func("example.com/provreg.UnsafeDescMinInt").String())
	}
	if strings.Contains(work.Func("example.com/provreg.SafeDescGuarded").String(), "BoundsCheck") {
		t.Fatalf("SafeDescGuarded should eliminate BoundsCheck when limit > math.MinInt64:\n%s",
			work.Func("example.com/provreg.SafeDescGuarded").String())
	}
	chDump := work.Func("example.com/provreg.LongChainAndPop").String()
	if got := strings.Count(chDump, "BoundsCheck"); got != 1 {
		t.Fatalf("LongChainAndPop should eliminate true-branch check and keep false-branch check (want 1, got %d):\n%s", got, chDump)
	}
}

func TestProveUint64RangeNoClampingRegression(t *testing.T) {
	p := goir.NewPackage("example.com/u64reg", 8, 8)
	u64 := p.AddBasicType(goir.TypeUint64)
	uWord := p.AddBasicType(goir.TypeUint)
	uPtr := p.AddBasicType(goir.TypeUintptr)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceI64 := p.AddSliceType(i64)

	// 1. Negative: unknown uint64 u <= math.MaxInt64 MUST NOT be eliminated!
	uSig := p.AddFuncType([]goir.TypeID{u64}, []goir.TypeID{u64}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/u64reg.UnknownLEMaxInt64", uSig)
	b1 := fb1.NewBlock()
	cMaxI64 := b1.AddConstInt(u64, 1<<63-1)
	_, _ = b1.AddMemOp(goir.OpSliceBoundsCheck, fb1.InitMem(), 0, 0, 0, nil, fb1.Param(0), cMaxI64.ID())
	b1.Set(goir.Ret(fb1.Param(0)))
	_ = p.AddFunc(fb1)

	// 2. Negative: unknown uint64 u < uint64(1)<<63 MUST NOT be eliminated!
	fb2 := p.NewFuncBuilder("example.com/u64reg.UnknownLTSignBit", uSig)
	b2 := fb2.NewBlock()
	cSignBit := b2.AddConstInt(u64, -1<<63) // uint64(1) << 63
	_, _ = b2.AddMemOp(goir.OpBoundsCheck, fb2.InitMem(), 0, 0, 0, nil, fb2.Param(0), cSignBit.ID())
	b2.Set(goir.Ret(fb2.Param(0)))
	_ = p.AddFunc(fb2)

	// 3. Negative: unknown uint and uintptr <= math.MaxInt64 MUST NOT be eliminated!
	uwSig := p.AddFuncType([]goir.TypeID{uWord, uPtr}, []goir.TypeID{uWord}, directive.CallConvGo, false)
	fb3 := p.NewFuncBuilder("example.com/u64reg.UnknownUintAndUintptr", uwSig)
	b3 := fb3.NewBlock()
	cMaxUW := b3.AddConstInt(uWord, 1<<63-1)
	cMaxUP := b3.AddConstInt(uPtr, 1<<63-1)
	_, m31 := b3.AddMemOp(goir.OpSliceBoundsCheck, fb3.InitMem(), 0, 0, 0, nil, fb3.Param(0), cMaxUW.ID())
	_, _ = b3.AddMemOp(goir.OpSliceBoundsCheck, m31.ID(), 0, 0, 0, nil, fb3.Param(1), cMaxUP.ID())
	b3.Set(goir.Ret(fb3.Param(0)))
	_ = p.AddFunc(fb3)

	// 4. Negative: unknown uint64 u < len(s) unguarded MUST NOT be eliminated!
	usSig := p.AddFuncType([]goir.TypeID{sliceI64, u64}, []goir.TypeID{u64}, directive.CallConvGo, false)
	fb4 := p.NewFuncBuilder("example.com/u64reg.UnguardedUint64Len", usSig)
	b4 := fb4.NewBlock()
	n4 := b4.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, fb4.Param(0))
	_, _ = b4.AddMemOp(goir.OpBoundsCheck, fb4.InitMem(), 0, 0, 0, nil, fb4.Param(1), n4.ID())
	b4.Set(goir.Ret(fb4.Param(1)))
	_ = p.AddFunc(fb4)

	// 5. Positive: guarded if u < uint64(1)<<63 { SliceBoundsCheck(u, math.MaxInt64) } -> ELIMINATED!
	fb5 := p.NewFuncBuilder("example.com/u64reg.GuardedLTSignBit", uSig)
	b50 := fb5.NewBlock()
	b5In := fb5.NewBlock()
	b5Out := fb5.NewBlock()
	m50 := fb5.InitMem()
	u5 := fb5.Param(0)
	c50 := b50.AddConstInt(u64, 0)
	c5MaxI64 := b50.AddConstInt(u64, 1<<63-1)
	c5SignBit := b50.AddConstInt(u64, -1<<63)
	lt5 := b50.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, u5, c5SignBit.ID())
	b50.Set(goir.If(lt5.ID(), b5In.BlockID(), b5Out.BlockID()))
	_, _ = b5In.AddMemOp(goir.OpSliceBoundsCheck, m50, 0, 0, 0, nil, u5, c5MaxI64.ID())
	b5In.Set(goir.Ret(u5))
	b5Out.Set(goir.Ret(c50.ID()))
	_ = p.AddFunc(fb5)

	// 6. Positive: bitmask u & 7 < 8 and remainder u % 16 < 16 -> BOTH ELIMINATED!
	fb6 := p.NewFuncBuilder("example.com/u64reg.MaskedAndRem", uSig)
	b6 := fb6.NewBlock()
	c7 := b6.AddConstInt(u64, 7)
	c8 := b6.AddConstInt(u64, 8)
	c16 := b6.AddConstInt(u64, 16)
	masked := b6.AddOp(goir.OpAnd, u64, 0, 0, 0, 0, fb6.Param(0), c7.ID())
	_, m61 := b6.AddMemOp(goir.OpBoundsCheck, fb6.InitMem(), 0, 0, 0, nil, masked.ID(), c8.ID())
	rem := b6.AddOp(goir.OpRem, u64, 0, 0, 0, 0, fb6.Param(0), c16.ID())
	_, _ = b6.AddMemOp(goir.OpBoundsCheck, m61.ID(), 0, 0, 0, nil, rem.ID(), c16.ID())
	b6.Set(goir.Ret(rem.ID()))
	_ = p.AddFunc(fb6)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	if !strings.Contains(work.Func("example.com/u64reg.UnknownLEMaxInt64").String(), "SliceBoundsCheck") {
		t.Fatalf("unknown uint64 u <= MaxInt64 MUST NOT be eliminated:\n%s",
			work.Func("example.com/u64reg.UnknownLEMaxInt64").String())
	}
	if !strings.Contains(work.Func("example.com/u64reg.UnknownLTSignBit").String(), "BoundsCheck") {
		t.Fatalf("unknown uint64 u < 1<<63 MUST NOT be eliminated:\n%s",
			work.Func("example.com/u64reg.UnknownLTSignBit").String())
	}
	if got := strings.Count(work.Func("example.com/u64reg.UnknownUintAndUintptr").String(), "SliceBoundsCheck"); got != 2 {
		t.Fatalf("unknown uint/uintptr <= MaxInt64 MUST preserve both checks, got %d:\n%s",
			got, work.Func("example.com/u64reg.UnknownUintAndUintptr").String())
	}
	if !strings.Contains(work.Func("example.com/u64reg.UnguardedUint64Len").String(), "BoundsCheck") {
		t.Fatalf("unguarded uint64 u < len(s) MUST preserve BoundsCheck:\n%s",
			work.Func("example.com/u64reg.UnguardedUint64Len").String())
	}
	if strings.Contains(work.Func("example.com/u64reg.GuardedLTSignBit").String(), "SliceBoundsCheck") {
		t.Fatalf("guarded u < 1<<63 should prove u <= MaxInt64 and eliminate SliceBoundsCheck:\n%s",
			work.Func("example.com/u64reg.GuardedLTSignBit").String())
	}
	if strings.Contains(work.Func("example.com/u64reg.MaskedAndRem").String(), "BoundsCheck") {
		t.Fatalf("u&7 < 8 and u%%16 < 16 should eliminate both BoundsChecks:\n%s",
			work.Func("example.com/u64reg.MaskedAndRem").String())
	}
}

func TestProveTriangularLoopBoundsCheckElimination(t *testing.T) {
	p := goir.NewPackage("example.com/tri", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/tri.Nested", sig)

	// for i := 0; i < 5; i++ { for j := i + 1; j < 5; j++ { check(i, 5); check(j, 5) } }
	bEntry := fb.NewBlock()
	bOuterHdr := fb.NewBlock()
	bOuterBody := fb.NewBlock()
	bInnerHdr := fb.NewBlock()
	bInnerBody := fb.NewBlock()
	bOuterLatch := fb.NewBlock()
	bExit := fb.NewBlock()

	c0 := bEntry.AddConstInt(i64, 0)
	c1 := bEntry.AddConstInt(i64, 1)
	c5 := bEntry.AddConstInt(i64, 5)
	bEntry.Set(goir.Plain(bOuterHdr.BlockID()))

	iPhi := bOuterHdr.AddPhi(i64, c0.ID())
	mOuter := bOuterHdr.AddPhi(p.MemType(), fb.InitMem())
	iCond := bOuterHdr.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), c5.ID())
	bOuterHdr.Set(goir.If(iCond.ID(), bOuterBody.BlockID(), bExit.BlockID()))

	jInit := bOuterBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bOuterBody.Set(goir.Plain(bInnerHdr.BlockID()))

	jPhi := bInnerHdr.AddPhi(i64, jInit.ID())
	mInner := bInnerHdr.AddPhi(p.MemType(), mOuter.ID())
	jCond := bInnerHdr.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, jPhi.ID(), c5.ID())
	bInnerHdr.Set(goir.If(jCond.ID(), bInnerBody.BlockID(), bOuterLatch.BlockID()))

	_, m1 := bInnerBody.AddMemOp(goir.OpBoundsCheck, mInner.ID(), 0, 0, 0, nil, iPhi.ID(), c5.ID())
	_, m2 := bInnerBody.AddMemOp(goir.OpBoundsCheck, m1.ID(), 0, 0, 0, nil, jPhi.ID(), c5.ID())
	jNext := bInnerBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, jPhi.ID(), c1.ID())
	bInnerBody.Set(goir.Plain(bInnerHdr.BlockID(),
		goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()},
		goir.PhiIncoming{Phi: mInner.ID(), Value: m2.ID()},
	))

	iNext := bOuterLatch.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bOuterLatch.Set(goir.Plain(bOuterHdr.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: mOuter.ID(), Value: mInner.ID()},
	))

	bExit.Set(goir.Ret(iPhi.ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	if strings.Contains(work.Func("example.com/tri.Nested").String(), "BoundsCheck") {
		t.Fatalf("expected 0 remaining bounds checks in triangular loop:\n%s",
			work.Func("example.com/tri.Nested").String())
	}
}

func TestProveNonDominatingLoopInitPreservesBoundsCheck(t *testing.T) {
	p := goir.NewPackage("example.com/ndinit", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/ndinit.Loop", sig)

	// Two loop-entry edges define separate non-dominating init values before bHdr.
	bEntry, bThen, bElse, bHdr, bBody, bExit := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
	c1 := bEntry.AddConstInt(i64, 1)
	c5 := bEntry.AddConstInt(i64, 5)
	bEntry.Set(goir.If(fb.Param(1), bThen.BlockID(), bElse.BlockID()))

	initA := bThen.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fb.Param(0), c1.ID())
	bThen.Set(goir.Plain(bHdr.BlockID()))
	initB := bElse.AddOp(goir.OpSub, i64, 0, 0, 0, 0, fb.Param(0), c1.ID())
	bElse.Set(goir.Plain(bHdr.BlockID()))

	jPhi := bHdr.AddPhi(i64, initA.ID(), initB.ID())
	mPhi := bHdr.AddPhi(p.MemType(), fb.InitMem(), fb.InitMem())
	cond := bHdr.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, jPhi.ID(), c5.ID())
	bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	_, m1 := bBody.AddMemOp(goir.OpBoundsCheck, mPhi.ID(), 0, 0, 0, nil, jPhi.ID(), c5.ID())
	jNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, jPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHdr.BlockID(),
		goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: m1.ID()},
	))
	bExit.Set(goir.Ret(jPhi.ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if !strings.Contains(work.Func("example.com/ndinit.Loop").String(), "BoundsCheck") {
		t.Fatalf("non-dominating init must NOT eliminate BoundsCheck:\n%s",
			work.Func("example.com/ndinit.Loop").String())
	}
}
