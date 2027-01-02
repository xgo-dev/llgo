package opt_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildSyntheticMProfRuntimePkg(t *testing.T, includeUnmodeledRef bool) *goir.Package {
	t.Helper()
	p := goir.NewPackage("runtime", 8, 8)
	boolT := p.AddBasicType(goir.TypeBool)
	intT := p.AddBasicType(goir.TypeInt)
	uptrT := p.AddBasicType(goir.TypeUintptr)
	ptrT := p.AddBasicType(goir.TypeUnsafePtr)

	p.AddGlobal(goir.Global{Sym: "runtime.MemProfileRate", TypeID: intT})
	p.AddGlobal(goir.Global{Sym: "runtime.gcMProfBucketBoot", TypeID: intT})
	p.AddGlobal(goir.Global{Sym: "runtime.gcMProfObjBoot", TypeID: intT})
	p.AddGlobal(goir.Global{Sym: "runtime.gcMProfLock", TypeID: intT})

	addFunc := func(sym string, params, results []goir.TypeID, buildBody func(fb *goir.FuncBuilder, b0 ssa.BlockID)) {
		sig := p.AddFuncType(params, results, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(sym, sig)
		b0 := fb.AddBlock()
		fb.InitMem()
		for i := range params {
			fb.Param(i)
		}
		buildBody(fb, b0)
		p.AddFunc(fb)
	}

	// Hook functions that read gcMProf globals / MemProfileRate.
	addFunc("runtime.gcMProfEnabled", nil, []goir.TypeID{boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		c := fb.AddConstInt(b0, boolT, 1)
		fb.SetBlock(b0, goir.Ret(c))
	})
	addFunc("runtime.gcMProfDirect", nil, []goir.TypeID{boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		c := fb.AddConstInt(b0, boolT, 1)
		fb.SetBlock(b0, goir.Ret(c))
	})
	addFunc("runtime.gcMProfRate", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		addr := fb.Block(b0).AddOp(goir.OpGlobalAddr, p.AddPointerType(intT), ssa.NoValue, 0, p.InternSymbol("runtime.MemProfileRate"), 0)
		res, _ := fb.Block(b0).AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{intT}, addr.ID())
		fb.SetBlock(b0, goir.Ret(res[0].ID()))
	})
	addFunc("runtime.gcMProfCharge", []goir.TypeID{ptrT, uptrT, intT, boolT}, []goir.TypeID{boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		c := fb.AddConstInt(b0, boolT, 1)
		fb.SetBlock(b0, goir.Ret(c))
	})
	addFunc("runtime.gcMProfSample", []goir.TypeID{ptrT, ptrT, uptrT, intT, intT}, nil, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		addr := fb.Block(b0).AddOp(goir.OpGlobalAddr, p.AddPointerType(intT), ssa.NoValue, 0, p.InternSymbol("runtime.gcMProfBucketBoot"), 0)
		_, _ = fb.Block(b0).AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{intT}, addr.ID())
		fb.SetBlock(b0, goir.Ret())
	})
	addFunc("runtime.gcMProfSweep", nil, nil, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		addr := fb.Block(b0).AddOp(goir.OpGlobalAddr, p.AddPointerType(intT), ssa.NoValue, 0, p.InternSymbol("runtime.gcMProfObjBoot"), 0)
		_, _ = fb.Block(b0).AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{intT}, addr.ID())
		fb.SetBlock(b0, goir.Ret())
	})
	addFunc("runtime.gcMProfClearTLABCharged", []goir.TypeID{ptrT, intT}, nil, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret())
	})
	addFunc("runtime.gcMProfSize", []goir.TypeID{uptrT, uptrT, boolT}, []goir.TypeID{uptrT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret(fb.Param(1)))
	})
	addFunc("runtime.gcMProfTLABScale", []goir.TypeID{uptrT, intT}, []goir.TypeID{uptrT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret(fb.Param(0)))
	})
	addFunc("runtime.gcMProfInternalHelper", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		addr := fb.Block(b0).AddOp(goir.OpGlobalAddr, p.AddPointerType(intT), ssa.NoValue, 0, p.InternSymbol("runtime.gcMProfLock"), 0)
		res, _ := fb.Block(b0).AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{intT}, addr.ID())
		fb.SetBlock(b0, goir.Ret(res[0].ID()))
	})
	addFunc("runtime.rtMakePprofMemProfileRecord", []goir.TypeID{intT}, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret(fb.Param(0)))
	})
	addFunc("runtime.rtMemProfile", []goir.TypeID{ptrT, boolT}, []goir.TypeID{intT, boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		res, _ := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfInternalHelper"), []goir.TypeID{intT})
		okV := fb.AddConstInt(b0, boolT, 0)
		fb.SetBlock(b0, goir.Ret(res[0].ID(), okV))
	})
	addFunc("runtime.rtPprofMemProfileInternal", []goir.TypeID{ptrT, boolT}, []goir.TypeID{intT, boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		c := fb.AddConstInt(b0, intT, 7)
		res, _ := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.rtMakePprofMemProfileRecord"), []goir.TypeID{intT}, c)
		okV := fb.AddConstInt(b0, boolT, 0)
		fb.SetBlock(b0, goir.Ret(res[0].ID(), okV))
	})

	// Simulated gcFlushTLABBin: `charged := gcMProfEnabled() && cond; if charged { gcMProfSweep() }`
	addFunc("runtime.gcFlushTLABBin", []goir.TypeID{boolT}, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		bRHS := fb.AddBlock()
		bJoin := fb.AddBlock()
		bProf := fb.AddBlock()
		bExit := fb.AddBlock()

		enRes, m1 := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfEnabled"), []goir.TypeID{boolT})
		cFalse := fb.AddConstInt(b0, boolT, 0)
		fb.SetBlock(b0, goir.If(enRes[0].ID(), bRHS, bJoin))

		fb.SetBlock(bRHS, goir.Plain(bJoin))

		phiCharged := fb.AddPhi(bJoin, boolT, cFalse, fb.Param(0))
		cNormRet := fb.AddConstInt(bJoin, intT, 1)
		fb.SetBlock(bJoin, goir.If(phiCharged, bProf, bExit))

		_, m2 := fb.Block(bProf).AddCall(m1.ID(), p.InternSymbol("runtime.gcMProfSweep"), nil)
		cProfRet := fb.AddConstInt(bProf, intT, 99)
		fb.SetBlock(bProf, goir.Plain(bExit))

		_ = fb.AddPhi(bExit, p.MemType(), m1.ID(), m2.ID())
		phiRet := fb.AddPhi(bExit, intT, cNormRet, cProfRet)
		fb.SetBlock(bExit, goir.Ret(phiRet))
	})

	// Simulated gcAllocSlow: `if rate := gcMProfRate(); rate > 0 { gcMProfSample(...) }`
	addFunc("runtime.gcAllocSlow", []goir.TypeID{ptrT, ptrT, uptrT, boolT}, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		bProf := fb.AddBlock()
		bExit := fb.AddBlock()

		rateRes, m1 := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfRate"), []goir.TypeID{intT})
		c0 := fb.AddConstInt(b0, intT, 0)
		gt := fb.Block(b0).AddOp(goir.OpCmpGT, boolT, ssa.NoValue, 0, 0, 0, rateRes[0].ID(), c0)
		fb.SetBlock(b0, goir.If(gt.ID(), bProf, bExit))

		szRes, m2 := fb.Block(bProf).AddCall(m1.ID(), p.InternSymbol("runtime.gcMProfSize"), []goir.TypeID{uptrT}, fb.Param(2), fb.Param(2), fb.Param(3))
		_, m3 := fb.Block(bProf).AddCall(m2.ID(), p.InternSymbol("runtime.gcMProfSample"), nil, fb.Param(0), fb.Param(1), szRes[0].ID(), rateRes[0].ID(), c0)
		_ = m3
		fb.SetBlock(bProf, goir.Plain(bExit))

		cRet := fb.AddConstInt(bExit, intT, 42)
		fb.SetBlock(bExit, goir.Ret(cRet))
	})

	if includeUnmodeledRef {
		addFunc("runtime.unmodeledCaller", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
			res, _ := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfInternalHelper"), []goir.TypeID{intT})
			fb.SetBlock(b0, goir.Ret(res[0].ID()))
		})
	}

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("buildSyntheticMProfRuntimePkg VerifyAndFreeze: %v", err)
	}
	return p
}

