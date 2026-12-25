package ipa_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestStaticFuncTableReachabilityAndClosedFuncValSigs(t *testing.T) {
	const sigKey = "func()->(int)"

	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Reach: &goir.ReachSummary{
			InitPure: true,
			SymbolRefs: map[string][]string{
				"example.com/dep.LiveTable": {"example.com/dep.LiveSusp"},
				"example.com/dep.DeadTable": {"example.com/dep.DeadSusp"},
			},
			GlobalFuncValSigs: map[string][]goir.FuncSigTarget{
				"example.com/dep.LiveTable": {{SigKey: sigKey, TargetSym: "example.com/dep.LiveSusp"}},
				"example.com/dep.DeadTable": {{SigKey: sigKey, TargetSym: "example.com/dep.DeadSusp"}},
			},
			InitStmts: []goir.InitStmtSummary{
				{Pure: true, Defines: []string{"example.com/dep.LiveTable"}, Refs: []string{"example.com/dep.LiveSusp"}},
				{Pure: true, Defines: []string{"example.com/dep.DeadTable"}, Refs: []string{"example.com/dep.DeadSusp"}},
			},
		},
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/dep.init"},
			{Sym: "example.com/dep.LiveSusp", LocalSuspend: true, LocalMayPanic: true},
			{Sym: "example.com/dep.DeadSusp", LocalSuspend: true, LocalMayPanic: true},
		},
	}

	// Case 1: main references ONLY LiveTable (DeadTable is unreachable).
	mainLive := &goir.RawSummary{
		PkgPath: "main",
		Reach: &goir.ReachSummary{
			InitPure: true,
			Imports:  []string{"example.com/dep"},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:              "main.main",
				IsRoot:           true,
				DataRefs:         []string{"example.com/dep.LiveTable"},
				IndirectCallSigs: []string{sigKey},
			},
		},
	}

	pfLive := ipa.Analyze([]*goir.RawSummary{mainLive, depSum}, ipa.PlanOptions{EntryID: "main"})
	if !pfLive.Func("example.com/dep.LiveSusp").Reachable() {
		t.Fatal("expected LiveSusp reachable through LiveTable")
	}
	if pfLive.Func("example.com/dep.DeadSusp").Reachable() {
		t.Fatal("unreachable DeadTable must NOT mark DeadSusp reachable")
	}
	depFacts, ok := pfLive.PkgFacts("example.com/dep")
	if !ok || !slices.Equal(depFacts.PrunedInitStmts, []uint32{1}) {
		t.Fatalf("expected DeadTable init stmt [1] pruned, got ok=%v pruned=%v", ok, depFacts.PrunedInitStmts)
	}
	// Because LiveTable IS reachable and holds LiveSusp (LocalSuspend=true, LocalMayPanic=true),
	// main.main's typed indirect call on sigKey MUST observe MaySuspend=true and MayPanic=true!
	if !pfLive.Func("main.main").MaySuspend() {
		t.Fatal("main.main indirect call through reachable static LiveTable must propagate MaySuspend=true")
	}
	if !pfLive.Func("main.main").MayPanic() {
		t.Fatal("main.main indirect call through reachable static LiveTable must propagate MayPanic=true")
	}

	// Case 2: main does NOT reference LiveTable or DeadTable (only calls pure local func via indirect sigKey).
	mainDeadOnly := &goir.RawSummary{
		PkgPath: "main",
		Reach: &goir.ReachSummary{
			InitPure: true,
			Imports:  []string{"example.com/dep"},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:              "main.main",
				IsRoot:           true,
				DataRefs:         []string{"main.pureFn"},
				FuncValSigs:      []goir.FuncSigTarget{{SigKey: sigKey, TargetSym: "main.pureFn"}},
				IndirectCallSigs: []string{sigKey},
			},
			{Sym: "main.pureFn"},
		},
	}
	pfDead := ipa.Analyze([]*goir.RawSummary{mainDeadOnly, depSum}, ipa.PlanOptions{EntryID: "main"})
	if pfDead.Func("example.com/dep.LiveSusp").Reachable() || pfDead.Func("example.com/dep.DeadSusp").Reachable() {
		t.Fatal("unreachable static tables must NOT mark LiveSusp or DeadSusp reachable")
	}
	if pfDead.Func("main.main").MaySuspend() {
		t.Fatal("unreachable static tables must NOT taint main.main with MaySuspend=true")
	}
	if pfDead.Func("main.main").MayPanic() {
		t.Fatal("unreachable static tables must NOT taint main.main with MayPanic=true")
	}
}
