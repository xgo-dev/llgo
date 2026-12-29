package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestProveWideningConvertAndUnsignedBCE(t *testing.T) {
	p := goir.NewPackage("example.com/wbce", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	u32T := p.AddBasicType(goir.TypeUint32)
	u64T := p.AddBasicType(goir.TypeUint64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceT := p.AddSliceType(intT)

	// 1. Widening OpConvert: if uint64(idx32) < uint64(len(s)) -> BoundsCheck(idx32, len(s)) eliminated.
	sig1 := p.AddFuncType([]goir.TypeID{sliceT, u32T}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/wbce.WideGuard", sig1)
	b0, bIn, bOut := fb1.NewBlock(), fb1.NewBlock(), fb1.NewBlock()
	sLen := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, fb1.Param(0))
	uLen := b0.AddOp(goir.OpConvert, u64T, ssa.NoValue, 0, 0, u64T, sLen.ID())
	uIdx := b0.AddOp(goir.OpConvert, u64T, ssa.NoValue, 0, 0, u64T, fb1.Param(1))
	cond := b0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, uIdx.ID(), uLen.ID())
	b0.Set(goir.If(cond.ID(), bIn.BlockID(), bOut.BlockID()))

	_, m1 := bIn.AddMemOp(goir.OpBoundsCheck, fb1.InitMem(), 0, 0, 0, nil, fb1.Param(1), sLen.ID())
	_ = m1
	bIn.Set(goir.Ret(sLen.ID()))
	c0 := bOut.AddConstInt(intT, 0)
	bOut.Set(goir.Ret(c0.ID()))
	p.AddFunc(fb1)

	// 2. Unsigned const-index hint `_ = s[uint64(7)]` eliminates BoundsCheck(uint64(3), len(s)).
	sig2 := p.AddFuncType([]goir.TypeID{sliceT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/wbce.UnsignedHint", sig2)
	bh := fb2.NewBlock()
	sLen2 := bh.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, fb2.Param(0))
	c7 := bh.AddConstInt(u64T, 7)
	c3 := bh.AddConstInt(u64T, 3)
	_, mh1 := bh.AddMemOp(goir.OpBoundsCheck, fb2.InitMem(), 0, 0, 0, nil, c7.ID(), sLen2.ID())
	_, _ = bh.AddMemOp(goir.OpBoundsCheck, mh1.ID(), 0, 0, 0, nil, c3.ID(), sLen2.ID())
	bh.Set(goir.Ret(sLen2.ID()))
	p.AddFunc(fb2)

	// 3. Unsigned OpSub: if u >= 1 && u < uint64(len(s)) -> BoundsCheck(u-1, len(s)) eliminated.
	sig3 := p.AddFuncType([]goir.TypeID{sliceT, u64T}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb3 := p.NewFuncBuilder("example.com/wbce.UnsignedSub", sig3)
	bs0, bs1, bs2, bsOut := fb3.NewBlock(), fb3.NewBlock(), fb3.NewBlock(), fb3.NewBlock()
	sLen3 := bs0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, fb3.Param(0))
	uLen3 := bs0.AddOp(goir.OpConvert, u64T, ssa.NoValue, 0, 0, u64T, sLen3.ID())
	cu1 := bs0.AddConstInt(u64T, 1)
	ge1 := bs0.AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, fb3.Param(1), cu1.ID())
	bs0.Set(goir.If(ge1.ID(), bs1.BlockID(), bsOut.BlockID()))
	ltLen := bs1.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fb3.Param(1), uLen3.ID())
	bs1.Set(goir.If(ltLen.ID(), bs2.BlockID(), bsOut.BlockID()))
	uSub := bs2.AddOp(goir.OpSub, u64T, ssa.NoValue, 0, 0, 0, fb3.Param(1), cu1.ID())
	_, _ = bs2.AddMemOp(goir.OpBoundsCheck, fb3.InitMem(), 0, 0, 0, nil, uSub.ID(), sLen3.ID())
	bs2.Set(goir.Ret(sLen3.ID()))
	cz3 := bsOut.AddConstInt(intT, 0)
	bsOut.Set(goir.Ret(cz3.ID()))
	p.AddFunc(fb3)

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	countBC := func(sym string) int {
		fn := work.Func(sym)
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				if fn.Value(b.ValueID(vi)).Op() == goir.OpBoundsCheck {
					n++
				}
			}
		}
		return n
	}

	if got := countBC("example.com/wbce.WideGuard"); got != 0 {
		t.Fatalf("WideGuard: expected 0 BoundsChecks, got %d", got)
	}
	if got := countBC("example.com/wbce.UnsignedHint"); got != 1 {
		t.Fatalf("UnsignedHint: expected 1 surviving hint BoundsCheck, got %d", got)
	}
	if got := countBC("example.com/wbce.UnsignedSub"); got != 0 {
		t.Fatalf("UnsignedSub: expected 0 BoundsChecks, got %d", got)
	}
}
