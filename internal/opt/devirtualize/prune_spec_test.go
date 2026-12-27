package devirtualize_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

// TestPrunedCallerDoesNotSynthesizeSpecClone verifies that an IPA-pruned dead
// function calling a higher-order helper with an otherwise-reachable static
// callback never synthesizes an orphan top-level $spec.* function that would
// survive lowering and poison cross-entry cached objects.
func TestPrunedCallerDoesNotSynthesizeSpecClone(t *testing.T) {
	p := goir.NewPackage("example.com/prunespec", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Reachable callback (kept alive by an unrelated live caller).
	pfb := p.NewFuncBuilder("example.com/prunespec.PureCB", cbT)
	pfb.NewBlock().Set(goir.Ret(pfb.Param(0)))
	_ = p.AddFunc(pfb)

	// Higher-order helper Apply(cb, x).
	applySig := p.AddFuncType([]goir.TypeID{cbT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	afb := p.NewFuncBuilder("example.com/prunespec.Apply", applySig)
	ab0 := afb.NewBlock()
	res, _ := ab0.AddMemOp(goir.OpCallIndirect, afb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, afb.Param(0), afb.Param(1))
	ab0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(afb)

	symCB := p.AddSymbol("example.com/prunespec.PureCB")
	symApply := p.AddSymbol("example.com/prunespec.Apply")

	// Live root calls PureCB directly (so PureCB is reachable and non-suspending),
	// but NEVER calls DeadCaller.
	liveSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	lfb := p.NewFuncBuilder("example.com/prunespec.LiveRoot", liveSig)
	lb0 := lfb.NewBlock()
	lr, _ := lb0.AddCall(lfb.InitMem(), symCB, []goir.TypeID{i64}, lfb.Param(0))
	lb0.Set(goir.Ret(lr[0].ID()))
	_ = p.AddFunc(lfb)

	// Unreachable dead caller passes PureCB to Apply.
	dfb := p.NewFuncBuilder("example.com/prunespec.DeadCaller", liveSig)
	db0 := dfb.NewBlock()
	cbRef := db0.AddOp(goir.OpFuncAddr, cbT, 0, 0, symCB, 0)
	dr, _ := db0.AddCall(dfb.InitMem(), symApply, []goir.TypeID{i64}, cbRef.ID(), dfb.Param(0))
	db0.Set(goir.Ret(dr[0].ID()))
	_ = p.AddFunc(dfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/prunespec",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/prunespec.LiveRoot", IsRoot: true, DirectCalls: []string{"example.com/prunespec.PureCB"}},
			{Sym: "example.com/prunespec.DeadCaller", DirectCalls: []string{"example.com/prunespec.Apply"}, DataRefs: []string{"example.com/prunespec.PureCB"}},
			{Sym: "example.com/prunespec.Apply", HasIndirectCall: true},
			{Sym: "example.com/prunespec.PureCB"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/prunespec"})

	if facts.Func("example.com/prunespec.DeadCaller").Reachable() {
		t.Fatal("precondition: DeadCaller must be pruned unreachable")
	}
	if !facts.Func("example.com/prunespec.PureCB").Reachable() || facts.Func("example.com/prunespec.PureCB").MaySuspend() {
		t.Fatal("precondition: PureCB must be reachable and non-suspending")
	}

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	for fi := range work.NumFuncs() {
		sym := work.FuncAt(fi).Sym()
		if strings.Contains(sym, ".$spec.") {
			t.Fatalf("pruned DeadCaller unexpectedly synthesized orphan specialized function %q", sym)
		}
	}
}