func TestPruneMemProfileFoldsHooksDropsDeadAndPreservesFrozenParent(t *testing.T) {
	src := buildSyntheticMProfRuntimePkg(t, false)
	pruned, err := opt.Run(src, nil, opt.Options{
		DisableMemProfile: true,
		CheckIR:           true,
	})
	if err != nil {
		t.Fatalf("opt.Run(DisableMemProfile=true): %v", err)
	}

	// 1. Frozen frontend parent must stay 100% untouched.
	if src.NumGlobals() != 4 {
		t.Fatalf("frozen parent globals mutated: got %d, want 4", src.NumGlobals())
	}
	if !src.Func("runtime.gcMProfSample").IsDefined() || !src.Func("runtime.rtMakePprofMemProfileRecord").IsDefined() {
		t.Fatal("frozen parent functions were mutated")
	}

	// 2. Pruned output must retain runtime.MemProfileRate and drop all gcMProf* globals.
	if pruned.NumGlobals() != 1 || pruned.Global(0).Sym != "runtime.MemProfileRate" {
		t.Fatalf("pruned globals = %d, want only runtime.MemProfileRate", pruned.NumGlobals())
	}

	// 3. Pruned output must drop all gcMProf* functions and rtMakePprofMemProfileRecord.
	for fi := range pruned.NumFuncs() {
		sym := pruned.FuncAt(fi).Sym()
		if strings.HasPrefix(sym, "runtime.gcMProf") || sym == "runtime.rtMakePprofMemProfileRecord" {
			t.Fatalf("pruned package unexpectedly retained function %s", sym)
		}
	}

	// 4. Query entrypoints must remain stubbed to return (0, true) with zero calls.
	for _, stubSym := range []string{"runtime.rtMemProfile", "runtime.rtPprofMemProfileInternal"} {
		fn := pruned.Func(stubSym)
		if !fn.IsDefined() || fn.NumBlocks() != 1 {
			t.Fatalf("%s expected 1-block stub, got defined=%v blocks=%d", stubSym, fn.IsDefined(), fn.NumBlocks())
		}
		b0 := fn.BlockAt(0)
		if b0.Kind() != goir.BlockRet || b0.NumControls() != 2 {
			t.Fatalf("%s stub bad terminator: %v", stubSym, b0.Kind())
		}
		if fn.Value(b0.Control(0)).AuxInt() != 0 || fn.Value(b0.Control(1)).AuxInt() != 1 {
			t.Fatalf("%s stub must return (0, true)", stubSym)
		}
	}

	// 5. Caller functions must have dead profiling blocks pruned and zero gcMProf calls.
	for _, callerSym := range []string{"runtime.gcFlushTLABBin", "runtime.gcAllocSlow"} {
		fn := pruned.Func(callerSym)
		if !fn.IsDefined() {
			t.Fatalf("missing caller %s", callerSym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op().UsesAuxSym() && strings.Contains(v.SymName(), "gcMProf") {
					t.Fatalf("%s still references %s after pruning", callerSym, v.SymName())
				}
			}
		}
		if callerSym == "runtime.gcAllocSlow" && fn.NumBlocks() > 2 {
			t.Fatalf("gcAllocSlow expected dead profiling branch pruned (<=2 blocks), got %d blocks", fn.NumBlocks())
		}
		if callerSym == "runtime.gcFlushTLABBin" && fn.NumBlocks() > 3 {
			t.Fatalf("gcFlushTLABBin expected dead &&/if profiling branches pruned (<=3 blocks), got %d blocks", fn.NumBlocks())
		}
	}
}

