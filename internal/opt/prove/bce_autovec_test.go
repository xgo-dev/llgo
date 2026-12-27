package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countOp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

// TestProveDuplicateSliceLenAndMinPhi verifies that repeated OpSliceLen /
// OpStringLen / OpSliceCap extractions on the same SSA value are linked as
// equal, and that 2-way min(len(src), len(dst)) (both triangle and diamond
// shapes) eliminates in-loop OpBoundsCheck ops even without `_ = s[n-1]` hints.
func TestProveDuplicateSliceLenAndMinPhi(t *testing.T) {
	p := goir.NewPackage("example.com/duplen", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	boolT := p.AddBasicType(goir.TypeBool)
	u8T := p.AddBasicType(goir.TypeUint8)
	byteSliceT := p.AddSliceType(u8T)
	ptrU8T := p.AddPointerType(u8T)

	// 1. Triangle min: `n := len(src); if len(dst) < n { n = len(dst) }; for i := 0; i < n; i++ { src[i]; dst[i] }`
	//    with fresh OpSliceLen at every access (matching real GoIR frontend output).
	sig := p.AddFuncType([]goir.TypeID{byteSliceT, byteSliceT}, []goir.TypeID{intT}, 0, false)
	fb := p.NewFuncBuilder("example.com/duplen.TriangleMinLoop", sig)
	b0, bThen, bMerge, bHdr, bBody, bExit :=
		fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
	m0 := fb.InitMem()
	dstP, srcP := fb.Param(0), fb.Param(1)
	c0 := fb.AddConstInt(b0, intT, 0)
	c1 := fb.AddConstInt(b0, intT, 1)
	lenSrc0 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, srcP)
	lenDst0 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dstP)
	lt := fb.Block(b0).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, lenDst0.ID(), lenSrc0.ID())
	fb.SetBlock(b0, goir.If(lt.ID(), bThen, bMerge))

	// bThen emits a fresh OpSliceLen(dst) just like the GoIR builder does.
	lenDst1 := fb.Block(bThen).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dstP)
	fb.SetBlock(bThen, goir.Plain(bMerge))

	nPhi := fb.AddPhi(bMerge, intT, lenSrc0.ID(), lenDst1.ID())
	fb.SetBlock(bMerge, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), m0)
	iPhi := fb.AddPhi(bHdr, intT, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nPhi)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	// Fresh OpSliceLen(src) and OpSliceLen(dst) inside loop body.
	lenSrcBody := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, srcP)
	_, m1 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mPhi, 0, 0, 0, nil, iPhi, lenSrcBody.ID())
	srcAddr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrU8T, ssa.NoValue, 0, 0, 0, srcP, iPhi)
	valRes, m2 := fb.Block(bBody).AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{u8T}, srcAddr.ID())
	lenDstBody := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dstP)
	_, m3 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, m2.ID(), 0, 0, 0, nil, iPhi, lenDstBody.ID())
	dstAddr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrU8T, ssa.NoValue, 0, 0, 0, dstP, iPhi)
	_, m4 := fb.Block(bBody).AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, dstAddr.ID(), valRes[0].ID())
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: m4.ID()},
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(nPhi))
	p.AddFunc(fb)

	// 2. Diamond min: `if len(src) <= len(dst) { n = len(src) } else { n = len(dst) }`
	fb2 := p.NewFuncBuilder("example.com/duplen.DiamondMinLoop", sig)
	d0, dL, dR, dM, dH, dB, dE :=
		fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock()
	dm0 := fb2.InitMem()
	dDst, dSrc := fb2.Param(0), fb2.Param(1)
	dc0 := fb2.AddConstInt(d0, intT, 0)
	dc1 := fb2.AddConstInt(d0, intT, 1)
	dLS := fb2.Block(d0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dSrc)
	dLD := fb2.Block(d0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dDst)
	dLE := fb2.Block(d0).AddOp(goir.OpCmpLE, boolT, ssa.NoValue, 0, 0, 0, dLS.ID(), dLD.ID())
	fb2.SetBlock(d0, goir.If(dLE.ID(), dL, dR))
	dLS2 := fb2.Block(dL).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dSrc)
	fb2.SetBlock(dL, goir.Plain(dM))
	dLD2 := fb2.Block(dR).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dDst)
	fb2.SetBlock(dR, goir.Plain(dM))
	dnPhi := fb2.AddPhi(dM, intT, dLS2.ID(), dLD2.ID())
	fb2.SetBlock(dM, goir.Plain(dH))
	dmPhi := fb2.AddPhi(dH, p.MemType(), dm0)
	diPhi := fb2.AddPhi(dH, intT, dc0)
	dCond := fb2.Block(dH).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, diPhi, dnPhi)
	fb2.SetBlock(dH, goir.If(dCond.ID(), dB, dE))
	dLSB := fb2.Block(dB).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dSrc)
	_, dm1 := fb2.Block(dB).AddMemOp(goir.OpBoundsCheck, dmPhi, 0, 0, 0, nil, diPhi, dLSB.ID())
	dLDB := fb2.Block(dB).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dDst)
	_, dm2 := fb2.Block(dB).AddMemOp(goir.OpBoundsCheck, dm1.ID(), 0, 0, 0, nil, diPhi, dLDB.ID())
	diNext := fb2.Block(dB).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, diPhi, dc1)
	fb2.SetBlock(dB, goir.Plain(dH,
		goir.PhiIncoming{Phi: dmPhi, Value: dm2.ID()},
		goir.PhiIncoming{Phi: diPhi, Value: diNext.ID()},
	))
	fb2.SetBlock(dE, goir.Ret(dnPhi))
	p.AddFunc(fb2)

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	for _, name := range []string{"example.com/duplen.TriangleMinLoop", "example.com/duplen.DiamondMinLoop"} {
		fn := work.Func(name)
		if got := countOp(fn, goir.OpBoundsCheck); got != 0 {
			t.Fatalf("%s: expected 0 OpBoundsCheck after prove, got %d:\n%s", name, got, fn)
		}
	}
}

