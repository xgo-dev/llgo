package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func firstSliceMakeHasFlag(fn goir.Func, flag goir.ValueFlags) (found bool, has bool) {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpSliceMake {
				return true, v.HasFlag(flag)
			}
		}
	}
	return false, false
}

// TestProveUninitMakeCopy verifies Stage 4 prove tags pointer-free make([]T, n)
// dominated by full-overwrite copy(dst, src) with FlagNoZero while keeping
// extra-capacity, escaping, and pointer-bearing slices zero-initialized.
func TestProveUninitMakeCopy(t *testing.T) {
	p := goir.NewPackage("example.com/uninitmc", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	boolT := p.AddBasicType(goir.TypeBool)
	u8T := p.AddBasicType(goir.TypeUint8)
	ptrIntT := p.AddPointerType(intT)
	byteSliceT := p.AddSliceType(u8T)
	ptrSliceT := p.AddSliceType(ptrIntT)
	ptrByteSliceT := p.AddPointerType(byteSliceT)

	// Positive 1: dst := make([]byte, len(src)); copy(dst, src)
	{
		sig := p.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.PosByteExact", sig)
		b0 := fb.NewBlock()
		src := fb.Param(0)
		n := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, n.ID(), n.ID())
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		b0.Set(goir.Ret(mk[0].ID()))
		p.AddFunc(fb)
	}

	// Positive 2: if len(src) >= 4096 { dst := make([]byte, 4096); copy(dst, src) }
	{
		sig := p.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.PosConstGuarded", sig)
		b0, bThen, bElse := fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
		src := fb.Param(0)
		n := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		c4096 := fb.AddConstInt(b0, intT, 4096)
		cond := fb.Block(b0).AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, n.ID(), c4096)
		fb.SetBlock(b0, goir.If(cond.ID(), bThen, bElse))

		mk, m1 := fb.Block(bThen).AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, c4096, c4096)
		_, _ = fb.Block(bThen).AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		fb.SetBlock(bThen, goir.Ret(mk[0].ID()))

		z := fb.Block(bElse).AddOp(goir.OpConstZero, byteSliceT, ssa.NoValue, 0, 0, 0)
		fb.SetBlock(bElse, goir.Ret(z.ID()))
		p.AddFunc(fb)
	}

	// Guard 1: cap > len leaves [len:cap] uncovered.
	{
		sig := p.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.GuardExtraCap", sig)
		b0 := fb.AddBlock()
		src := fb.Param(0)
		n := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		c8 := fb.AddConstInt(b0, intT, 8)
		capV := fb.Block(b0).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, n.ID(), c8)
		mk, m1 := fb.Block(b0).AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, n.ID(), capV.ID())
		_, _ = fb.Block(b0).AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		fb.SetBlock(b0, goir.Ret(mk[0].ID()))
		p.AddFunc(fb)
	}

	// Guard 2: intervening store publishes dst before copy completes.
	{
		sig := p.AddFuncType([]goir.TypeID{byteSliceT, ptrByteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.GuardInterveningStore", sig)
		b0 := fb.NewBlock()
		src, sink := fb.Param(0), fb.Param(1)
		n := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, n.ID(), n.ID())
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, sink, mk[0].ID())
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m2.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		b0.Set(goir.Ret(mk[0].ID()))
		p.AddFunc(fb)
	}

	// Guard 3: pointer-bearing element type must stay zero-initialized.
	{
		sig := p.AddFuncType([]goir.TypeID{ptrSliceT}, []goir.TypeID{ptrSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.GuardPointerElem", sig)
		b0 := fb.NewBlock()
		src := fb.Param(0)
		n := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, ptrSliceT, []goir.TypeID{ptrSliceT}, n.ID(), n.ID())
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		b0.Set(goir.Ret(mk[0].ID()))
		p.AddFunc(fb)
	}

	// Guard 4: duplicate OpSelectN[0] projection of mk must block FlagNoZero.
	{
		sig := p.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/uninitmc.GuardDupSelectN", sig)
		b0 := fb.NewBlock()
		src := fb.Param(0)
		n := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, src)
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, n.ID(), n.ID())
		_ = b0.AddOp(goir.OpSelectN, byteSliceT, ssa.NoValue, 0, 0, 0, mk[0].ArgID(0))
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), src)
		b0.Set(goir.Ret(mk[0].ID()))
		p.AddFunc(fb)
	}

	if err := p.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := prove.Run(p, prove.Options{}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := p.Verify(); err != nil {
		t.Fatalf("Verify after prove.Run: %v", err)
	}

	for _, tc := range []struct {
		sym  string
		want bool
	}{
		{"example.com/uninitmc.PosByteExact", true},
		{"example.com/uninitmc.PosConstGuarded", true},
		{"example.com/uninitmc.GuardExtraCap", false},
		{"example.com/uninitmc.GuardInterveningStore", false},
		{"example.com/uninitmc.GuardPointerElem", false},
		{"example.com/uninitmc.GuardDupSelectN", false},
	} {
		fn := p.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing func %s", tc.sym)
		}
		found, got := firstSliceMakeHasFlag(fn, goir.FlagNoZero)
		if !found || got != tc.want {
			t.Errorf("%s: OpSliceMake found=%v FlagNoZero=%v, want true/%v", tc.sym, found, got, tc.want)
		}
	}
}