func TestPruneMemProfileRetainsTransitiveUnmodeledRefs(t *testing.T) {
	src := buildSyntheticMProfRuntimePkg(t, true)
	pruned, err := opt.Run(src, nil, opt.Options{
		DisableMemProfile: true,
		CheckIR:           true,
	})
	if err != nil {
		t.Fatalf("opt.Run(unmodeled ref): %v", err)
	}
	if !pruned.Func("runtime.gcMProfInternalHelper").IsDefined() {
		t.Fatal("fail-safe retention dropped referenced runtime.gcMProfInternalHelper")
	}
	hasLock := false
	for i := range pruned.NumGlobals() {
		if pruned.Global(i).Sym == "runtime.gcMProfLock" {
			hasLock = true
		}
		if pruned.Global(i).Sym == "runtime.gcMProfBucketBoot" {
			t.Fatal("unreferenced runtime.gcMProfBucketBoot should still be pruned")
		}
	}
	if !hasLock {
		t.Fatal("fail-safe transitive retention dropped runtime.gcMProfLock referenced by retained helper")
	}
}

func TestPruneMemProfileOpNotPreservesIntegerBitwiseComplement(t *testing.T) {
	p := goir.NewPackage("runtime", 8, 8)
	boolT := p.AddBasicType(goir.TypeBool)
	intT := p.AddBasicType(goir.TypeInt)
	addFunc := func(sym string, params, results []goir.TypeID, build func(fb *goir.FuncBuilder, b0 ssa.BlockID)) {
		sig := p.AddFuncType(params, results, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(sym, sig)
		b0 := fb.AddBlock()
		build(fb, b0)
		p.AddFunc(fb)
	}

	// Hook definitions.
	addFunc("runtime.gcMProfEnabled", nil, []goir.TypeID{boolT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret(fb.AddConstInt(b0, boolT, 1)))
	})
	addFunc("runtime.gcMProfRate", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret(fb.AddConstInt(b0, intT, 512*1024)))
	})
	addFunc("runtime.gcMProfSample", nil, nil, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		fb.SetBlock(b0, goir.Ret())
	})

	// Integer unary bitwise complement ^gcMProfRate(): OpNot on TypeInt must NOT
	// fold as boolean negation to 1.
	addFunc("runtime.bitNotRate", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		rateVals, _ := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfRate"), []goir.TypeID{intT})
		inv := fb.Block(b0).AddOp(goir.OpNot, intT, ssa.NoValue, 0, 0, 0, rateVals[0].ID())
		fb.SetBlock(b0, goir.Ret(inv.ID()))
	})

	// Boolean logical negation !gcMProfEnabled(): OpNot on TypeBool MUST fold
	// to true and prune the unreachable profiling branch.
	addFunc("runtime.boolNotEnabled", nil, []goir.TypeID{intT}, func(fb *goir.FuncBuilder, b0 ssa.BlockID) {
		bnTrue := fb.AddBlock()
		bnFalse := fb.AddBlock()
		enVals, enMem := fb.Block(b0).AddCall(fb.InitMem(), p.InternSymbol("runtime.gcMProfEnabled"), []goir.TypeID{boolT})
		neg := fb.Block(b0).AddOp(goir.OpNot, boolT, ssa.NoValue, 0, 0, 0, enVals[0].ID())
		fb.SetBlock(b0, goir.If(neg.ID(), bnTrue, bnFalse))
		fb.SetBlock(bnTrue, goir.Ret(fb.AddConstInt(bnTrue, intT, 11)))
		_, _ = fb.Block(bnFalse).AddCall(enMem.ID(), p.InternSymbol("runtime.gcMProfSample"), nil)
		fb.SetBlock(bnFalse, goir.Ret(fb.AddConstInt(bnFalse, intT, 22)))
	})

	p.Freeze()

	pruned, err := opt.Run(p, nil, opt.Options{
		DisableMemProfile: true,
		CheckIR:           true,
	})
	if err != nil {
		t.Fatalf("opt.Run(DisableMemProfile=true): %v", err)
	}

	// Verify integer OpNot survived with operand 0 and never folded to 1.
	fnBit := pruned.Func("runtime.bitNotRate")
	if !fnBit.IsDefined() || fnBit.NumBlocks() != 1 {
		t.Fatalf("bitNotRate unexpected shape: defined=%v blocks=%d", fnBit.IsDefined(), fnBit.NumBlocks())
	}
	retVal := fnBit.Value(fnBit.BlockAt(0).Control(0))
	if retVal.Op() != goir.OpNot {
		t.Fatalf("integer ^gcMProfRate() wrongly folded to %v (auxInt=%d), want OpNot", retVal.Op(), retVal.AuxInt())
	}
	if retVal.Type().Kind() != goir.TypeInt {
		t.Fatalf("bitNotRate OpNot type = %v, want TypeInt", retVal.Type().Kind())
	}
	arg := retVal.Arg(0)
	if arg.Op() != goir.OpConstInt || arg.AuxInt() != 0 {
		t.Fatalf("bitNotRate OpNot arg = %v(%d), want OpConstInt(0)", arg.Op(), arg.AuxInt())
	}

	// Verify boolean !gcMProfEnabled() folded and pruned the dead gcMProfSample branch.
	fnBoolRes := pruned.Func("runtime.boolNotEnabled")
	if !fnBoolRes.IsDefined() || fnBoolRes.NumBlocks() != 2 {
		t.Fatalf("boolNotEnabled expected 2 surviving blocks (entry->true), got defined=%v blocks=%d", fnBoolRes.IsDefined(), fnBoolRes.NumBlocks())
	}
	if b0 := fnBoolRes.BlockAt(0); b0.Kind() != goir.BlockPlain {
		t.Fatalf("boolNotEnabled entry block kind = %v, want BlockPlain", b0.Kind())
	}
	if v := fnBoolRes.Value(fnBoolRes.BlockAt(1).Control(0)); v.Op() != goir.OpConstInt || v.AuxInt() != 11 {
		t.Fatalf("boolNotEnabled returned %v(%d), want 11", v.Op(), v.AuxInt())
	}
	if pruned.Func("runtime.gcMProfSample").IsDefined() {
		t.Fatal("dead runtime.gcMProfSample was not pruned after folding boolean !gcMProfEnabled()")
	}
}
