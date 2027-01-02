package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func countVolatileOp(fn *lir.Func, op lir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == op && v.HasFlag(lir.FlagVolatile) {
				n++
			}
		}
	}
	return n
}

func TestImplicitNilCheckExtendedPatterns(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	pkg := goir.NewPackage("example.com/nilcheckext", 8, 8)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	ptrU32 := pkg.AddPointerType(u32T)
	ptrU64 := pkg.AddPointerType(u64T)
	smallArr := pkg.AddArrayType(u32T, 8)    // 32 bytes <= 4096
	largeArr := pkg.AddArrayType(u32T, 2048) // 8192 bytes > 4096
	ptrSmallArr := pkg.AddPointerType(smallArr)
	ptrLargeArr := pkg.AddPointerType(largeArr)
	ptrRaw := pkg.AddBasicType(goir.TypeUnsafePtr)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	nonEmptyIface := pkg.AddInterfaceType("example.com/nilcheckext.Fooer", []goir.MethodDesc{
		{Name: "Foo", SigID: voidSig},
	})

	pkg.NewFunc("sync/atomic.LoadUint32", pkg.AddFuncType([]goir.TypeID{ptrU32}, []goir.TypeID{u32T}, directive.CallConvGo, false))
	pkg.NewFunc("sync/atomic.StoreUint64", pkg.AddFuncType([]goir.TypeID{ptrU64, u64T}, nil, directive.CallConvGo, false))
	symLoad32 := pkg.AddSymbol("sync/atomic.LoadUint32")
	symStore64 := pkg.AddSymbol("sync/atomic.StoreUint64")

	// 1. Bounded fixed-array dynamic index with const OpDiv (bytes.asciiSet.contains shape).
	fbSmall := pkg.NewFuncBuilder("example.com/nilcheckext.SmallArrDynIdx",
		pkg.AddFuncType([]goir.TypeID{ptrSmallArr, u8T}, []goir.TypeID{u32T}, directive.CallConvGo, false))
	sb0 := fbSmall.NewBlock()
	ncS := sb0.AddOp(goir.OpNilCheck, pkg.MemType(), fbSmall.InitMem(), 0, 0, 0, fbSmall.Param(0))
	c32 := sb0.AddConstInt(u8T, 32)
	idx := sb0.AddOp(goir.OpDiv, u8T, ssa.NoValue, 0, 0, 0, fbSmall.Param(1), c32.ID())
	addrS := sb0.AddOp(goir.OpIndexAddr, ptrU32, ssa.NoValue, 0, 0, 0, fbSmall.Param(0), idx.ID())
	valS, _ := sb0.AddMemOp(goir.OpLoad, ncS.ID(), 0, 0, 0, []goir.TypeID{u32T}, addrS.ID())
	sb0.Set(goir.Ret(valS[0].ID()))
	pkg.AddFunc(fbSmall)

	// 2. Oversized fixed-array dynamic index (> 4096 bytes) MUST retain explicit panicNil!
	fbLarge := pkg.NewFuncBuilder("example.com/nilcheckext.LargeArrDynIdx",
		pkg.AddFuncType([]goir.TypeID{ptrLargeArr, u32T}, []goir.TypeID{u32T}, directive.CallConvGo, false))
	lb0 := fbLarge.NewBlock()
	ncL := lb0.AddOp(goir.OpNilCheck, pkg.MemType(), fbLarge.InitMem(), 0, 0, 0, fbLarge.Param(0))
	addrL := lb0.AddOp(goir.OpIndexAddr, ptrU32, ssa.NoValue, 0, 0, 0, fbLarge.Param(0), fbLarge.Param(1))
	valL, _ := lb0.AddMemOp(goir.OpLoad, ncL.ID(), 0, 0, 0, []goir.TypeID{u32T}, addrL.ID())
	lb0.Set(goir.Ret(valL[0].ID()))
	pkg.AddFunc(fbLarge)

	// 3. Inline sync/atomic intrinsic calls (LoadUint32 + StoreUint64).
	fbAtomL := pkg.NewFuncBuilder("example.com/nilcheckext.AtomicLoadNil",
		pkg.AddFuncType([]goir.TypeID{ptrU32}, []goir.TypeID{u32T}, directive.CallConvGo, false))
	ab0 := fbAtomL.NewBlock()
	ncA := ab0.AddOp(goir.OpNilCheck, pkg.MemType(), fbAtomL.InitMem(), 0, 0, 0, fbAtomL.Param(0))
	aRes, _ := ab0.AddCall(ncA.ID(), symLoad32, []goir.TypeID{u32T}, fbAtomL.Param(0))
	ab0.Set(goir.Ret(aRes[0].ID()))
	pkg.AddFunc(fbAtomL)

	fbAtomS := pkg.NewFuncBuilder("example.com/nilcheckext.AtomicStoreNil",
		pkg.AddFuncType([]goir.TypeID{ptrU64, u64T}, nil, directive.CallConvGo, false))
	as0 := fbAtomS.NewBlock()
	ncAS := as0.AddOp(goir.OpNilCheck, pkg.MemType(), fbAtomS.InitMem(), 0, 0, 0, fbAtomS.Param(0))
	_, _ = as0.AddCall(ncAS.ID(), symStore64, nil, fbAtomS.Param(0), fbAtomS.Param(1))
	as0.Set(goir.Ret())
	pkg.AddFunc(fbAtomS)

	// 4. Non-empty interface OpIfaceType (missing Loc) -> OpNilCheck(OpIfaceType) (line 143).
	fileIdx := pkg.InternSrcFile("multiline_iface.go")
	fbIfc := pkg.NewFuncBuilder("example.com/nilcheckext.IfaceTypeNil",
		pkg.AddFuncType([]goir.TypeID{nonEmptyIface}, []goir.TypeID{ptrRaw}, directive.CallConvGo, false))
	ib0 := fbIfc.NewBlock()
	it := ib0.AddOp(goir.OpIfaceType, ptrRaw, ssa.NoValue, 0, 0, 0, fbIfc.Param(0))
	ifcNC := ib0.AddOp(goir.OpNilCheck, pkg.MemType(), fbIfc.InitMem(), 0, 0, 0, it.ID())
	ifcNC.SetLoc(goir.SrcLoc{FileIdx: fileIdx, Line: 143, Col: 5})
	ib0.Set(goir.Ret(it.ID()))
	pkg.AddFunc(fbIfc)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	raw := goir.ComputeSummary(pkg)
	facts := ipa.Analyze([]*goir.RawSummary{raw}, ipa.PlanOptions{EntryID: pkg.PkgPath()})
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	smallFn := cgu.Func("example.com/nilcheckext.SmallArrDynIdx")
	if countCallSym(smallFn, "runtime.panicNil") != 0 || countVolatileOp(smallFn, lir.OpLoad) == 0 {
		t.Fatalf("SmallArrDynIdx: panicNil=%d volLoad=%d, want 0 and >=1",
			countCallSym(smallFn, "runtime.panicNil"), countVolatileOp(smallFn, lir.OpLoad))
	}
	largeFn := cgu.Func("example.com/nilcheckext.LargeArrDynIdx")
	if countCallSym(largeFn, "runtime.panicNil") != 1 {
		t.Fatalf("LargeArrDynIdx (>4KiB): panicNil=%d, want 1", countCallSym(largeFn, "runtime.panicNil"))
	}
	atomLFn := cgu.Func("example.com/nilcheckext.AtomicLoadNil")
	if countCallSym(atomLFn, "runtime.panicNil") != 0 || countVolatileOp(atomLFn, lir.OpAtomicLoad) == 0 {
		t.Fatalf("AtomicLoadNil: panicNil=%d volAtomicLoad=%d, want 0 and >=1",
			countCallSym(atomLFn, "runtime.panicNil"), countVolatileOp(atomLFn, lir.OpAtomicLoad))
	}
	atomSFn := cgu.Func("example.com/nilcheckext.AtomicStoreNil")
	if countCallSym(atomSFn, "runtime.panicNil") != 0 || countVolatileOp(atomSFn, lir.OpAtomicStore) == 0 {
		t.Fatalf("AtomicStoreNil: panicNil=%d volAtomicStore=%d, want 0 and >=1",
			countCallSym(atomSFn, "runtime.panicNil"), countVolatileOp(atomSFn, lir.OpAtomicStore))
	}
	ifcFn := cgu.Func("example.com/nilcheckext.IfaceTypeNil")
	if countCallSym(ifcFn, "runtime.panicNil") != 0 || countVolatileOp(ifcFn, lir.OpLoad) == 0 {
		t.Fatalf("IfaceTypeNil: panicNil=%d volLoad=%d, want 0 and >=1",
			countCallSym(ifcFn, "runtime.panicNil"), countVolatileOp(ifcFn, lir.OpLoad))
	}
	// Verify the faulting volatile OpLoad inherited OpNilCheck's exact line 143.
	foundLine143 := false
	for bi := range ifcFn.NumBlocks() {
		b := ifcFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := ifcFn.Value(b.ValueID(vi))
			if v.Op == lir.OpLoad && v.HasFlag(lir.FlagVolatile) && v.Loc.Line == 143 {
				foundLine143 = true
			}
		}
	}
	if !foundLine143 {
		t.Fatal("IfaceTypeNil faulting volatile OpLoad did not preserve elided OpNilCheck line 143")
	}
}

