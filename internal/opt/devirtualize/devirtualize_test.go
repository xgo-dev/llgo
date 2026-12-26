package devirtualize_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

func TestDevirtualizeGuardsFrozenAndNil(t *testing.T) {
	if err := devirtualize.Run(nil, nil, devirtualize.Options{}); err == nil {
		t.Fatal("expected error on nil package")
	}
	p := goir.NewPackage("example.com/p", 8, 8)
	p.Freeze()
	if err := devirtualize.Run(p, nil, devirtualize.Options{}); err == nil {
		t.Fatal("expected error on frozen package")
	}
	work := p.Derive()
	if err := devirtualize.Run(work, nil, devirtualize.Options{}); err != nil {
		t.Fatalf("nil facts should be a no-op, got: %v", err)
	}
}

func TestDevirtualizeMonomorphicAndZeroCloneUntouched(t *testing.T) {
	p := goir.NewPackage("example.com/app", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/app.Reader", nil)

	// Concrete method: (*A).Read(*int64, int64) int64
	methodSig := p.AddFuncType([]goir.TypeID{ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	mfb := p.NewFuncBuilder("(*example.com/app.A).Read", methodSig)
	mb0 := mfb.AddBlock()
	mfb.SetBlock(mb0, goir.Ret(mfb.Param(1)))
	_ = p.AddFunc(mfb)

	// Caller invoking OpIfaceCall [Reader.Read](r, x)
	symSlot := p.AddSymbol("Reader.Read")
	callerSig := p.AddFuncType([]goir.TypeID{ifaceT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/app.CallReader", callerSig)
	cb0 := cfb.NewBlock()
	res, _ := cb0.AddMemOp(goir.OpIfaceCall, cfb.InitMem(), 0, symSlot, 0, []goir.TypeID{i64}, cfb.Param(0), cfb.Param(1))
	cb0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(cfb)

	// Untouched sibling function (must remain zero-cloned).
	uSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	ufb := p.NewFuncBuilder("example.com/app.Untouched", uSig)
	ub0 := ufb.NewBlock()
	ub0.Set(goir.Ret(ufb.Param(0)))
	_ = p.AddFunc(ufb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/app",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/app.CallReader", IsRoot: true, IfaceCallSlots: []string{"Reader.Read"}},
				{Sym: "(*example.com/app.A).Read"},
				{Sym: "example.com/app.Untouched", IsRoot: true},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Reader.Read", ConcreteMethod: "(*example.com/app.A).Read"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/app"})

	var diag bytes.Buffer
	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true, Debug: 1, DiagWriter: &diag}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after monomorphic devirt: %v\n%s", err, work.Func("example.com/app.CallReader").String())
	}

	dump := work.Func("example.com/app.CallReader").String()
	if strings.Contains(dump, "IfaceCall") {
		t.Fatalf("expected OpIfaceCall to be eliminated by monomorphic devirt:\n%s", dump)
	}
	if !strings.Contains(dump, "IfaceType <unsafe.Pointer>") || !strings.Contains(dump, "NilCheck") {
		t.Fatalf("expected nil-interface guard (OpIfaceType + OpNilCheck) before monomorphic call:\n%s", dump)
	}
	if !strings.Contains(dump, "Call <(int64,mem)> [(*example.com/app.A).Read]") || !strings.Contains(dump, "IfaceData") {
		t.Fatalf("expected direct OpCall to (*A).Read with OpIfaceData:\n%s", dump)
	}
	if !work.OwnsFunc(work.Func("example.com/app.CallReader")) {
		t.Fatal("modified CallReader should be owned by work")
	}
	if work.OwnsFunc(work.Func("example.com/app.Untouched")) {
		t.Fatal("untouched function must remain zero-cloned (not owned by work)")
	}
	if !strings.Contains(diag.String(), "monomorphic") {
		t.Fatalf("expected diagnostic output, got: %q", diag.String())
	}
}

func TestDevirtualizeFactoryReturnOverridesPolymorphicSlot(t *testing.T) {
	p := goir.NewPackage("example.com/app", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/app.Hash", nil)

	methodSig := p.AddFuncType([]goir.TypeID{ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	for _, sym := range []string{"(*example.com/app.SHA).Write", "(*example.com/app.MD5).Write", "(*example.com/app.CRC).Write"} {
		p.NewFunc(sym, methodSig)
	}

	factorySig := p.AddFuncType(nil, []goir.TypeID{ifaceT}, directive.CallConvGo, false)
	p.NewFunc("example.com/app.NewSHA", factorySig)

	symFactory := p.AddSymbol("example.com/app.NewSHA")
	symSlot := p.AddSymbol("Hash.Write")

	callerSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/app.UseFactory", callerSig)
	cb0 := cfb.NewBlock()
	fRes, mem1 := cb0.AddCall(cfb.InitMem(), symFactory, []goir.TypeID{ifaceT})
	wRes, _ := cb0.AddMemOp(goir.OpIfaceCall, mem1.ID(), 0, symSlot, 0, []goir.TypeID{i64}, fRes[0].ID(), cfb.Param(0))
	cb0.Set(goir.Ret(wRes[0].ID()))
	_ = p.AddFunc(cfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/app",
			Funcs: []goir.FuncSummary{
				{
					Sym:            "example.com/app.UseFactory",
					IsRoot:         true,
					DirectCalls:    []string{"example.com/app.NewSHA"},
					IfaceCallSlots: []string{"Hash.Write"},
				},
				{
					Sym:               "example.com/app.NewSHA",
					FactoryReturnType: "*example.com/app.SHA",
				},
				{Sym: "(*example.com/app.SHA).Write"},
				{Sym: "(*example.com/app.MD5).Write"},
				{Sym: "(*example.com/app.CRC).Write"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Hash.Write", ConcreteMethod: "(*example.com/app.SHA).Write"},
				{SlotKey: "Hash.Write", ConcreteMethod: "(*example.com/app.MD5).Write"},
				{SlotKey: "Hash.Write", ConcreteMethod: "(*example.com/app.CRC).Write"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/app"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after factory devirt: %v", err)
	}
	dump := work.Func("example.com/app.UseFactory").String()
	if strings.Contains(dump, "IfaceCall") || !strings.Contains(dump, "Call <(int64,mem)> [(*example.com/app.SHA).Write]") {
		t.Fatalf("expected factory devirtualization to (*SHA).Write:\n%s", dump)
	}
}

func TestDevirtualizeBimorphicGuardedDiamondAndLoop(t *testing.T) {
	p := goir.NewPackage("example.com/bi", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/bi.Worker", nil)

	methodSig := p.AddFuncType([]goir.TypeID{ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("(*example.com/bi.ImplA).Do", methodSig)
	p.NewFunc("(*example.com/bi.ImplB).Do", methodSig)
	symSlot := p.AddSymbol("Worker.Do")

	// Single-block caller with value-returning bimorphic OpIfaceCall.
	callerSig := p.AddFuncType([]goir.TypeID{ifaceT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/bi.Dispatch", callerSig)
	cb0 := cfb.NewBlock()
	res, _ := cb0.AddMemOp(goir.OpIfaceCall, cfb.InitMem(), 0, symSlot, 0, []goir.TypeID{i64}, cfb.Param(0), cfb.Param(1))
	cb0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(cfb)

	// Loop caller with bimorphic OpIfaceCall inside loop body (verifies back-edge Phis + memCheck).
	boolT := p.AddBasicType(goir.TypeBool)
	lfb := p.NewFuncBuilder("example.com/bi.DispatchLoop", callerSig)
	lb0 := lfb.NewBlock()
	lbHead := lfb.NewBlock()
	lbBody := lfb.NewBlock()
	lbExit := lfb.NewBlock()

	lmem0 := lfb.InitMem()
	lifc := lfb.Param(0)
	ln := lfb.Param(1)
	c0 := lb0.AddConstInt(i64, 0)
	c1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Plain(lbHead.BlockID()))

	iPhi := lbHead.AddPhi(i64, c0.ID())
	accPhi := lbHead.AddPhi(i64, c0.ID())
	memPhi := lbHead.AddPhi(p.MemType(), lmem0)
	cond := lbHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), ln)
	lbHead.Set(goir.If(cond.ID(), lbBody.BlockID(), lbExit.BlockID()))

	lRes, lMemNext := lbBody.AddMemOp(goir.OpIfaceCall, memPhi.ID(), 0, symSlot, 0, []goir.TypeID{i64}, lifc, iPhi.ID())
	accNext := lbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, accPhi.ID(), lRes[0].ID())
	iNext := lbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	lbBody.Set(goir.Plain(lbHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: lMemNext.ID()},
	))

	lbExit.Set(goir.Ret(accPhi.ID()))
	_ = p.AddFunc(lfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/bi",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/bi.Dispatch", IsRoot: true, IfaceCallSlots: []string{"Worker.Do"}},
				{Sym: "example.com/bi.DispatchLoop", IsRoot: true, IfaceCallSlots: []string{"Worker.Do"}},
				{Sym: "(*example.com/bi.ImplA).Do"},
				{Sym: "(*example.com/bi.ImplB).Do"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Worker.Do", ConcreteMethod: "(*example.com/bi.ImplA).Do"},
				{SlotKey: "Worker.Do", ConcreteMethod: "(*example.com/bi.ImplB).Do"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/bi"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after bimorphic devirt: %v\n%s\n%s",
			err, work.Func("example.com/bi.Dispatch").String(), work.Func("example.com/bi.DispatchLoop").String())
	}

	dispatch := work.Func("example.com/bi.Dispatch")
	dump := dispatch.String()
	for _, want := range []string{
		"IfaceType",
		"CmpEQ",
		"Call <(int64,mem)> [(*example.com/bi.ImplA).Do]",
		"Call <(int64,mem)> [(*example.com/bi.ImplB).Do]",
		"IfaceCall <(int64,mem)> [Worker.Do]",
		"Phi <mem>",
		"Phi <int64>",
	} {
		if !strings.Contains(dump, want) {
			t.Fatalf("bimorphic Dispatch missing %q:\n%s", want, dump)
		}
	}

	// Verify fallback OpIfaceCall carries FlagGuardedWPD.
	foundFallbackFlag := false
	for bi := range dispatch.NumBlocks() {
		b := dispatch.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpIfaceCall && v.HasFlag(goir.FlagGuardedWPD) {
				foundFallbackFlag = true
			}
		}
	}
	if !foundFallbackFlag {
		t.Fatalf("expected fallback OpIfaceCall to carry FlagGuardedWPD:\n%s", dump)
	}

	loopDump := work.Func("example.com/bi.DispatchLoop").String()
	if !strings.Contains(loopDump, "(*example.com/bi.ImplA).Do") || !strings.Contains(loopDump, "(*example.com/bi.ImplB).Do") {
		t.Fatalf("expected bimorphic dispatch inside loop:\n%s", loopDump)
	}
}

func TestDevirtualizeSuppressedInOpenWorldAndSharedStdlib(t *testing.T) {
	buildPkg := func(pkgPath string) *goir.Package {
		p := goir.NewPackage(pkgPath, 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		ptrI64 := p.AddPointerType(i64)
		ifaceT := p.AddInterfaceType(pkgPath+".R", nil)
		mSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		p.NewFunc("(*"+pkgPath+".Impl).Read", mSig)
		symSlot := p.AddSymbol("R.Read")
		cSig := p.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(pkgPath+".Run", cSig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, symSlot, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret(res[0].ID()))
		_ = p.AddFunc(fb)
		p.Freeze()
		return p
	}

	// 1. PluginHostOpenWorld suppresses devirtualization.
	pOpen := buildPkg("example.com/open")
	factsOpen := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/open",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/open.Run", IsRoot: true, IfaceCallSlots: []string{"R.Read"}},
				{Sym: "(*example.com/open.Impl).Read"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "R.Read", ConcreteMethod: "(*example.com/open.Impl).Read"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/open", PluginHostOpenWorld: true})
	workOpen := pOpen.Derive()
	if err := devirtualize.Run(workOpen, factsOpen, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run open-world failed: %v", err)
	}
	if !strings.Contains(workOpen.Func("example.com/open.Run").String(), "IfaceCall") {
		t.Fatalf("open-world must NOT devirtualize:\n%s", workOpen.Func("example.com/open.Run").String())
	}
	if workOpen.OwnsFunc(workOpen.Func("example.com/open.Run")) {
		t.Fatal("open-world untouched function should remain zero-cloned")
	}

	// 2. Shared stdlib (KeepAllSafeStd) suppresses devirtualization on stdlib pkg itself.
	pStd := buildPkg("std/io")
	factsStd := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "std/io",
			Funcs: []goir.FuncSummary{
				{Sym: "std/io.Run", IsRoot: true, IfaceCallSlots: []string{"R.Read"}},
				{Sym: "(*std/io.Impl).Read"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "R.Read", ConcreteMethod: "(*std/io.Impl).Read"},
			},
		},
	}, ipa.PlanOptions{EntryID: "std/io", KeepAllSafeStd: []string{"std/io"}})
	workStd := pStd.Derive()
	if err := devirtualize.Run(workStd, factsStd, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run shared-std failed: %v", err)
	}
	if !strings.Contains(workStd.Func("std/io.Run").String(), "IfaceCall") {
		t.Fatalf("shared stdlib must NOT devirtualize:\n%s", workStd.Func("std/io.Run").String())
	}
}

func TestDevirtualizeHigherOrderStaticCallbackSpecialization(t *testing.T) {
	// Shared stdlib package `std/sort` defines higher-order Apply(x int64, cb func(int64) int64) int64.
	stdPkg := goir.NewPackage("std/sort", 8, 8)
	stdI64 := stdPkg.AddBasicType(goir.TypeInt64)
	stdCbT := stdPkg.AddFuncType([]goir.TypeID{stdI64}, []goir.TypeID{stdI64}, directive.CallConvGo, false)
	stdApplySig := stdPkg.AddFuncType([]goir.TypeID{stdI64, stdCbT}, []goir.TypeID{stdI64}, directive.CallConvGo, false)
	afb := stdPkg.NewFuncBuilder("std/sort.Apply", stdApplySig)
	ab0 := afb.NewBlock()
	res, _ := ab0.AddMemOp(goir.OpCallIndirect, afb.InitMem(), 0, 0, 0, []goir.TypeID{stdI64}, afb.Param(1), afb.Param(0))
	ab0.Set(goir.Ret(res[0].ID()))
	_ = stdPkg.AddFunc(afb)
	stdPkg.Freeze()
	origStdFuncs := stdPkg.NumFuncs()

	// User package `example.com/user` defines:
	// - PureCallback(x int64) int64 (non-suspending)
	// - BlockingCallback(x int64) int64 (suspending)
	// - CallPure(x int64) int64 -> std/sort.Apply(x, PureCallback)
	// - CallBlocking(x int64) int64 -> std/sort.Apply(x, BlockingCallback)
	userPkg := goir.NewPackage("example.com/user", 8, 8)
	uI64 := userPkg.AddBasicType(goir.TypeInt64)
	uCbT := userPkg.AddFuncType([]goir.TypeID{uI64}, []goir.TypeID{uI64}, directive.CallConvGo, false)

	pureFB := userPkg.NewFuncBuilder("example.com/user.PureCallback", uCbT)
	pb0 := pureFB.NewBlock()
	sum := pb0.AddOp(goir.OpAdd, uI64, 0, 0, 0, 0, pureFB.Param(0), pureFB.Param(0))
	pb0.Set(goir.Ret(sum.ID()))
	_ = userPkg.AddFunc(pureFB)

	blockFB := userPkg.NewFuncBuilder("example.com/user.BlockingCallback", uCbT)
	bb0 := blockFB.NewBlock()
	bb0.Set(goir.Ret(blockFB.Param(0)))
	_ = userPkg.AddFunc(blockFB)

	symApply := userPkg.AddSymbol("std/sort.Apply")
	symPure := userPkg.AddSymbol("example.com/user.PureCallback")
	symBlock := userPkg.AddSymbol("example.com/user.BlockingCallback")

	cpFB := userPkg.NewFuncBuilder("example.com/user.CallPure", uCbT)
	cpb0 := cpFB.NewBlock()
	pureRef := cpb0.AddOp(goir.OpFuncAddr, uCbT, 0, 0, symPure, 0)
	cpRes, _ := cpb0.AddCall(cpFB.InitMem(), symApply, []goir.TypeID{uI64}, cpFB.Param(0), pureRef.ID())
	cpb0.Set(goir.Ret(cpRes[0].ID()))
	_ = userPkg.AddFunc(cpFB)

	cbFB := userPkg.NewFuncBuilder("example.com/user.CallBlocking", uCbT)
	cbb0 := cbFB.NewBlock()
	blockRef := cbb0.AddOp(goir.OpFuncAddr, uCbT, 0, 0, symBlock, 0)
	cbRes, _ := cbb0.AddCall(cbFB.InitMem(), symApply, []goir.TypeID{uI64}, cbFB.Param(0), blockRef.ID())
	cbb0.Set(goir.Ret(cbRes[0].ID()))
	_ = userPkg.AddFunc(cbFB)
	userPkg.Freeze()

	stdApply := stdPkg.Func("std/sort.Apply")
	applyBodyHash := goir.FuncBodyHash(stdApply)

	makeFacts := func(recordCandidate bool, bodyHash [32]byte) *ipa.ProgramFacts {
		return ipa.Analyze([]*goir.RawSummary{
			{
				PkgPath: "std/sort",
				Funcs: []goir.FuncSummary{
					{
						Sym:             "std/sort.Apply",
						HasIndirectCall: true,
						InlineCandidate: recordCandidate,
						InlineBodyHash:  bodyHash,
					},
				},
			},
			{
				PkgPath: "example.com/user",
				Funcs: []goir.FuncSummary{
					{
						Sym:         "example.com/user.CallPure",
						IsRoot:      true,
						DirectCalls: []string{"std/sort.Apply"},
						DataRefs:    []string{"example.com/user.PureCallback"},
					},
					{
						Sym:         "example.com/user.CallBlocking",
						IsRoot:      true,
						DirectCalls: []string{"std/sort.Apply"},
						DataRefs:    []string{"example.com/user.BlockingCallback"},
					},
					{Sym: "example.com/user.PureCallback"},
					{Sym: "example.com/user.BlockingCallback", LocalSuspend: true},
				},
			},
		}, ipa.PlanOptions{EntryID: "example.com/user", KeepAllSafeStd: []string{"std/sort"}})
	}

	readStd := func(sym string) (goir.Func, bool) {
		f := stdPkg.Func(sym)
		return f, f.Valid()
	}

	// 1. Unrecorded cross-package callee (InlineCandidate == false) MUST NOT specialize.
	factsUnrecorded := makeFacts(false, [32]byte{})
	workUnrec := userPkg.Derive()
	if err := devirtualize.Run(workUnrec, factsUnrecorded, devirtualize.Options{GuardedWPD: true, ReadBody: readStd}); err != nil {
		t.Fatalf("devirtualize.Run (unrecorded) failed: %v", err)
	}
	if !strings.Contains(workUnrec.Func("example.com/user.CallPure").String(), "Call <(int64,mem)> [std/sort.Apply]") {
		t.Fatalf("unrecorded cross-pkg std/sort.Apply must NOT specialize (SliceHash soundness):\n%s",
			workUnrec.Func("example.com/user.CallPure").String())
	}

	// 2. Stale/mismatched InlineBodyHash MUST NOT specialize.
	badHash := applyBodyHash
	badHash[0] ^= 0xff
	factsStale := makeFacts(true, badHash)
	workStale := userPkg.Derive()
	if err := devirtualize.Run(workStale, factsStale, devirtualize.Options{GuardedWPD: true, ReadBody: readStd}); err != nil {
		t.Fatalf("devirtualize.Run (stale hash) failed: %v", err)
	}
	if !strings.Contains(workStale.Func("example.com/user.CallPure").String(), "Call <(int64,mem)> [std/sort.Apply]") {
		t.Fatalf("mismatched InlineBodyHash must refuse cross-pkg specialization:\n%s",
			workStale.Func("example.com/user.CallPure").String())
	}

	// 3. Cross-package callee marked PolicySkipCrossInl MUST NOT specialize even with matching hash.
	skipPkg := goir.NewPackage("std/sort", 8, 8)
	sI64 := skipPkg.AddBasicType(goir.TypeInt64)
	sCbT := skipPkg.AddFuncType([]goir.TypeID{sI64}, []goir.TypeID{sI64}, directive.CallConvGo, false)
	sSig := skipPkg.AddFuncType([]goir.TypeID{sI64, sCbT}, []goir.TypeID{sI64}, directive.CallConvGo, false)
	sfb := skipPkg.NewFuncBuilder("std/sort.Apply", sSig)
	sfb.AddPolicy(goir.PolicySkipCrossInl)
	sb0 := sfb.NewBlock()
	sRes, _ := sb0.AddMemOp(goir.OpCallIndirect, sfb.InitMem(), 0, 0, 0, []goir.TypeID{sI64}, sfb.Param(1), sfb.Param(0))
	sb0.Set(goir.Ret(sRes[0].ID()))
	skipApply := skipPkg.AddFunc(sfb)
	skipPkg.Freeze()
	factsSkip := makeFacts(true, goir.FuncBodyHash(skipApply))
	workSkip := userPkg.Derive()
	if err := devirtualize.Run(workSkip, factsSkip, devirtualize.Options{
		GuardedWPD: true,
		ReadBody:   func(sym string) (goir.Func, bool) { f := skipPkg.Func(sym); return f, f.Valid() },
	}); err != nil {
		t.Fatalf("devirtualize.Run (SkipCrossPkgInline) failed: %v", err)
	}
	if !strings.Contains(workSkip.Func("example.com/user.CallPure").String(), "Call <(int64,mem)> [std/sort.Apply]") {
		t.Fatalf("PolicySkipCrossInl cross-pkg callee must NOT specialize:\n%s",
			workSkip.Func("example.com/user.CallPure").String())
	}

	// 4. Recorded InlineCandidate with matching InlineBodyHash DOES specialize into caller pkg.
	facts := makeFacts(true, applyBodyHash)

	// Verify MaySuspendWithStaticParams directly.
	if devirtualize.MaySuspendWithStaticParams(stdApply, map[int]string{1: "example.com/user.PureCallback"}, facts) {
		t.Fatal("expected std/sort.Apply with PureCallback to be non-suspending")
	}
	if !devirtualize.MaySuspendWithStaticParams(stdApply, map[int]string{1: "example.com/user.BlockingCallback"}, facts) {
		t.Fatal("expected std/sort.Apply with BlockingCallback to conservatively suspend")
	}

	work := userPkg.Derive()
	err := devirtualize.Run(work, facts, devirtualize.Options{
		GuardedWPD: true,
		ReadBody:   readStd,
	})
	if err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after higher-order specialization: %v\n%s", err, work.String())
	}

	// Shared stdlib package must NEVER be mutated!
	if !stdPkg.IsFrozen() || stdPkg.NumFuncs() != origStdFuncs {
		t.Fatal("shared stdlib package was mutated during caller-local specialization")
	}

	// CallPure must invoke caller-local specialized clone; CallBlocking must NOT specialize.
	pureDump := work.Func("example.com/user.CallPure").String()
	if strings.Contains(pureDump, "Call <(int64,mem)> [std/sort.Apply]") {
		t.Fatalf("expected CallPure to invoke caller-local specialized clone:\n%s", pureDump)
	}
	if !strings.Contains(pureDump, "example.com/user.$spec.std/sort.Apply") {
		t.Fatalf("expected caller-local specialized symbol in CallPure:\n%s", pureDump)
	}

	blockDump := work.Func("example.com/user.CallBlocking").String()
	if !strings.Contains(blockDump, "Call <(int64,mem)> [std/sort.Apply]") {
		t.Fatalf("suspending callback must NOT specialize:\n%s", blockDump)
	}

	// Specialized clone must live in work, have zero OpCallIndirect, and call PureCallback directly.
	var specFn goir.Func
	for i := range work.NumFuncs() {
		f := work.FuncAt(i)
		if strings.HasPrefix(f.Sym(), "example.com/user.$spec.") {
			specFn = f
			break
		}
	}
	if !specFn.Valid() {
		t.Fatalf("missing caller-local specialized clone in user working package:\n%s", work.String())
	}
	specDump := specFn.String()
	if strings.Contains(specDump, "CallIndirect") {
		t.Fatalf("specialized clone must have zero OpCallIndirect:\n%s", specDump)
	}
	if !strings.Contains(specDump, "Call <(int64,mem)> [example.com/user.PureCallback]") {
		t.Fatalf("specialized clone must call PureCallback directly:\n%s", specDump)
	}
}

func TestDevirtualizeCrossPackageMethodSigAndUnknownSkip(t *testing.T) {
	// External package defines (*Box).Get(*int64, int64) int64.
	extPkg := goir.NewPackage("example.com/ext", 8, 8)
	eI64 := extPkg.AddBasicType(goir.TypeInt64)
	ePtrI64 := extPkg.AddPointerType(eI64)
	eSig := extPkg.AddFuncType([]goir.TypeID{ePtrI64, eI64}, []goir.TypeID{eI64}, directive.CallConvGo, false)
	efb := extPkg.NewFuncBuilder("(*example.com/ext.Box).Get", eSig)
	eb0 := efb.NewBlock()
	eb0.Set(goir.Ret(efb.Param(1)))
	_ = extPkg.AddFunc(efb)
	extPkg.Freeze()

	// Caller package does NOT declare (*ext.Box).Get locally.
	appPkg := goir.NewPackage("example.com/app", 8, 8)
	aI64 := appPkg.AddBasicType(goir.TypeInt64)
	aIface := appPkg.AddInterfaceType("example.com/app.Getter", nil)
	symSlot := appPkg.AddSymbol("Getter.Get")
	cSig := appPkg.AddFuncType([]goir.TypeID{aIface, aI64}, []goir.TypeID{aI64}, directive.CallConvGo, false)
	cfb := appPkg.NewFuncBuilder("example.com/app.CallGet", cSig)
	cb0 := cfb.NewBlock()
	res, _ := cb0.AddMemOp(goir.OpIfaceCall, cfb.InitMem(), 0, symSlot, 0, []goir.TypeID{aI64}, cfb.Param(0), cfb.Param(1))
	cb0.Set(goir.Ret(res[0].ID()))
	_ = appPkg.AddFunc(cfb)
	appPkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/ext",
			Funcs:   []goir.FuncSummary{{Sym: "(*example.com/ext.Box).Get"}},
		},
		{
			PkgPath: "example.com/app",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/app.CallGet", IsRoot: true, IfaceCallSlots: []string{"Getter.Get"}}},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Getter.Get", ConcreteMethod: "(*example.com/ext.Box).Get"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/app"})

	// 1. Without ReadBody (target signature unavailable): MUST skip rewrite instead of inventing unsafe.Pointer!
	workNoReader := appPkg.Derive()
	if err := devirtualize.Run(workNoReader, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run without ReadBody failed: %v", err)
	}
	if !strings.Contains(workNoReader.Func("example.com/app.CallGet").String(), "IfaceCall") {
		t.Fatalf("unknown external target must keep OpIfaceCall instead of fabricating unsafe.Pointer:\n%s",
			workNoReader.Func("example.com/app.CallGet").String())
	}

	// 2. With ReadBody: devirtualizes with exact receiver type *int64 (NOT unsafe.Pointer)!
	workWithReader := appPkg.Derive()
	err := devirtualize.Run(workWithReader, facts, devirtualize.Options{
		GuardedWPD: true,
		ReadBody:   func(sym string) (goir.Func, bool) { f := extPkg.Func(sym); return f, f.Valid() },
	})
	if err != nil {
		t.Fatalf("devirtualize.Run with ReadBody failed: %v", err)
	}
	if err := workWithReader.Verify(); err != nil {
		t.Fatalf("workWithReader.Verify failed: %v", err)
	}
	dump := workWithReader.Func("example.com/app.CallGet").String()
	if strings.Contains(dump, "IfaceCall") || strings.Contains(dump, "IfaceData <unsafe.Pointer>") {
		t.Fatalf("expected devirt with concrete receiver type *int64 (no unsafe.Pointer IfaceData):\n%s", dump)
	}
	if !strings.Contains(dump, "IfaceType <unsafe.Pointer>") || !strings.Contains(dump, "NilCheck") {
		t.Fatalf("expected nil-interface guard (IfaceType + NilCheck) before monomorphic direct Call:\n%s", dump)
	}
	if !strings.Contains(dump, "IfaceData <*int64>") || !strings.Contains(dump, "Call <(int64,mem)> [(*example.com/ext.Box).Get]") {
		t.Fatalf("expected IfaceData <*int64> and direct Call to (*ext.Box).Get:\n%s", dump)
	}
}

func TestDevirtualizeVariadicSpecializationNoPanic(t *testing.T) {
	p := goir.NewPackage("example.com/varsp", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sliceI64 := p.AddSliceType(i64)
	cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	pfb := p.NewFuncBuilder("example.com/varsp.Pure", cbT)
	pfb.NewBlock().Set(goir.Ret(pfb.Param(0)))
	_ = p.AddFunc(pfb)

	// Go variadic func ApplyVar(cb, xs ...int64): specializing non-variadic param 0 succeeds.
	varSig := p.AddFuncType([]goir.TypeID{cbT, sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, true)
	vfb := p.NewFuncBuilder("example.com/varsp.ApplyVar", varSig)
	vb0 := vfb.NewBlock()
	n := vb0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, vfb.Param(1))
	res, _ := vb0.AddMemOp(goir.OpCallIndirect, vfb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, vfb.Param(0), n.ID())
	vb0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(vfb)

	// Native C variadic func NativeVar(cb, ...): must safely skip dropping trailing param.
	natSig := p.AddFuncType([]goir.TypeID{cbT}, []goir.TypeID{i64}, directive.CallConvCdecl, true)
	nfb := p.NewFuncBuilder("example.com/varsp.NativeVar", natSig)
	nb0 := nfb.NewBlock()
	nRes, _ := nb0.AddMemOp(goir.OpCallIndirect, nfb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, nfb.Param(0), nb0.AddConstInt(i64, 1).ID())
	nb0.Set(goir.Ret(nRes[0].ID()))
	_ = p.AddFunc(nfb)

	symPure := p.AddSymbol("example.com/varsp.Pure")
	symApplyVar := p.AddSymbol("example.com/varsp.ApplyVar")
	symNativeVar := p.AddSymbol("example.com/varsp.NativeVar")

	callerSig := p.AddFuncType([]goir.TypeID{sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/varsp.Caller", callerSig)
	cb0 := cfb.NewBlock()
	pureRef := cb0.AddOp(goir.OpFuncAddr, cbT, 0, 0, symPure, 0)
	r1, m1 := cb0.AddCall(cfb.InitMem(), symApplyVar, []goir.TypeID{i64}, pureRef.ID(), cfb.Param(0))
	r2, _ := cb0.AddCall(m1.ID(), symNativeVar, []goir.TypeID{i64}, pureRef.ID())
	cb0.Set(goir.Ret(cb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, r1[0].ID(), r2[0].ID()).ID()))
	_ = p.AddFunc(cfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/varsp",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/varsp.Caller", IsRoot: true, DirectCalls: []string{"example.com/varsp.ApplyVar", "example.com/varsp.NativeVar"}, DataRefs: []string{"example.com/varsp.Pure"}},
			{Sym: "example.com/varsp.ApplyVar", HasIndirectCall: true},
			{Sym: "example.com/varsp.NativeVar", HasIndirectCall: true},
			{Sym: "example.com/varsp.Pure"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/varsp"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	dump := work.Func("example.com/varsp.Caller").String()
	if !strings.Contains(dump, "example.com/varsp.$spec.example.com/varsp.ApplyVar$p0=example.com/varsp.Pure") {
		t.Fatalf("expected Go variadic ApplyVar specialization:\n%s", dump)
	}
	if !strings.Contains(dump, "[example.com/varsp.NativeVar]") {
		t.Fatalf("expected NativeVar specialization to be skipped cleanly:\n%s", dump)
	}
}
