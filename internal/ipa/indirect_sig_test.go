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

func TestReflectMakeFuncScopedIndirectSigPartitioning(t *testing.T) {
	const (
		sigHash  = "func(unsafe.Pointer,uintptr)->(uintptr)"
		sigEqual = "func(unsafe.Pointer,unsafe.Pointer)->(bool)"
		sigUser  = "func(int64)->(int64)"
	)
	salt := sha256.Sum256([]byte("makefunc-scoped-sig-salt"))

	build := func(boxUserSig, userCallsFuncOf bool) []*goir.RawSummary {
		mainBoxed := []string{`N("main.Model")`}
		if boxUserSig {
			mainBoxed = append(mainBoxed, sigUser)
		}
		mainCalls := []string{"internal/sync.HashTrieLoad", "main.callUser", "reflect.MakeFunc", "(*reflect.rtype).Method"}
		if userCallsFuncOf {
			mainCalls = append(mainCalls, "reflect.FuncOf")
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"internal/sync", "reflect"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: mainCalls,
					DataRefs:    []string{"main.hashImpl", "main.eqImpl", "main.userImpl"},
					BoxedTypes:  mainBoxed,
					FuncValSigs: []goir.FuncSigTarget{
						{SigKey: sigHash, TargetSym: "main.hashImpl"},
						{SigKey: sigEqual, TargetSym: "main.eqImpl"},
						{SigKey: sigUser, TargetSym: "main.userImpl"},
					},
				},
				{Sym: "main.hashImpl"},
				{Sym: "main.eqImpl"},
				{Sym: "main.userImpl"},
				{Sym: "main.callUser", IndirectCallSigs: []string{sigUser}, LocalSafepoint: true},
			},
		}
		syncSum := &goir.RawSummary{
			PkgPath: "internal/sync",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:              "internal/sync.HashTrieLoad",
					IndirectCallSigs: []string{sigHash, sigEqual},
					LocalSafepoint:   true,
				},
			},
		}
		reflectSum := &goir.RawSummary{
			PkgPath: "reflect",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "reflect.MakeFunc", LocalSafepoint: true},
				{Sym: "reflect.FuncOf", LocalSafepoint: true},
				{Sym: "(*reflect.rtype).Method", DirectCalls: []string{"reflect.FuncOf"}, LocalSafepoint: true},
			},
		}
		return []*goir.RawSummary{mainSum, syncSum, reflectSum}
	}

	// 1. Closed type domain with MakeFunc + rtype.Method->FuncOf:
	//    runtime hash/equal signatures (basic param 0, not in visibleTypes) stay closed & MaySuspend=false.
	pf := Analyze(build(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pf.Func("internal/sync.HashTrieLoad").MaySuspend() {
		t.Fatal("HashTrieLoad must stay MaySuspend == false when MakeFunc cannot produce hash/equal sigs")
	}
	if pf.FuncSigMaySuspendForPkg("internal/sync", sigHash) || pf.FuncSigMaySuspendForPkg("internal/sync", sigEqual) {
		t.Fatal("sigHash and sigEqual must stay closed and non-suspending")
	}

	// 2. Boxing sigUser puts it in visibleTypes -> sigUser flips to MaySuspend=true while hash/equal stay false.
	pfBoxUser := Analyze(build(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfBoxUser.Func("main.callUser").MaySuspend() || !pfBoxUser.FuncSigMaySuspendForPkg("main", sigUser) {
		t.Fatal("visible sigUser must flip to MaySuspend == true when reflect.MakeFunc is reachable")
	}
	if pfBoxUser.Func("internal/sync.HashTrieLoad").MaySuspend() {
		t.Fatal("HashTrieLoad must stay MaySuspend == false when only sigUser is visible")
	}

	// 3. Even if abi.MapType boxes sigHash directly or user code calls reflect.FuncOf,
	//    internal/sync's compiler-generated keyHash/valEqual remain non-suspending (while
	//    user indirect calls conservatively flip to MaySuspend == true).
	pfUserFuncOf := Analyze(build(false, true), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfUserFuncOf.Func("internal/sync.HashTrieLoad").MaySuspend() {
		t.Fatal("internal/sync.HashTrieLoad must stay MaySuspend == false for compiler-synthesized keyHash/valEqual")
	}
	if !pfUserFuncOf.Func("internal/sync.HashTrieLoad").MaySafepoint() {
		t.Fatal("internal/sync.HashTrieLoad must remain MaySafepoint == true")
	}
	if !pfUserFuncOf.Func("main.callUser").MaySuspend() || !pfUserFuncOf.FuncSigMaySuspendForPkg("main", sigUser) {
		t.Fatal("user reflect.FuncOf + MakeFunc must conservatively mark main.callUser MaySuspend == true")
	}
}