func TestDeferImplicitNilCheckGatedByPanicOnFaultAndGuaranteedInvoke(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	buildDeferPkg := func(withPOF bool) (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/defernil", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		boolT := pkg.AddBasicType(goir.TypeBool)
		anyT := pkg.AddInterfaceType("any", nil)
		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

		fbDef := pkg.NewFuncBuilder("example.com/defernil.Cleanup", voidSig)
		fbDef.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fbDef)
		symCleanup := pkg.AddSymbol("example.com/defernil.Cleanup")

		fbPan := pkg.NewFuncBuilder("example.com/defernil.MayBoom",
			pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false))
		pb0 := fbPan.NewBlock()
		pTrap := fbPan.NewBlock()
		pOK := fbPan.NewBlock()
		z0 := pb0.AddConstInt(i64T, 0)
		lt := pb0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fbPan.Param(0), z0.ID())
		pb0.Set(goir.If(lt.ID(), pTrap.BlockID(), pOK.BlockID()))
		zAny := pTrap.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
		_, _ = pTrap.AddMemOp(goir.OpPanic, fbPan.InitMem(), 0, 0, 0, nil, zAny.ID())
		pTrap.Set(goir.Unreachable())
		pOK.Set(goir.Ret(fbPan.Param(0)))
		pkg.AddFunc(fbPan)
		symBoom := pkg.AddSymbol("example.com/defernil.MayBoom")

		if withPOF {
			pkg.NewFunc("runtime/debug.SetPanicOnFault",
				pkg.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{boolT}, directive.CallConvGo, false))
			symPOF := pkg.AddSymbol("runtime/debug.SetPanicOnFault")
			fbE := pkg.NewFuncBuilder("example.com/defernil.Enable", voidSig)
			eb := fbE.NewBlock()
			c1 := eb.AddConstInt(boolT, 1)
			_, _ = eb.AddCall(fbE.InitMem(), symPOF, []goir.TypeID{boolT}, c1.ID())
			eb.Set(goir.Ret())
			pkg.AddFunc(fbE)
		}

		// Defer func WITH a guaranteed Tier-2 MayPanic call -> can use HW nil check under HasPanicOnFault.
		fbWith := pkg.NewFuncBuilder("example.com/defernil.DeferWithCall",
			pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false))
		wb := fbWith.NewBlock()
		_, m1 := wb.AddMemOp(goir.OpDeferPush, fbWith.InitMem(), 0, symCleanup, 0, nil)
		nc := wb.AddOp(goir.OpNilCheck, pkg.MemType(), m1.ID(), 0, 0, 0, fbWith.Param(0))
		ld, m2 := wb.AddMemOp(goir.OpLoad, nc.ID(), 0, 0, 0, []goir.TypeID{i64T}, fbWith.Param(0))
		res, m3 := wb.AddCall(m2.ID(), symBoom, []goir.TypeID{i64T}, ld[0].ID())
		_, _ = wb.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
		wb.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fbWith)

		// Defer func with ZERO other unwinding calls -> MUST keep explicit panicNil
		// so the function never loses its Tier-2 landingpad / B1 fault anchor!
		fbOnly := pkg.NewFuncBuilder("example.com/defernil.DeferOnlyNil",
			pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false))
		ob := fbOnly.NewBlock()
		_, om1 := ob.AddMemOp(goir.OpDeferPush, fbOnly.InitMem(), 0, symCleanup, 0, nil)
		onc := ob.AddOp(goir.OpNilCheck, pkg.MemType(), om1.ID(), 0, 0, 0, fbOnly.Param(0))
		old, om2 := ob.AddMemOp(goir.OpLoad, onc.ID(), 0, 0, 0, []goir.TypeID{i64T}, fbOnly.Param(0))
		_, _ = ob.AddMemOp(goir.OpDeferRun, om2.ID(), 0, 0, 0, nil)
		ob.Set(goir.Ret(old[0].ID()))
		pkg.AddFunc(fbOnly)

		if err := pkg.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		raw := goir.ComputeSummary(pkg)
		return pkg, ipa.Analyze([]*goir.RawSummary{raw}, ipa.PlanOptions{EntryID: pkg.PkgPath()})
	}

	pkgPOF, factsPOF := buildDeferPkg(true)
	cguPOF, err := lower.Run(pkgPOF, factsPOF, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(POF): %v", err)
	}
	if err := cguPOF.Verify(); err != nil {
		t.Fatalf("cguPOF.Verify: %v", err)
	}
	fnWithPOF := cguPOF.Func("example.com/defernil.DeferWithCall")
	if countCallSym(fnWithPOF, "runtime.panicNil") != 0 || countCallSym(fnWithPOF, "runtime.ehFaultAnchor") != 1 {
		t.Fatalf("DeferWithCall(POF): panicNil=%d ehFaultAnchor=%d, want 0 and 1",
			countCallSym(fnWithPOF, "runtime.panicNil"), countCallSym(fnWithPOF, "runtime.ehFaultAnchor"))
	}
	fnOnlyPOF := cguPOF.Func("example.com/defernil.DeferOnlyNil")
	if countCallSym(fnOnlyPOF, "runtime.panicNil") != 1 || countCallSym(fnOnlyPOF, "runtime.ehFaultAnchor") != 1 {
		t.Fatalf("DeferOnlyNil(POF): panicNil=%d ehFaultAnchor=%d, want 1 and 1 (must preserve B1 LP)",
			countCallSym(fnOnlyPOF, "runtime.panicNil"), countCallSym(fnOnlyPOF, "runtime.ehFaultAnchor"))
	}

	pkgNo, factsNo := buildDeferPkg(false)
	cguNo, err := lower.Run(pkgNo, factsNo, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(noPOF): %v", err)
	}
	if err := cguNo.Verify(); err != nil {
		t.Fatalf("cguNo.Verify: %v", err)
	}
	fnWithNo := cguNo.Func("example.com/defernil.DeferWithCall")
	if countCallSym(fnWithNo, "runtime.panicNil") != 1 || countCallSym(fnWithNo, "runtime.ehFaultAnchor") != 0 {
		t.Fatalf("DeferWithCall(!POF): panicNil=%d ehFaultAnchor=%d, want 1 and 0",
			countCallSym(fnWithNo, "runtime.panicNil"), countCallSym(fnWithNo, "runtime.ehFaultAnchor"))
	}
}
