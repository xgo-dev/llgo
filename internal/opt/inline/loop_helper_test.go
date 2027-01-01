package inline_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildSingleUseLoopHelperPkg(pkgPath string) *goir.Package {
	pkg := goir.NewPackage(pkgPath, 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	// Medium unexported helper (~120 cost, above DefaultMaxCost+20=100, below 240).
	helperSym := pkgPath + ".stepHelper"
	hb := pkg.NewFuncBuilder(helperSym, sig)
	hb0 := hb.NewBlock()
	acc := hb.Param(0)
	c1 := hb0.AddConstInt(i64T, 3)
	c2 := hb0.AddConstInt(i64T, 1)
	for range 60 {
		acc = hb0.AddOp(goir.OpMul, i64T, ssa.NoValue, 0, 0, 0, acc, c1.ID()).ID()
		acc = hb0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c2.ID()).ID()
	}
	hb0.Set(goir.Ret(acc))
	pkg.AddFunc(hb)

	symHelper := pkg.AddSymbol(helperSym)
	cb := pkg.NewFuncBuilder(pkgPath+".Driver", sig)
	entry := cb.NewBlock()
	hdr := cb.NewBlock()
	body := cb.NewBlock()
	exit := cb.NewBlock()
	zero := entry.AddConstInt(i64T, 0)
	one := entry.AddConstInt(i64T, 1)
	entry.Set(goir.Plain(hdr.BlockID()))

	idxPhi := hdr.AddPhi(i64T, zero.ID())
	accPhi := hdr.AddPhi(i64T, zero.ID())
	memPhi := hdr.AddPhi(pkg.MemType(), cb.InitMem())
	cond := hdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, idxPhi.ID(), cb.Param(0))
	hdr.Set(goir.If(cond.ID(), body.BlockID(), exit.BlockID()))

	res, mem1 := body.AddCall(memPhi.ID(), symHelper, []goir.TypeID{i64T}, accPhi.ID())
	nextIdx := body.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, idxPhi.ID(), one.ID())
	body.Set(goir.Plain(hdr.BlockID(),
		goir.PhiIncoming{Phi: idxPhi.ID(), Value: nextIdx.ID()},
		goir.PhiIncoming{Phi: accPhi.ID(), Value: res[0].ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: mem1.ID()},
	))
	exit.Set(goir.Ret(accPhi.ID()))
	pkg.AddFunc(cb)
	pkg.Freeze()
	return pkg
}

func loopHelperCallsSym(fn goir.Func, sym string) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == sym {
				return true
			}
		}
	}
	return false
}

func TestSingleUseLoopHelperInlining(t *testing.T) {
	const pkgPath = "example.com/loophelper"
	const helperSym = pkgPath + ".stepHelper"

	pkg := buildSingleUseLoopHelperPkg(pkgPath)
	if cost := inline.ComputeCost(pkg.Func(helperSym)); cost <= 100 || cost > 240 {
		t.Fatalf("unexpected test helper cost %d (want 101..240)", cost)
	}

	speed := pkg.Derive()
	if err := inline.Run(speed, nil, inline.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := speed.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	if loopHelperCallsSym(speed.Func(pkgPath+".Driver"), helperSym) {
		t.Fatalf("expected single-use loop helper %s to inline into Driver", helperSym)
	}

	sizeWork := pkg.Derive()
	if err := inline.Run(sizeWork, nil, inline.Options{OptimizeSize: true, Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("inline.Run(OptimizeSize): %v", err)
	}
	if !loopHelperCallsSym(sizeWork.Func(pkgPath+".Driver"), helperSym) {
		t.Fatalf("OptimizeSize must not expand medium loop helper %s", helperSym)
	}
}