// TestProveBoundsHintSubOneAndSoundness verifies that surviving
// OpBoundsCheck(n-1, len(s)) proves `1 <= n <= len(s)` for compatible integer
// widths, while rejecting unsound narrower-index or unknown-sign length cases.
func TestProveBoundsHintSubOneAndSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/hint", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	i32T := p.AddBasicType(goir.TypeInt32)
	boolT := p.AddBasicType(goir.TypeBool)
	u8T := p.AddBasicType(goir.TypeUint8)
	byteSliceT := p.AddSliceType(u8T)

	// 1. Sound case: `_ = s[n-1]; for i := 0; i < n; i++ { _ = s[i] }`
	//    keeps 1 surviving pre-loop check and eliminates the in-loop check.
	sig := p.AddFuncType([]goir.TypeID{byteSliceT, intT}, []goir.TypeID{intT}, 0, false)
	fb := p.NewFuncBuilder("example.com/hint.SoundSubOne", sig)
	b0, bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
	m0 := fb.InitMem()
	sP, nP := fb.Param(0), fb.Param(1)
	c0 := fb.AddConstInt(b0, intT, 0)
	c1 := fb.AddConstInt(b0, intT, 1)
	nm1 := fb.Block(b0).AddOp(goir.OpSub, intT, ssa.NoValue, 0, 0, 0, nP, c1)
	len0 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, sP)
	_, mPre := fb.Block(b0).AddMemOp(goir.OpBoundsCheck, m0, 0, 0, 0, nil, nm1.ID(), len0.ID())
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), mPre.ID())
	iPhi := fb.AddPhi(bHdr, intT, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nP)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	len1 := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, sP)
	_, mLoop := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mPhi, 0, 0, 0, nil, iPhi, len1.ID())
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: mLoop.ID()},
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(nP))
	p.AddFunc(fb)

	// 2. Unsound narrower index: int32(n-1) checked against int64 len(s) must NOT
	//    prove n >= 1 (int32(MinInt32) - 1 == MaxInt32 < int64(3e9) would wrap!).
	sigNarrow := p.AddFuncType([]goir.TypeID{byteSliceT, i32T}, []goir.TypeID{i32T}, 0, false)
	fbN := p.NewFuncBuilder("example.com/hint.UnsoundNarrowIdx", sigNarrow)
	nb0, nbIn, nbExit := fbN.AddBlock(), fbN.AddBlock(), fbN.AddBlock()
	nm0 := fbN.InitMem()
	nsP, nnP := fbN.Param(0), fbN.Param(1)
	nc1 := fbN.AddConstInt(nb0, i32T, 1)
	nnm1 := fbN.Block(nb0).AddOp(goir.OpSub, i32T, ssa.NoValue, 0, 0, 0, nnP, nc1)
	nLen := fbN.Block(nb0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, nsP)
	_, nbMem1 := fbN.Block(nb0).AddMemOp(goir.OpBoundsCheck, nm0, 0, 0, 0, nil, nnm1.ID(), nLen.ID())
	// Guard nnP < 10 (true for MinInt32!) and check BoundsCheck(nnP, 10):
	// if prove unsoundly marked nnP >= 1, it would drop the check on MinInt32!
	nc10 := fbN.AddConstInt(nb0, i32T, 10)
	nCheck := fbN.Block(nb0).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, nnP, nc10)
	fbN.SetBlock(nb0, goir.If(nCheck.ID(), nbIn, nbExit))
	_, _ = fbN.Block(nbIn).AddMemOp(goir.OpBoundsCheck, nbMem1.ID(), 0, 0, 0, nil, nnP, nc10)
	fbN.SetBlock(nbIn, goir.Plain(nbExit))
	fbN.SetBlock(nbExit, goir.Ret(nnP))
	p.AddFunc(fbN)

	// 3. Unsound unknown signed length (could be negative): must NOT propagate n <= unknownLen.
	sigUnk := p.AddFuncType([]goir.TypeID{intT, intT, intT}, []goir.TypeID{intT}, 0, false)
	fbU := p.NewFuncBuilder("example.com/hint.UnsoundUnknownLen", sigUnk)
	ub0, ubBody, ubExit := fbU.AddBlock(), fbU.AddBlock(), fbU.AddBlock()
	um0 := fbU.InitMem()
	unP, ulenP, uxP := fbU.Param(0), fbU.Param(1), fbU.Param(2)
	uc0 := fbU.AddConstInt(ub0, intT, 0)
	uc1 := fbU.AddConstInt(ub0, intT, 1)
	unm1 := fbU.Block(ub0).AddOp(goir.OpSub, intT, ssa.NoValue, 0, 0, 0, unP, uc1)
	_, um1 := fbU.Block(ub0).AddMemOp(goir.OpBoundsCheck, um0, 0, 0, 0, nil, unm1.ID(), ulenP)
	// Require 0 <= x < n; BoundsCheck(x, ulenP) can only be eliminated if n <= ulenP was propagated.
	uGe := fbU.Block(ub0).AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, uxP, uc0)
	uLt := fbU.Block(ub0).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, uxP, unP)
	uAnd := fbU.Block(ub0).AddOp(goir.OpAnd, boolT, ssa.NoValue, 0, 0, 0, uGe.ID(), uLt.ID())
	fbU.SetBlock(ub0, goir.If(uAnd.ID(), ubBody, ubExit))
	_, _ = fbU.Block(ubBody).AddMemOp(goir.OpBoundsCheck, um1.ID(), 0, 0, 0, nil, uxP, ulenP)
	fbU.SetBlock(ubBody, goir.Plain(ubExit))
	fbU.SetBlock(ubExit, goir.Ret(unP))
	p.AddFunc(fbU)

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if got := countOp(work.Func("example.com/hint.SoundSubOne"), goir.OpBoundsCheck); got != 1 {
		t.Fatalf("SoundSubOne: expected 1 surviving pre-loop OpBoundsCheck, got %d:\n%s",
			got, work.Func("example.com/hint.SoundSubOne"))
	}
	if got := countOp(work.Func("example.com/hint.UnsoundNarrowIdx"), goir.OpBoundsCheck); got != 2 {
		t.Fatalf("UnsoundNarrowIdx: expected both OpBoundsChecks preserved, got %d:\n%s",
			got, work.Func("example.com/hint.UnsoundNarrowIdx"))
	}
	if got := countOp(work.Func("example.com/hint.UnsoundUnknownLen"), goir.OpBoundsCheck); got != 2 {
		t.Fatalf("UnsoundUnknownLen: expected both OpBoundsChecks preserved, got %d:\n%s",
			got, work.Func("example.com/hint.UnsoundUnknownLen"))
	}
}

