package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/escape"
)

func TestZeroSizedOpMakeClosureIsNotAllocSiteOrSafepoint(t *testing.T) {
	pkg := goir.NewPackage("example.com/zclo", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	emptyStructT := pkg.AddStructType("example.com/zclo.Empty", nil)
	zeroArrT := pkg.AddArrayType(intT, 0)
	fnSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)

	fbTarget := pkg.NewFuncBuilder("example.com/zclo.target", fnSig)
	bt := fbTarget.NewBlock()
	c1 := bt.AddConstInt(intT, 1)
	bt.Set(goir.Ret(c1.ID()))
	pkg.AddFunc(fbTarget)
	symTarget := pkg.AddSymbol("example.com/zclo.target")

	// Non-escaping zero-sized OpMakeClosure (e.g. compared to nil, never escaping)
	// must NOT be treated as an alloc site (no FlagDStack, no FlagNoScan edit).
	fb := pkg.NewFuncBuilder("example.com/zclo.UseZero", pkg.AddFuncType([]goir.TypeID{emptyStructT, zeroArrT}, []goir.TypeID{intT}, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpMakeClosure, fb.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fb.Param(0), fb.Param(1))
	cloVal := res[0].Arg(0)
	if !goir.IsZeroAllocClosure(cloVal) {
		t.Fatal("expected IsZeroAllocClosure == true")
	}
	if goir.IsLocalSafepointValue(cloVal) {
		t.Fatal("expected zero-sized OpMakeClosure to NOT be a local safepoint")
	}
	_ = res[0]
	retOne := b0.AddConstInt(intT, 1)
	b0.Set(goir.Ret(retOne.ID()))
	pkg.AddFunc(fb)

	work := pkg.Derive()
	if err := escape.Run(work, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	fn := work.Func("example.com/zclo.UseZero")
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMakeClosure && v.HasFlag(goir.FlagDStack) {
				t.Fatalf("zero-sized OpMakeClosure must not be promoted to stack slot FlagDStack: %s", v.LongString())
			}
		}
	}
}
