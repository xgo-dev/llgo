package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestNoInterfaceMethodsExcludedFromMethodTableReachability(t *testing.T) {
	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs: []goir.FuncSummary{
			{
				Sym:             "(example.com/dep.T).DirectBad",
				NoInterface:     true,
				InlineCandidate: true,
				InlineBodyHash:  sha256.Sum256([]byte("DirectBad")),
			},
			{
				Sym:         "(example.com/dep.T).UnusedBad",
				NoInterface: true,
			},
			{
				Sym:           "(example.com/dep.T).Good",
				MethodSlotKey: "Good()(int)",
			},
		},
		Reach: &goir.ReachSummary{InitPure: true},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{
			{
				Sym:              "main.main",
				IsRoot:           true,
				DirectCalls:      []string{"(example.com/dep.T).DirectBad"},
				IfaceMethodNames: []string{"UnusedBad()(int)", "Good()(int)"},
				BoxedTypes:       []string{`N("example.com/dep.T")`},
				ReachUses: goir.ReachUses{
					UsesReflect:            true,
					UsesDynamicIfaceAssert: true,
				},
			},
		},
		Reach: &goir.ReachSummary{
			Imports:  []string{"example.com/dep"},
			InitPure: true,
		},
	}

	facts := Analyze([]*goir.RawSummary{depSum, mainSum}, PlanOptions{EntryID: "main"})

	// Directly called //go:nointerface method stays reachable.
	if !facts.Func("(example.com/dep.T).DirectBad").Reachable() {
		t.Fatal("directly called //go:nointerface method must remain reachable")
	}
	// Uncalled //go:nointerface method must NOT be pulled in by UsesReflect or IfaceMethodNames.
	if facts.Func("(example.com/dep.T).UnusedBad").Reachable() {
		t.Fatal("uncalled //go:nointerface method must not be kept reachable by method-table activation")
	}
	// Normal method IS kept reachable under UsesReflect.
	if !facts.Func("(example.com/dep.T).Good").Reachable() {
		t.Fatal("normal method Good must remain reachable under UsesReflect")
	}

	// Verify LiveDefinedFuncsForPkg also respects PolicyNoInterface under NeedsAllMethodTables.
	pkg := goir.NewPackage("example.com/dep", 8, 8)
	tID := pkg.AddStructType("example.com/dep.T", nil)
	iID := pkg.AddBasicType(goir.TypeInt)
	sigID := pkg.AddFuncType([]goir.TypeID{tID}, []goir.TypeID{iID}, 0, false)
	addMethod := func(sym string, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sigID)
		fb.SetPolicy(pol)
		b0 := fb.NewBlock()
		c := b0.AddOp(goir.OpConstInt, iID, ssa.NoValue, 1, 0, 0)
		b0.Set(goir.Ret(c.ID()))
		pkg.AddFunc(fb)
	}
	addMethod("(example.com/dep.T).DirectBad", goir.PolicyNoInterface)
	addMethod("(example.com/dep.T).UnusedBad", goir.PolicyNoInterface)
	addMethod("(example.com/dep.T).Good", 0)

	live := facts.LiveDefinedFuncsForPkg(pkg, nil)
	if live == nil {
		t.Fatal("expected pruned live defined func set for dep")
	}
	if !live["(example.com/dep.T).DirectBad"] {
		t.Fatal("directly called //go:nointerface method missing from live set")
	}
	if live["(example.com/dep.T).UnusedBad"] {
		t.Fatal("uncalled //go:nointerface method leaked into live set under NeedsAllMethodTables")
	}
	if !live["(example.com/dep.T).Good"] {
		t.Fatal("normal method Good missing from live set")
	}

	// Verify ProgramFacts binary codec preserves FuncSummary.NoInterface on inline candidates.
	raw, err := facts.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	decoded, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	cand, ok := decoded.InlineCandidate("(example.com/dep.T).DirectBad")
	if !ok || !cand.NoInterface {
		t.Fatalf("decoded InlineCandidate DirectBad = (%+v, %v), want NoInterface=true", cand, ok)
	}
}
