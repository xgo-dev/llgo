package opt_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestOptRunOnSharedWorkspaceAndStage4DialectCheck(t *testing.T) {
	if err := opt.RunOn(nil, nil, opt.Options{}); err == nil {
		t.Fatal("opt.RunOn must reject nil working package")
	}

	src := goir.NewPackage("example.com/shared", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := src.NewFuncBuilder("example.com/shared.Ok", sig)
	b0 := fb.NewBlock()
	c := b0.AddConstInt(i64, 42)
	b0.Set(goir.Ret(c.ID()))
	_ = src.AddFunc(fb)
	src.Freeze()

	if err := opt.RunOn(src, nil, opt.Options{}); err == nil {
		t.Fatal("opt.RunOn must reject a frozen package")
	}

	// RunOn mutates caller-owned working package in place and leaves it mutable for Stage 5.
	work := src.Derive()
	if err := opt.RunOn(work, nil, opt.Options{CheckIR: true, Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("opt.RunOn failed: %v", err)
	}
	if work.IsFrozen() {
		t.Fatal("opt.RunOn must leave working package mutable for Stage 5 coro.LowerInto")
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("final VerifyAndFreeze failed: %v", err)
	}

	// Dialect gate rejects Stage 5 OpCoroAllocFrame / OpCoroSuspend even when CheckIR == false!
	badSrc := goir.NewPackage("example.com/badstage", 8, 8)
	bi64 := badSrc.AddBasicType(goir.TypeInt64)
	bSig := badSrc.AddFuncType(nil, []goir.TypeID{bi64}, directive.CallConvGo, false)
	bfb := badSrc.NewFuncBuilder("example.com/badstage.HasCoroOp", bSig)
	bb0 := bfb.NewBlock()
	m0 := bfb.InitMem()
	_ = bfb.Value(m0).InsertMemAfter(goir.OpCoroAllocFrame, 32, 0, 0)
	bc := bb0.AddConstInt(bi64, 0)
	bb0.Set(goir.Ret(bc.ID()))
	_ = badSrc.AddFunc(bfb)
	badSrc.Freeze()

	badWork := badSrc.Derive()
	if err := opt.RunOn(badWork, nil, opt.Options{CheckIR: false}); err == nil || !strings.Contains(err.Error(), "dialect violation") {
		t.Fatalf("expected Stage 4 dialect violation for OpCoroAllocFrame, got: %v", err)
	}

	// Dialect gate also rejects a pass that illegally injects OpCoroSuspend.
	work2 := src.Derive()
	err := opt.RunOn(work2, nil, opt.Options{
		CheckIR: false,
		Passes: []opt.Pass{
			{
				Name: "inject_coro",
				Fn: func(w *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					edit := w.Func("example.com/shared.Ok").CloneInto(w)
					m := edit.InitMem()
					_ = edit.Value(m).InsertMemAfter(goir.OpCoroSuspend, 1, 0, 0)
					w.ReplaceFunc(edit)
					return nil
				},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "dialect violation") {
		t.Fatalf("expected Stage 4 dialect violation after pass injecting OpCoroSuspend, got: %v", err)
	}
}

func TestOptRunOnDeltaDialectCheck(t *testing.T) {
	src := goir.NewPackage("example.com/delta", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

	fbOk := src.NewFuncBuilder("example.com/delta.Ok", sig)
	bOk := fbOk.NewBlock()
	cOk := bOk.AddConstInt(i64, 1)
	bOk.Set(goir.Ret(cOk.ID()))
	_ = src.AddFunc(fbOk)

	fbUntouched := src.NewFuncBuilder("example.com/delta.Untouched", sig)
	bUnt := fbUntouched.NewBlock()
	cUnt := bUnt.AddConstInt(i64, 2)
	bUnt.Set(goir.Ret(cUnt.ID()))
	_ = src.AddFunc(fbUntouched)
	src.Freeze()

	// 1. Replaced function injecting OpCoroSuspend is caught while Untouched stays zero-cloned.
	workReplace := src.Derive()
	err := opt.RunOn(workReplace, nil, opt.Options{
		CheckIR: false,
		Passes: []opt.Pass{
			{
				Name: "replace_bad",
				Fn: func(w *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					edit := w.Func("example.com/delta.Ok").CloneInto(w)
					_ = edit.Value(edit.InitMem()).InsertMemAfter(goir.OpCoroSuspend, 1, 0, 0)
					w.ReplaceFunc(edit)
					return nil
				},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "dialect violation") || !strings.Contains(err.Error(), "example.com/delta.Ok") {
		t.Fatalf("expected delta dialect violation on replaced Ok, got: %v", err)
	}
	if workReplace.OwnsFunc(workReplace.Func("example.com/delta.Untouched")) {
		t.Fatal("untouched function must remain zero-cloned when sibling is replaced")
	}

	// 2. Newly added function containing OpCoroSuspend is caught while existing funcs stay zero-cloned.
	workAdd := src.Derive()
	err = opt.RunOn(workAdd, nil, opt.Options{
		CheckIR: false,
		Passes: []opt.Pass{
			{
				Name: "add_bad",
				Fn: func(w *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					added := w.NewFuncBuilder("example.com/delta.AddedBad", sig)
					ab := added.NewBlock()
					_ = added.Value(added.InitMem()).InsertMemAfter(goir.OpCoroSuspend, 0, 0, 0)
					ac := ab.AddConstInt(i64, 9)
					ab.Set(goir.Ret(ac.ID()))
					w.AddFunc(added)
					return nil
				},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "dialect violation") || !strings.Contains(err.Error(), "example.com/delta.AddedBad") {
		t.Fatalf("expected delta dialect violation on newly added AddedBad, got: %v", err)
	}
	if workAdd.OwnsFunc(workAdd.Func("example.com/delta.Ok")) || workAdd.OwnsFunc(workAdd.Func("example.com/delta.Untouched")) {
		t.Fatal("existing untouched functions must remain zero-cloned when pass only adds a new function")
	}

	// 3. Valid replacement + valid newly added helper passes delta check while Untouched stays zero-cloned.
	workGood := src.Derive()
	err = opt.RunOn(workGood, nil, opt.Options{
		CheckIR: true,
		Passes: []opt.Pass{
			{
				Name: "replace_and_add_good",
				Fn: func(w *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					edit := w.Func("example.com/delta.Ok").CloneInto(w)
					edit.ResetCFG()
					nb := edit.NewBlock()
					c := nb.AddConstInt(i64, 7)
					nb.Set(goir.Ret(c.ID()))
					w.ReplaceFunc(edit)

					added := w.NewFuncBuilder("example.com/delta.AddedGood", sig)
					ab := added.NewBlock()
					ac := ab.AddConstInt(i64, 11)
					ab.Set(goir.Ret(ac.ID()))
					w.AddFunc(added)
					return nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("expected valid delta pass to succeed, got: %v", err)
	}
	if !workGood.OwnsFunc(workGood.Func("example.com/delta.Ok")) || !workGood.OwnsFunc(workGood.Func("example.com/delta.AddedGood")) {
		t.Fatal("modified and added functions must be owned by working package")
	}
	if workGood.OwnsFunc(workGood.Func("example.com/delta.Untouched")) {
		t.Fatal("untouched function must remain zero-cloned")
	}
}

// TestOptEndToEndStage4Pipeline verifies all four Stage 4 passes composing in
// one single forward pass (devirtualize -> inline -> escape -> prove) with
// CheckIR: true:
//  1. devirtualize rewrites monomorphic OpIfaceCall [Summer.Sum] -> OpCall [(*FastSum).Sum].
//  2. inline expands multi-block (*FastSum).Sum (containing OpHeapAlloc + OpNilCheck +
//     countable loop with OpBoundsCheck) into Main.
//  3. escape promotes the newly inlined non-escaping OpHeapAlloc -> OpAlloc + FlagNoScan.
//  4. prove eliminates BOTH the redundant OpNilCheck on the stack OpAlloc AND the
//     inlined loop OpBoundsCheck(i, len(s)).
func TestOptEndToEndStage4Pipeline(t *testing.T) {
	src := goir.NewPackage("example.com/e2e", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	boolT := src.AddBasicType(goir.TypeBool)
	ptrI64 := src.AddPointerType(i64)
	sliceI64 := src.AddSliceType(i64)
	ifaceT := src.AddInterfaceType("example.com/e2e.Summer", nil)

	// Method (*FastSum).Sum(recv *int64, s []int64) int64:
	//   acc := new(int64)      // OpHeapAlloc -> promoted by escape to OpAlloc + FlagNoScan
	//   nilcheck(acc)          // eliminated by prove
	//   *acc = 0
	//   for i := 0; i < len(s); i++ {
	//       boundscheck(i, len(s)) // eliminated by prove
	//       *acc += s[i]
	//   }
	//   return *acc
	methodSig := src.AddFuncType([]goir.TypeID{ptrI64, sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	mfb := src.NewFuncBuilder("(*example.com/e2e.FastSum).Sum", methodSig)
	mb0 := mfb.NewBlock()
	mbHead := mfb.NewBlock()
	mbBody := mfb.NewBlock()
	mbExit := mfb.NewBlock()

	mm0 := mfb.InitMem()
	ms := mfb.Param(1)
	c0 := mb0.AddConstInt(i64, 0)
	c1 := mb0.AddConstInt(i64, 1)
	accRes, mm1 := mb0.AddMemOp(goir.OpHeapAlloc, mm0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, mm2 := mb0.AddMemOp(goir.OpNilCheck, mm1.ID(), 0, 0, 0, nil, accRes[0].ID())
	_, mm3 := mb0.AddMemOp(goir.OpStore, mm2.ID(), 0, 0, 0, nil, accRes[0].ID(), c0.ID())
	sLen := mb0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, ms)
	mb0.Set(goir.Plain(mbHead.BlockID()))

	iPhi := mbHead.AddPhi(i64, c0.ID())
	memPhi := mbHead.AddPhi(src.MemType(), mm3.ID())
	cond := mbHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), sLen.ID())
	mbHead.Set(goir.If(cond.ID(), mbBody.BlockID(), mbExit.BlockID()))

	_, mbm1 := mbBody.AddMemOp(goir.OpBoundsCheck, memPhi.ID(), 0, 0, 0, nil, iPhi.ID(), sLen.ID())
	elemAddr := mbBody.AddOp(goir.OpIndexAddr, ptrI64, 0, 0, 0, 0, ms, iPhi.ID())
	elemVal, mbm2 := mbBody.AddMemOp(goir.OpLoad, mbm1.ID(), 0, 0, 0, []goir.TypeID{i64}, elemAddr.ID())
	curAcc, mbm3 := mbBody.AddMemOp(goir.OpLoad, mbm2.ID(), 0, 0, 0, []goir.TypeID{i64}, accRes[0].ID())
	nextAcc := mbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, curAcc[0].ID(), elemVal[0].ID())
	_, mbm4 := mbBody.AddMemOp(goir.OpStore, mbm3.ID(), 0, 0, 0, nil, accRes[0].ID(), nextAcc.ID())
	iNext := mbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	mbBody.Set(goir.Plain(mbHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: mbm4.ID()},
	))

	finalAcc, _ := mbExit.AddMemOp(goir.OpLoad, memPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, accRes[0].ID())
	mbExit.Set(goir.Ret(finalAcc[0].ID()))
	_ = src.AddFunc(mfb)

	// Main(r Summer, s []int64) int64: calls OpIfaceCall [Summer.Sum](r, s)
	symSlot := src.AddSymbol("Summer.Sum")
	mainSig := src.AddFuncType([]goir.TypeID{ifaceT, sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := src.NewFuncBuilder("example.com/e2e.Main", mainSig)
	cb0 := cfb.NewBlock()
	mainRes, _ := cb0.AddMemOp(goir.OpIfaceCall, cfb.InitMem(), 0, symSlot, 0, []goir.TypeID{i64}, cfb.Param(0), cfb.Param(1))
	cb0.Set(goir.Ret(mainRes[0].ID()))
	_ = src.AddFunc(cfb)

	// Untouched sibling function (must remain zero-cloned through all 4 passes).
	uSig := src.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	ufb := src.NewFuncBuilder("example.com/e2e.Untouched", uSig)
	ub0 := ufb.NewBlock()
	ub0.Set(goir.Ret(ufb.Param(0)))
	_ = src.AddFunc(ufb)
	src.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/e2e",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/e2e.Main", IsRoot: true, IfaceCallSlots: []string{"Summer.Sum"}},
				{Sym: "(*example.com/e2e.FastSum).Sum"},
				{Sym: "example.com/e2e.Untouched", IsRoot: true},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Summer.Sum", ConcreteMethod: "(*example.com/e2e.FastSum).Sum"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/e2e"})

	var diagBuf bytes.Buffer
	out, err := opt.Run(src, facts, opt.Options{
		CheckIR:    true,
		Cache:      &ssa.Cache{},
		DebugOpt:   1,
		DebugProve: 1,
		DiagWriter: &diagBuf,
	})
	if err != nil {
		t.Fatalf("end-to-end opt.Run failed: %v", err)
	}
	if !out.IsFrozen() || !src.IsFrozen() {
		t.Fatal("both out and src must be frozen")
	}
	diags := diagBuf.String()
	for _, want := range []string{
		"devirtualized monomorphic call",
		"inlining call to",
		"does not escape",
		"eliminated redundant NilCheck",
		"eliminated redundant BoundsCheck",
	} {
		if !strings.Contains(diags, want) {
			t.Fatalf("expected DiagWriter to capture %q from Stage 4 passes, got:\n%s", want, diags)
		}
	}

	mainFn := out.Func("example.com/e2e.Main")
	dump := mainFn.String()

	if strings.Contains(dump, "IfaceCall") {
		t.Fatalf("stage 4.1 devirtualize failed to eliminate OpIfaceCall:\n%s", dump)
	}
	if strings.Contains(dump, "(*example.com/e2e.FastSum).Sum") {
		t.Fatalf("stage 4.2 inline failed to inline devirtualized multi-block (*FastSum).Sum:\n%s", dump)
	}
	if strings.Contains(dump, "HeapAlloc") {
		t.Fatalf("stage 4.3 escape failed to promote non-escaping HeapAlloc to Alloc:\n%s", dump)
	}
	if !strings.Contains(dump, "Alloc <(*int64,mem)>") {
		t.Fatalf("expected promoted stack OpAlloc in Main:\n%s", dump)
	}
	// Only the spec-required nil-interface check on unguarded parameter r
	// (OpNilCheck on OpIfaceType) may remain; the inlined OpNilCheck on the
	// promoted stack OpAlloc MUST be eliminated by Stage 4.4 prove.
	nilChecks := 0
	for bi := range mainFn.NumBlocks() {
		b := mainFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpNilCheck {
				nilChecks++
				if v.NumArgs() == 0 || v.Arg(0).Op() != goir.OpIfaceType {
					t.Fatalf("stage 4.4 prove failed to eliminate non-interface NilCheck %s:\n%s", v.LongString(), dump)
				}
			}
		}
	}
	if nilChecks != 1 {
		t.Fatalf("expected exactly 1 surviving NilCheck (for unguarded interface param r), got %d:\n%s", nilChecks, dump)
	}
	if strings.Contains(dump, "BoundsCheck") {
		t.Fatalf("stage 4.4 prove failed to eliminate loop BoundsCheck:\n%s", dump)
	}

	// Verify OpAlloc has FlagNoScan and OpIndexAddr has FlagInBounds.
	foundNoScanAlloc := false
	foundInBoundsIndex := false
	for bi := range mainFn.NumBlocks() {
		b := mainFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpAlloc && v.IsNoScan() {
				foundNoScanAlloc = true
			}
			if v.Op() == goir.OpIndexAddr && v.IsInBounds() {
				foundInBoundsIndex = true
			}
		}
	}
	if !foundNoScanAlloc {
		t.Fatalf("expected promoted OpAlloc to carry FlagNoScan:\n%s", dump)
	}
	if !foundInBoundsIndex {
		t.Fatalf("expected loop OpIndexAddr to carry FlagInBounds:\n%s", dump)
	}

	// Parent src remains untouched; Untouched sibling remains zero-cloned in out.
	if !strings.Contains(src.Func("example.com/e2e.Main").String(), "IfaceCall") {
		t.Fatal("parent src package was mutated")
	}
	if out.OwnsFunc(out.Func("example.com/e2e.Untouched")) {
		t.Fatal("untouched sibling function must remain zero-cloned across all Stage 4 passes")
	}
}
