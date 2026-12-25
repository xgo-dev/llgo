package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerFlagUnlikelyAndPreemptCheckAttrs(t *testing.T) {
	p := goir.NewPackage("example.com/lowpreempt", 8, 8)
	u32T := p.AddBasicType(goir.TypeUint32)
	u32PtrT := p.AddPointerType(u32T)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType(nil, nil, 0, false)
	flagSym := p.InternSymbol("runtime.rtPreemptFlag")

	fb := p.NewFuncBuilder("example.com/lowpreempt.Poll", sig)
	b0 := fb.AddBlock()
	bCold := fb.AddBlock()
	bCont := fb.AddBlock()

	m0 := fb.InitMem()
	addr := fb.Block(b0).AddOp(goir.OpGlobalAddr, u32PtrT, ssa.NoValue, 0, flagSym, 0)
	val, m1 := fb.Block(b0).AddMemOp(goir.OpAtomic, m0, int64(lir.AtomicMonotonic), 0, 0, []goir.TypeID{u32T}, addr.ID())
	c0 := fb.AddConstInt(b0, u32T, 0)
	cond := fb.Block(b0).AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, val[0].ID(), c0)
	cond.AddFlags(goir.FlagUnlikely)
	fb.SetBlock(b0, goir.If(cond.ID(), bCold, bCont))

	_, m2 := fb.Block(bCold).AddMemOp(goir.OpPreemptCheck, m1.ID(), 0, 0, 0, nil)
	fb.SetBlock(bCold, goir.Plain(bCont))

	_ = fb.AddPhi(bCont, p.MemType(), m1.ID(), m2.ID())
	fb.SetBlock(bCont, goir.Ret())
	p.AddFunc(fb)
	p.Freeze()

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu, err := lower.Run(p, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/lowpreempt.Poll")
	if fn == nil {
		t.Fatal("missing lowered Poll function")
	}
	foundExpect := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.expect.i1" {
				foundExpect = true
			}
		}
	}
	if !foundExpect {
		t.Fatal("expected llvm.expect.i1 intrinsic for FlagUnlikely BlockIf condition")
	}
	decl := cgu.Func("runtime.preemptCheck")
	if decl == nil {
		t.Fatal("missing runtime.preemptCheck declaration")
	}
	if decl.Spec.Attr&(lir.AttrCold|lir.AttrNoUnwind) != lir.AttrCold|lir.AttrNoUnwind {
		t.Fatalf("runtime.preemptCheck attrs = %v, want AttrCold|AttrNoUnwind", decl.Spec.Attr)
	}
}
