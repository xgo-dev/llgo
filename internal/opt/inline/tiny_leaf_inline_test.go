package inline_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestInlineTinyLeafPastNormalCallerCap(t *testing.T) {
	p := goir.NewPackage("example.com/tinyleaf", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sigLeaf := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Tiny loop-free leaf (cost <= 20): x + 1
	fbTiny := p.NewFuncBuilder("example.com/tinyleaf.TinyAdd", sigLeaf)
	bt := fbTiny.NewBlock()
	c1 := bt.AddConstInt(i64, 1)
	sum := bt.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fbTiny.Param(0), c1.ID())
	bt.Set(goir.Ret(sum.ID()))
	p.AddFunc(fbTiny)

	// Non-tiny callee (cost > 20, <= 80): 25 sequential adds
	fbMed := p.NewFuncBuilder("example.com/tinyleaf.MedAdd", sigLeaf)
	bm := fbMed.NewBlock()
	cur := fbMed.Param(0)
	cm1 := bm.AddConstInt(i64, 1)
	for range 25 {
		cur = bm.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cur, cm1.ID()).ID()
	}
	bm.Set(goir.Ret(cur))
	p.AddFunc(fbMed)

	// Large caller with 80 calls to TinyAdd: all 80 must inline past normal cap 64.
	fbCallTiny := p.NewFuncBuilder("example.com/tinyleaf.CallManyTiny", sigLeaf)
	bct := fbCallTiny.NewBlock()
	mem := fbCallTiny.InitMem()
	acc := fbCallTiny.Param(0)
	tinySym := p.AddSymbol("example.com/tinyleaf.TinyAdd")
	for range 80 {
		res, nextMem := bct.AddCall(mem, tinySym, []goir.TypeID{i64}, acc)
		acc = res[0].ID()
		mem = nextMem.ID()
	}
	bct.Set(goir.Ret(acc))
	p.AddFunc(fbCallTiny)

	// Control caller with 80 calls to MedAdd: must stop at normal cap 64.
	fbCallMed := p.NewFuncBuilder("example.com/tinyleaf.CallManyMed", sigLeaf)
	bcm := fbCallMed.NewBlock()
	mem2 := fbCallMed.InitMem()
	acc2 := fbCallMed.Param(0)
	medSym := p.AddSymbol("example.com/tinyleaf.MedAdd")
	for range 80 {
		res, nextMem := bcm.AddCall(mem2, medSym, []goir.TypeID{i64}, acc2)
		acc2 = res[0].ID()
		mem2 = nextMem.ID()
	}
	bcm.Set(goir.Ret(acc2))
	p.AddFunc(fbCallMed)

	p.Freeze()
	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	countCalls := func(sym, target string) int {
		fn := work.Func(sym)
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() == goir.OpCall && v.SymName() == target {
					n++
				}
			}
		}
		return n
	}

	if got := countCalls("example.com/tinyleaf.CallManyTiny", "example.com/tinyleaf.TinyAdd"); got != 0 {
		t.Fatalf("expected all 80 tiny leaf calls inlined, got %d remaining", got)
	}
	if got := countCalls("example.com/tinyleaf.CallManyMed", "example.com/tinyleaf.MedAdd"); got == 0 {
		t.Fatal("expected non-tiny callee to respect normal 64-call cap, got 0 remaining")
	}
}
