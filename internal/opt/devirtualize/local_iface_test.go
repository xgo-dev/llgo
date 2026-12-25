package devirtualize_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestDevirtualizeLocalConcreteMakeIfaceAndPhi verifies post-inline
// IfaceOnly local concrete OpMakeIface resolution across:
//   - Pointer receiver through a const-dead OpPhi merge (skipping dead pred);
//   - Value receiver on a named struct;
//   - Unexported package-qualified method slot (matching & non-matching pkg);
//   - Mismatching OpPhi concrete types (must stay OpIfaceCall).
func TestDevirtualizeLocalConcreteMakeIfaceAndPhi(t *testing.T) {
	pkg := goir.NewPackage("example.com/localdev", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	boxA := pkg.AddStructType("example.com/localdev.BoxA", []goir.FieldDesc{{Name: "X", TypeID: i64}})
	boxB := pkg.AddStructType("example.com/localdev.BoxB", []goir.FieldDesc{{Name: "Y", TypeID: i64}})
	ptrA := pkg.AddPointerType(boxA)
	ptrB := pkg.AddPointerType(boxB)
	ifcT := pkg.AddInterfaceType("example.com/localdev.Runner", []goir.MethodDesc{
		{Name: "Run", SigID: pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)},
		{Name: "run", PkgPath: "example.com/localdev", SigID: pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)},
	})

	// Methods on *BoxA and BoxB (value receiver).
	fbAM := pkg.NewFuncBuilder("(*example.com/localdev.BoxA).Run", pkg.AddFuncType([]goir.TypeID{ptrA}, []goir.TypeID{i64}, directive.CallConvGo, false))
	fbAM.NewBlock().Set(goir.Ret(fbAM.Block(0).AddConstInt(i64, 1).ID()))
	pkg.AddFunc(fbAM)

	fbAu := pkg.NewFuncBuilder("(*example.com/localdev.BoxA).run", pkg.AddFuncType([]goir.TypeID{ptrA}, []goir.TypeID{i64}, directive.CallConvGo, false))
	fbAu.NewBlock().Set(goir.Ret(fbAu.Block(0).AddConstInt(i64, 2).ID()))
	pkg.AddFunc(fbAu)

	fbBM := pkg.NewFuncBuilder("(example.com/localdev.BoxB).Run", pkg.AddFuncType([]goir.TypeID{boxB}, []goir.TypeID{i64}, directive.CallConvGo, false))
	fbBM.NewBlock().Set(goir.Ret(fbBM.Block(0).AddConstInt(i64, 3).ID()))
	pkg.AddFunc(fbBM)

	pkg.NewFunc("example.com/localdev.Fallback", pkg.AddFuncType(nil, []goir.TypeID{ifcT}, directive.CallConvGo, false))
	symFallback := pkg.InternSymbol("example.com/localdev.Fallback")

	// 1. Dead-branch OpPhi merging Fallback() [dead] and OpMakeIface(*BoxA) [live],
	//    calling both exported Run() and package-qualified run().
	fbPhi := pkg.NewFuncBuilder("example.com/localdev.PhiDeadBranch", pkg.AddFuncType([]goir.TypeID{ptrA}, []goir.TypeID{i64}, directive.CallConvGo, false))
	b0 := fbPhi.NewBlock()
	bDead := fbPhi.NewBlock()
	bLive := fbPhi.NewBlock()
	bJoin := fbPhi.NewBlock()
	b0.Set(goir.If(b0.AddConstInt(boolT, 0).ID(), bDead.BlockID(), bLive.BlockID()))
	deadV, dm1 := bDead.AddCall(fbPhi.InitMem(), symFallback, []goir.TypeID{ifcT})
	bDead.Set(goir.Plain(bJoin.BlockID()))
	liveV, lm1 := bLive.AddMemOp(goir.OpMakeIface, fbPhi.InitMem(), 0, 0, ptrA, []goir.TypeID{ifcT}, fbPhi.Param(0))
	bLive.Set(goir.Plain(bJoin.BlockID()))
	jm := bJoin.AddPhi(pkg.MemType(), dm1.ID(), lm1.ID())
	jp := bJoin.AddPhi(ifcT, deadV[0].ID(), liveV[0].ID())
	slotRun := pkg.InternSymbol("Run()(int64)")
	slotUnexp := pkg.InternSymbol("example.com/localdev.run()(int64)")
	r1, jm1 := bJoin.AddMemOp(goir.OpIfaceCall, jm.ID(), 0, slotRun, 0, []goir.TypeID{i64}, jp.ID())
	r2, _ := bJoin.AddMemOp(goir.OpIfaceCall, jm1.ID(), 0, slotUnexp, 0, []goir.TypeID{i64}, jp.ID())
	bJoin.Set(goir.Ret(bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r1[0].ID(), r2[0].ID()).ID()))
	pkg.AddFunc(fbPhi)

	// 2. Value receiver BoxB direct OpMakeIface + OpCall (skipped because IfaceOnly: true).
	fbVal := pkg.NewFuncBuilder("example.com/localdev.ValueRecv", pkg.AddFuncType([]goir.TypeID{boxB}, []goir.TypeID{i64}, directive.CallConvGo, false))
	vb0 := fbVal.NewBlock()
	vifc, vm1 := vb0.AddMemOp(goir.OpMakeIface, fbVal.InitMem(), 0, 0, 0, []goir.TypeID{ifcT}, fbVal.Param(0))
	vr, _ := vb0.AddMemOp(goir.OpIfaceCall, vm1.ID(), 0, slotRun, 0, []goir.TypeID{i64}, vifc[0].ID())
	vb0.Set(goir.Ret(vr[0].ID()))
	pkg.AddFunc(fbVal)

	// 3. Live OpPhi merging *BoxA and *BoxB -> mismatching concrete types MUST NOT devirt via local MakeIface.
	fbMix := pkg.NewFuncBuilder("example.com/localdev.MixedPhi", pkg.AddFuncType([]goir.TypeID{boolT, ptrA, ptrB}, []goir.TypeID{i64}, directive.CallConvGo, false))
	mb0 := fbMix.NewBlock()
	mb1 := fbMix.NewBlock()
	mb2 := fbMix.NewBlock()
	mbJ := fbMix.NewBlock()
	mb0.Set(goir.If(fbMix.Param(0), mb1.BlockID(), mb2.BlockID()))
	ma, mm1 := mb1.AddMemOp(goir.OpMakeIface, fbMix.InitMem(), 0, 0, ptrA, []goir.TypeID{ifcT}, fbMix.Param(1))
	mb1.Set(goir.Plain(mbJ.BlockID()))
	mb, mm2 := mb2.AddMemOp(goir.OpMakeIface, fbMix.InitMem(), 0, 0, ptrB, []goir.TypeID{ifcT}, fbMix.Param(2))
	mb2.Set(goir.Plain(mbJ.BlockID()))
	mm := mbJ.AddPhi(pkg.MemType(), mm1.ID(), mm2.ID())
	mp := mbJ.AddPhi(ifcT, ma[0].ID(), mb[0].ID())
	mr, _ := mbJ.AddMemOp(goir.OpIfaceCall, mm.ID(), 0, slotRun, 0, []goir.TypeID{i64}, mp.ID())
	mbJ.Set(goir.Ret(mr[0].ID()))
	pkg.AddFunc(fbMix)

	pkg.Freeze()
	// Provide empty RTA facts so ONLY local concrete OpMakeIface resolution can fire.
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/localdev",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/localdev.PhiDeadBranch", IsRoot: true},
			{Sym: "example.com/localdev.ValueRecv", IsRoot: true},
			{Sym: "example.com/localdev.MixedPhi", IsRoot: true},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/localdev"})

	work := pkg.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{IfaceOnly: true}); err != nil {
		t.Fatalf("devirtualize.Run(IfaceOnly): %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	countOps := func(fn goir.Func) (directs map[string]int, ifaces int) {
		directs = make(map[string]int)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpCall {
					directs[v.SymName()]++
				} else if v.Op() == goir.OpIfaceCall {
					ifaces++
				}
			}
		}
		return directs, ifaces
	}

	dPhi, iPhi := countOps(work.Func("example.com/localdev.PhiDeadBranch"))
	if iPhi != 0 || dPhi["(*example.com/localdev.BoxA).Run"] != 1 || dPhi["(*example.com/localdev.BoxA).run"] != 1 {
		t.Fatalf("PhiDeadBranch unexpected devirt result: directs=%v ifaces=%d", dPhi, iPhi)
	}

	dVal, iVal := countOps(work.Func("example.com/localdev.ValueRecv"))
	if iVal != 0 || dVal["(example.com/localdev.BoxB).Run"] != 1 {
		t.Fatalf("ValueRecv unexpected devirt result: directs=%v ifaces=%d", dVal, iVal)
	}

	_, iMix := countOps(work.Func("example.com/localdev.MixedPhi"))
	if iMix != 1 {
		t.Fatalf("MixedPhi should keep OpIfaceCall (got %d)", iMix)
	}
}
