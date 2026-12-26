package prove_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestProveCallNonNilAndMakeIfaceSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/callnn", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	fnT := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceT := p.AddInterfaceType("example.com/callnn.I", []goir.MethodDesc{{Name: "M", SigID: fnT}})
	anyT := p.AddInterfaceType("", nil)
	mSym := p.AddSymbol("M()()")
	helperSym := p.AddSymbol("example.com/callnn.helper")
	p.AddFunc(p.NewFuncBuilder("example.com/callnn.helper", fnT))

	// 1. Concrete OpMakeIface -> OpNilCheck eliminated and OpIfaceCall tagged FlagNonNil.
	f1Sig := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/callnn.ConcreteIfaceCall", f1Sig)
	b1 := fb1.NewBlock()
	ifc1 := b1.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, i64, fb1.Param(0))
	_, m1 := b1.AddMemOp(goir.OpNilCheck, fb1.InitMem(), 0, 0, 0, nil, ifc1.ID())
	_, _ = b1.AddMemOp(goir.OpIfaceCall, m1.ID(), 0, mSym, 0, nil, ifc1.ID())
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// 2. Interface-to-interface OpMakeIface(param) MUST NOT be treated as non-nil.
	f2Sig := p.AddFuncType([]goir.TypeID{anyT}, nil, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/callnn.I2IPotentiallyNil", f2Sig)
	b2 := fb2.NewBlock()
	ifc2 := b2.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, anyT, fb2.Param(0))
	_, _ = b2.AddMemOp(goir.OpIfaceCall, fb2.InitMem(), 0, mSym, 0, nil, ifc2.ID())
	b2.Set(goir.Ret())
	_ = p.AddFunc(fb2)

	// 3. Repeated OpIfaceCall on unguarded interface param: first unchecked, second FlagNonNil.
	f3Sig := p.AddFuncType([]goir.TypeID{ifaceT}, nil, directive.CallConvGo, false)
	fb3 := p.NewFuncBuilder("example.com/callnn.DominatedIfaceCall", f3Sig)
	b3 := fb3.NewBlock()
	_, m31 := b3.AddMemOp(goir.OpIfaceCall, fb3.InitMem(), 0, mSym, 0, nil, fb3.Param(0))
	_, _ = b3.AddMemOp(goir.OpIfaceCall, m31.ID(), 0, mSym, 0, nil, fb3.Param(0))
	b3.Set(goir.Ret())
	_ = p.AddFunc(fb3)

	// 4. OpCallIndirect on OpFuncAddr, OpMakeClosure, and branch-guarded fn != nil.
	f4Sig := p.AddFuncType([]goir.TypeID{fnT}, nil, directive.CallConvGo, false)
	fb4 := p.NewFuncBuilder("example.com/callnn.IndirectNonNil", f4Sig)
	b40 := fb4.NewBlock()
	b4T := fb4.NewBlock()
	b4F := fb4.NewBlock()
	fa := b40.AddOp(goir.OpFuncAddr, fnT, ssa.NoValue, 0, helperSym, 0)
	_, m41 := b40.AddMemOp(goir.OpCallIndirect, fb4.InitMem(), 0, 0, 0, nil, fa.ID())
	clo, m42 := b40.AddMemOp(goir.OpMakeClosure, m41.ID(), 0, helperSym, 0, []goir.TypeID{fnT})
	_, m43 := b40.AddMemOp(goir.OpCallIndirect, m42.ID(), 0, 0, 0, nil, clo[0].ID())
	nilFn := b40.AddConstNil(fnT)
	ne := b40.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fb4.Param(0), nilFn.ID())
	b40.Set(goir.If(ne.ID(), b4T.BlockID(), b4F.BlockID()))
	_, _ = b4T.AddMemOp(goir.OpCallIndirect, m43.ID(), 0, 0, 0, nil, fb4.Param(0))
	b4T.Set(goir.Ret())
	_, _ = b4F.AddMemOp(goir.OpCallIndirect, m43.ID(), 0, 0, 0, nil, fb4.Param(0))
	b4F.Set(goir.Ret())
	_ = p.AddFunc(fb4)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	// 1. ConcreteIfaceCall: 0 NilChecks, 1 FlagNonNil IfaceCall.
	fn1 := work.Func("example.com/callnn.ConcreteIfaceCall")
	if strings.Contains(fn1.String(), "NilCheck") {
		t.Fatalf("ConcreteIfaceCall should eliminate NilCheck:\n%s", fn1.String())
	}
	var c1NonNil int
	for bi := range fn1.NumBlocks() {
		b := fn1.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIfaceCall && v.HasFlag(goir.FlagNonNil) {
				c1NonNil++
			}
		}
	}
	if c1NonNil != 1 {
		t.Fatalf("ConcreteIfaceCall expected FlagNonNil on OpIfaceCall:\n%s", fn1.String())
	}

	// 2. I2IPotentiallyNil: MUST NOT tag FlagNonNil.
	fn2 := work.Func("example.com/callnn.I2IPotentiallyNil")
	for bi := range fn2.NumBlocks() {
		b := fn2.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIfaceCall && v.HasFlag(goir.FlagNonNil) {
				t.Fatalf("I2IPotentiallyNil unsoundly tagged FlagNonNil on potentially-nil I2I conversion:\n%s", fn2.String())
			}
		}
	}

	// 3. DominatedIfaceCall: first call unchecked, second call FlagNonNil.
	fn3 := work.Func("example.com/callnn.DominatedIfaceCall")
	var f3Total, f3NonNil int
	for bi := range fn3.NumBlocks() {
		b := fn3.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIfaceCall {
				f3Total++
				if v.HasFlag(goir.FlagNonNil) {
					f3NonNil++
				}
			}
		}
	}
	if f3Total != 2 || f3NonNil != 1 {
		t.Fatalf("DominatedIfaceCall expected 1/2 FlagNonNil, got %d/%d:\n%s", f3NonNil, f3Total, fn3.String())
	}

	// 4. IndirectNonNil: 3 FlagNonNil (OpFuncAddr, OpMakeClosure, true-branch) and 1 unchecked (false-branch).
	fn4 := work.Func("example.com/callnn.IndirectNonNil")
	var f4Total, f4NonNil int
	for bi := range fn4.NumBlocks() {
		b := fn4.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCallIndirect {
				f4Total++
				if v.HasFlag(goir.FlagNonNil) {
					f4NonNil++
				}
			}
		}
	}
	if f4Total != 4 || f4NonNil != 3 {
		t.Fatalf("IndirectNonNil expected 3/4 FlagNonNil, got %d/%d:\n%s", f4NonNil, f4Total, fn4.String())
	}
}

