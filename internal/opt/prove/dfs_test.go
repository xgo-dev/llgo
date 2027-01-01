package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
)

// TestProveDeepLinearDomTreeIterative verifies prove.Run handles very deep
// dominator-tree chains iteratively without exhausting fixed worker stacks.
func TestProveDeepLinearDomTreeIterative(t *testing.T) {
	const chainDepth = 250
	pkg := goir.NewPackage("example.com/deepprove", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sliceT := pkg.AddSliceType(intT)
	sig := pkg.AddFuncType([]goir.TypeID{sliceT, intT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/deepprove.Deep", sig)
	blocks := make([]goir.Block, chainDepth+2)
	for i := range blocks {
		blocks[i] = fb.NewBlock()
	}
	sParam := fb.Param(0)
	nParam := fb.Param(1)
	exitBlk := blocks[chainDepth+1]
	zero := blocks[0].AddConstInt(intT, 0)
	exitBlk.Set(goir.Ret(zero.ID()))

	m := fb.InitMem()
	for i := range chainDepth {
		b := blocks[i]
		c := b.AddConstInt(intT, int64(i))
		cmp := b.AddOp(goir.OpCmpEQ, boolT, 0, 0, 0, 0, nParam, c.ID())
		b.Set(goir.If(cmp.ID(), exitBlk.BlockID(), blocks[i+1].BlockID()))
	}
	// Final dominated block: index after proving 0 < len(s) should eliminate check.
	leaf := blocks[chainDepth]
	sLen := leaf.AddOp(goir.OpSliceLen, intT, 0, 0, 0, 0, sParam)
	okBlk := fb.NewBlock()
	lt := leaf.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, zero.ID(), sLen.ID())
	leaf.Set(goir.If(lt.ID(), okBlk.BlockID(), exitBlk.BlockID()))
	_, m2 := okBlk.AddMemOp(goir.OpBoundsCheck, m, 0, 0, 0, nil, zero.ID(), sLen.ID())
	_ = m2
	okBlk.Set(goir.Ret(zero.ID()))

	pkg.AddFunc(fb)
	if err := prove.Run(pkg, prove.Options{}); err != nil {
		t.Fatalf("prove.Run on depth-%d chain: %v", chainDepth, err)
	}
	fn := pkg.Func("example.com/deepprove.Deep")
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpBoundsCheck {
				t.Fatalf("expected redundant OpBoundsCheck at depth %d to be eliminated", chainDepth)
			}
		}
	}
}