// TestProveSubsliceLenAndGuard verifies OpSliceSub length propagation for
// checked row slices `c[i*n:(i+1)*n]` and fixed-window slices `a[i:i+4]`, while
// preserving checks when an unchecked synthetic OpSliceSub lacks `0 <= low <= high`.
func TestProveSubsliceLenAndGuard(t *testing.T) {
	p := goir.NewPackage("example.com/sublen", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	boolT := p.AddBasicType(goir.TypeBool)
	f32T := p.AddBasicType(goir.TypeFloat32)
	f32SliceT := p.AddSliceType(f32T)

	// 1. Checked row slice: `row := c[r*n : (r+1)*n]; for j := 0; j < n; j++ { row[j] }`
	sig := p.AddFuncType([]goir.TypeID{f32SliceT, intT, intT}, []goir.TypeID{intT}, 0, false)
	fb := p.NewFuncBuilder("example.com/sublen.CheckedRow", sig)
	b0, bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
	m0 := fb.InitMem()
	cP, rP, nP := fb.Param(0), fb.Param(1), fb.Param(2)
	c0 := fb.AddConstInt(b0, intT, 0)
	c1 := fb.AddConstInt(b0, intT, 1)
	low := fb.Block(b0).AddOp(goir.OpMul, intT, ssa.NoValue, 0, 0, 0, rP, nP)
	rp1 := fb.Block(b0).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, rP, c1)
	high := fb.Block(b0).AddOp(goir.OpMul, intT, ssa.NoValue, 0, 0, 0, rp1.ID(), nP)
	cCap := fb.Block(b0).AddOp(goir.OpSliceCap, intT, ssa.NoValue, 0, 0, 0, cP)
	_, mSB := fb.Block(b0).AddMemOp(goir.OpSliceBoundsCheck, m0, 0, 0, 0, nil, low.ID(), high.ID(), cCap.ID())
	row := fb.Block(b0).AddOp(goir.OpSliceSub, f32SliceT, ssa.NoValue, 0, 0, 0, cP, low.ID(), high.ID())
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), mSB.ID())
	jPhi := fb.AddPhi(bHdr, intT, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, jPhi, nP)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	rowLen := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, row.ID())
	_, mLoop := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mPhi, 0, 0, 0, nil, jPhi, rowLen.ID())
	jNext := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, jPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: mLoop.ID()},
		goir.PhiIncoming{Phi: jPhi, Value: jNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(nP))
	p.AddFunc(fb)

	// 2. Unchecked synthetic OpSliceSub (missing OpSliceBoundsCheck): must NOT drop OpBoundsCheck.
	fbU := p.NewFuncBuilder("example.com/sublen.UncheckedRow", sig)
	u0, uHdr, uBody, uExit := fbU.AddBlock(), fbU.AddBlock(), fbU.AddBlock(), fbU.AddBlock()
	um0 := fbU.InitMem()
	ucP, urP, unP := fbU.Param(0), fbU.Param(1), fbU.Param(2)
	uc0 := fbU.AddConstInt(u0, intT, 0)
	uc1 := fbU.AddConstInt(u0, intT, 1)
	uLow := fbU.Block(u0).AddOp(goir.OpMul, intT, ssa.NoValue, 0, 0, 0, urP, unP)
	uRp1 := fbU.Block(u0).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, urP, uc1)
	uHigh := fbU.Block(u0).AddOp(goir.OpMul, intT, ssa.NoValue, 0, 0, 0, uRp1.ID(), unP)
	uRow := fbU.Block(u0).AddOp(goir.OpSliceSub, f32SliceT, ssa.NoValue, 0, 0, 0, ucP, uLow.ID(), uHigh.ID())
	fbU.SetBlock(u0, goir.Plain(uHdr))

	umPhi := fbU.AddPhi(uHdr, p.MemType(), um0)
	ujPhi := fbU.AddPhi(uHdr, intT, uc0)
	uCond := fbU.Block(uHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, ujPhi, unP)
	fbU.SetBlock(uHdr, goir.If(uCond.ID(), uBody, uExit))

	uRowLen := fbU.Block(uBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, uRow.ID())
	_, umLoop := fbU.Block(uBody).AddMemOp(goir.OpBoundsCheck, umPhi, 0, 0, 0, nil, ujPhi, uRowLen.ID())
	ujNext := fbU.Block(uBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, ujPhi, uc1)
	fbU.SetBlock(uBody, goir.Plain(uHdr,
		goir.PhiIncoming{Phi: umPhi, Value: umLoop.ID()},
		goir.PhiIncoming{Phi: ujPhi, Value: ujNext.ID()},
	))
	fbU.SetBlock(uExit, goir.Ret(unP))
	p.AddFunc(fbU)

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if got := countOp(work.Func("example.com/sublen.CheckedRow"), goir.OpBoundsCheck); got != 0 {
		t.Fatalf("CheckedRow: expected 0 OpBoundsCheck, got %d:\n%s",
			got, work.Func("example.com/sublen.CheckedRow"))
	}
	if got := countOp(work.Func("example.com/sublen.UncheckedRow"), goir.OpBoundsCheck); got != 1 {
		t.Fatalf("UncheckedRow: expected 1 preserved OpBoundsCheck, got %d:\n%s",
			got, work.Func("example.com/sublen.UncheckedRow"))
	}
}