func TestProve_ExternWeakGlobalAndFuncNotMarkedNonNil(t *testing.T) {
	pkg := goir.NewPackage("example.com/weaknn", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	ptrI32 := pkg.AddPointerType(i32T)
	fnT := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	pkg.AddGlobal(goir.Global{Sym: "weak_ext_var", TypeID: i32T, External: true, Weak: true})
	pkg.AddGlobal(goir.Global{Sym: "strong_var", TypeID: i32T})

	weakVarSym := pkg.AddSymbol("weak_ext_var")
	crossWeakVarSym := pkg.AddSymbol("cross_pkg_weak_var")
	strongVarSym := pkg.AddSymbol("strong_var")
	weakFnSym := pkg.AddSymbol("weak_ext_fn")
	crossWeakFnSym := pkg.AddSymbol("cross_pkg_weak_fn")
	strongFnSym := pkg.AddSymbol("strong_fn")

	weakDecl := pkg.NewFuncBuilder("weak_ext_fn", fnT)
	weakDecl.SetPolicy(goir.PolicyWeak)
	_ = pkg.AddFunc(weakDecl)

	strongFn := pkg.NewFuncBuilder("strong_fn", fnT)
	sb0 := strongFn.NewBlock()
	sb0.Set(goir.Ret())
	_ = pkg.AddFunc(strongFn)

	fb := pkg.NewFuncBuilder("example.com/weaknn.Check", fnT)
	b0 := fb.NewBlock()
	wVar := b0.AddOp(goir.OpGlobalAddr, ptrI32, ssa.NoValue, 0, weakVarSym, 0)
	_, m1 := b0.AddMemOp(goir.OpNilCheck, fb.InitMem(), 0, 0, 0, nil, wVar.ID())
	cwVar := b0.AddOp(goir.OpGlobalAddr, ptrI32, ssa.NoValue, 0, crossWeakVarSym, 0)
	cwVar.AddFlags(goir.FlagExternWeak)
	_, m1b := b0.AddMemOp(goir.OpNilCheck, m1.ID(), 0, 0, 0, nil, cwVar.ID())
	sVar := b0.AddOp(goir.OpGlobalAddr, ptrI32, ssa.NoValue, 0, strongVarSym, 0)
	_, m2 := b0.AddMemOp(goir.OpNilCheck, m1b.ID(), 0, 0, 0, nil, sVar.ID())
	wFn := b0.AddOp(goir.OpFuncAddr, fnT, ssa.NoValue, 0, weakFnSym, 0)
	_, m3 := b0.AddMemOp(goir.OpCallIndirect, m2.ID(), 0, 0, 0, nil, wFn.ID())
	cwFn := b0.AddOp(goir.OpFuncAddr, fnT, ssa.NoValue, 0, crossWeakFnSym, 0)
	cwFn.AddFlags(goir.FlagExternWeak)
	_, m3b := b0.AddMemOp(goir.OpCallIndirect, m3.ID(), 0, 0, 0, nil, cwFn.ID())
	sFn := b0.AddOp(goir.OpFuncAddr, fnT, ssa.NoValue, 0, strongFnSym, 0)
	_, _ = b0.AddMemOp(goir.OpCallIndirect, m3b.ID(), 0, 0, 0, nil, sFn.ID())
	b0.Set(goir.Ret())
	_ = pkg.AddFunc(fb)
	pkg.Freeze()

	work := pkg.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	fn := work.Func("example.com/weaknn.Check")
	nilChecks, nonNilCalls, weakNilCalls := 0, 0, 0
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpNilCheck {
				nilChecks++
			}
			if v.Op() == goir.OpCallIndirect {
				if v.HasFlag(goir.FlagNonNil) {
					nonNilCalls++
				} else {
					weakNilCalls++
				}
			}
		}
	}
	if nilChecks != 2 || nonNilCalls != 1 || weakNilCalls != 2 {
		t.Fatalf("expected 2 kept NilChecks (local+cross weak vars), 1 nonNilCall (strong_fn), 2 unchecked calls (local+cross weak fns), got %d/%d/%d:\n%s",
			nilChecks, nonNilCalls, weakNilCalls, fn.String())
	}
}
