package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestSignaturePartitionedIndirectCallMaySuspend(t *testing.T) {
	const (
		sigCmp  = "func(int64,int64)->(int64)"
		sigTask = "func()->()"
	)

	buildSummaries := func(addSuspendingCmp bool, callMakeFunc bool) []*goir.RawSummary {
		mainCalls := []string{"example.com/lib.SortWith", "example.com/lib.RunTask"}
		if callMakeFunc {
			mainCalls = append(mainCalls, "reflect.MakeFunc")
		}
		mainFVs := []goir.FuncSigTarget{
			{SigKey: sigCmp, TargetSym: "main.cmpPure"},
			{SigKey: sigTask, TargetSym: "main.taskBlock"},
		}
		mainDataRefs := []string{"main.cmpPure", "main.taskBlock"}
		mainFuncs := []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: mainCalls,
				DataRefs:    mainDataRefs,
				FuncValSigs: mainFVs,
			},
			{Sym: "main.cmpPure"},
			{Sym: "main.taskBlock", LocalSuspend: true, LocalSafepoint: true},
		}
		if addSuspendingCmp {
			mainFuncs[0].DataRefs = append(mainFuncs[0].DataRefs, "main.cmpBlock")
			mainFuncs[0].FuncValSigs = append(mainFuncs[0].FuncValSigs,
				goir.FuncSigTarget{SigKey: sigCmp, TargetSym: "main.cmpBlock"})
			mainFuncs = append(mainFuncs, goir.FuncSummary{
				Sym:            "main.cmpBlock",
				LocalSuspend:   true,
				LocalSafepoint: true,
			})
		}

		libSum := &goir.RawSummary{
			PkgPath: "example.com/lib",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:              "example.com/lib.SortWith",
					IndirectCallSigs: []string{sigCmp},
					LocalSafepoint:   true,
				},
				{
					Sym:              "example.com/lib.RunTask",
					IndirectCallSigs: []string{sigTask},
					LocalSafepoint:   true,
				},
			},
		}
		reflectSum := &goir.RawSummary{
			PkgPath: "reflect",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "reflect.MakeFunc", LocalSafepoint: true},
			},
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/lib"}},
			Funcs:   mainFuncs,
		}
		return []*goir.RawSummary{mainSum, libSum, reflectSum}
	}

	salt := sha256.Sum256([]byte("indirect-sig-salt"))

	// 1. Closed world: sigCmp has only pure targets, sigTask has a suspending target.
	pfPure := Analyze(buildSummaries(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfPure.Func("example.com/lib.SortWith").MaySuspend() {
		t.Fatal("SortWith should have MaySuspend=false when all sigCmp targets are non-suspending")
	}
	if !pfPure.Func("example.com/lib.SortWith").MaySafepoint() {
		t.Fatal("SortWith must remain MaySafepoint=true across indirect calls")
	}
	if pfPure.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("FuncSigMaySuspendForPkg(sigCmp) = true, want false")
	}
	if !pfPure.Func("example.com/lib.RunTask").MaySuspend() {
		t.Fatal("RunTask must have MaySuspend=true when sigTask has a suspending closure")
	}
	if !pfPure.FuncSigMaySuspendForPkg("example.com/lib", sigTask) {
		t.Fatal("FuncSigMaySuspendForPkg(sigTask) = false, want true")
	}

	// Binary PlanCache codec must preserve FuncSigMaySuspendForPkg.
	raw, err := pfPure.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	decoded, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if decoded.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("decoded FuncSigMaySuspendForPkg(sigCmp) = true, want false")
	}
	if !decoded.FuncSigMaySuspendForPkg("example.com/lib", sigTask) {
		t.Fatal("decoded FuncSigMaySuspendForPkg(sigTask) = false, want true")
	}

	// 2. Adding a suspending closure of sigCmp flips SortWith -> MaySuspend=true and invalidates SliceHash.
	pfSusp := Analyze(buildSummaries(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfSusp.Func("example.com/lib.SortWith").MaySuspend() {
		t.Fatal("SortWith must flip to MaySuspend=true when a suspending sigCmp target becomes reachable")
	}
	if !pfSusp.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("FuncSigMaySuspendForPkg(sigCmp) must flip to true")
	}
	if pfSusp.SliceHash("example.com/lib") == pfPure.SliceHash("example.com/lib") {
		t.Fatal("SliceHash(example.com/lib) must invalidate when sigCmp flips to MaySuspend=true")
	}

	// 3. PluginHostOpenWorld, KeepAllSafeStd, and reachable reflect.MakeFunc fall back conservatively.
	pfOpen := Analyze(buildSummaries(false, false), PlanOptions{
		EntryID:             "main",
		BuildConfigSalt:     salt,
		PluginHostOpenWorld: true,
	})
	if !pfOpen.Func("example.com/lib.SortWith").MaySuspend() || !pfOpen.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("PluginHostOpenWorld must treat indirect calls conservatively as MaySuspend=true")
	}

	pfShared := Analyze(buildSummaries(false, false), PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
		KeepAllSafeStd:  []string{"example.com/lib"},
	})
	if !pfShared.Func("example.com/lib.SortWith").MaySuspend() || !pfShared.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("KeepAllSafeStd shared packages must treat indirect calls conservatively as MaySuspend=true")
	}

	pfMakeFunc := Analyze(buildSummaries(false, true), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfMakeFunc.Func("example.com/lib.SortWith").MaySuspend() || !pfMakeFunc.FuncSigMaySuspendForPkg("example.com/lib", sigCmp) {
		t.Fatal("reachable reflect.MakeFunc must disable closed-world signature partitioning")
	}
}
