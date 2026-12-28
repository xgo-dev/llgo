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

	// 1. When reflect.MakeFunc is reachable in a closed type domain without
	//    boxing sigUser or calling user reflect.FuncOf, neither sigUser nor
	//    internal/sync's compiler-synthesized keyHash/valEqual hooks can be
	//    produced by MakeFunc, so both stay MaySuspend == false while remaining
	//    MaySafepoint == true.
	pf := Analyze(build(false, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pf.Func("internal/sync.HashTrieLoad").MaySuspend() {
		t.Fatal("HashTrieLoad must stay MaySuspend == false for compiler-synthesized keyHash/valEqual")
	}
	if !pf.Func("internal/sync.HashTrieLoad").MaySafepoint() {
		t.Fatal("HashTrieLoad must remain MaySafepoint == true")
	}
	if pf.Func("main.callUser").MaySuspend() || pf.FuncSigMaySuspendForPkg("main", sigUser) {
		t.Fatal("unboxed sigUser without user FuncOf must stay MaySuspend == false when MakeFunc is scoped")
	}
	if !pf.Func("main.callUser").MaySafepoint() {
		t.Fatal("main.callUser must remain MaySafepoint == true")
	}

	// 2. Boxing sigUser or calling user reflect.FuncOf flips main.callUser to
	//    MaySuspend == true while internal/sync hooks remain non-suspending.
	pfBoxUser := Analyze(build(true, false), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfBoxUser.Func("main.callUser").MaySuspend() || !pfBoxUser.FuncSigMaySuspendForPkg("main", sigUser) {
		t.Fatal("visible sigUser must flip to MaySuspend == true when reflect.MakeFunc is reachable")
	}
	if pfBoxUser.Func("internal/sync.HashTrieLoad").MaySuspend() {
		t.Fatal("HashTrieLoad must stay MaySuspend == false when sigUser is visible")
	}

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

func TestRuntimeUnsafeIndirectAlwaysMaySuspend(t *testing.T) {
	const (
		sigReflectABI = "func(uintptr,uintptr,uintptr,uintptr)->(uintptr,uintptr)"
		sigFinalizer  = "func(unsafe.Pointer)->()"
		sigMapHash    = "func(unsafe.Pointer,uintptr)->(uintptr)"
	)
	salt := sha256.Sum256([]byte("runtime-unsafe-indirect-salt"))

	for _, withMakeFunc := range []bool{false, true} {
		mainCalls := []string{"runtime.reflectcall", "runtime.gcFinalizerLoop", "runtime.mapaccess1"}
		if withMakeFunc {
			mainCalls = append(mainCalls, "reflect.MakeFunc")
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"runtime", "reflect"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: mainCalls,
					BoxedTypes:  []string{`N("main.Item")`},
				},
			},
		}
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:            "runtime.reflectcall",
					DirectCalls:    []string{"runtime.rtReflectCallDispatch"},
					LocalSafepoint: true,
				},
				{
					Sym:              "runtime.rtReflectCallDispatch",
					IndirectCallSigs: []string{sigReflectABI},
					LocalSafepoint:   true,
				},
				{
					Sym:            "runtime.gcFinalizerLoop",
					DirectCalls:    []string{"runtime.gcInvokeFinalizer"},
					LocalSafepoint: true,
				},
				{
					Sym:              "runtime.gcInvokeFinalizer",
					IndirectCallSigs: []string{sigFinalizer},
					LocalSafepoint:   true,
				},
				{
					// rtcontract.IsNonSuspendingRuntimeIndirect omits mapaccess1's
					// indirect call from IndirectCallSigs during summary build.
					Sym:            "runtime.mapaccess1",
					LocalSafepoint: true,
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

		pf := Analyze([]*goir.RawSummary{mainSum, rtSum, reflectSum}, PlanOptions{
			EntryID:         "main",
			BuildConfigSalt: salt,
		})
		for _, sym := range []string{
			"runtime.rtReflectCallDispatch",
			"runtime.reflectcall",
			"runtime.gcInvokeFinalizer",
			"runtime.gcFinalizerLoop",
		} {
			if !pf.Func(sym).MaySuspend() {
				t.Fatalf("withMakeFunc=%v: %s must have MaySuspend == true (unsafe type-punned ABI indirect call)", withMakeFunc, sym)
			}
			if !pf.Func(sym).MayPanic() {
				t.Fatalf("withMakeFunc=%v: %s must have MayPanic == true", withMakeFunc, sym)
			}
		}
		if !pf.FuncSigMaySuspendForPkg("runtime", sigReflectABI) || !pf.FuncSigMayPanicForPkg("runtime", sigReflectABI) {
			t.Fatalf("withMakeFunc=%v: runtime FuncSigMaySuspend/MayPanic must stay conservatively true", withMakeFunc)
		}
		if pf.Func("runtime.mapaccess1").MaySuspend() {
			t.Fatalf("withMakeFunc=%v: runtime.mapaccess1 must remain MaySuspend == false", withMakeFunc)
		}

		// Verify ValueMaySuspend agrees for runtime.rtReflectCallDispatch vs runtime.mapaccess1.
		rtPkg := goir.NewPackage("runtime", 8, 8)
		uptrT := rtPkg.AddBasicType(goir.TypeUintptr)
		upT := rtPkg.AddBasicType(goir.TypeUnsafePtr)
		fnDispatchT := rtPkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT, uptrT}, []goir.TypeID{uptrT, uptrT}, 0, false)
		fbDisp := rtPkg.NewFuncBuilder("runtime.rtReflectCallDispatch", rtPkg.AddFuncType([]goir.TypeID{fnDispatchT, uptrT}, nil, 0, false))
		b0 := fbDisp.AddBlock()
		m0 := fbDisp.InitMem()
		fnP, a0 := fbDisp.Param(0), fbDisp.Param(1)
		resDisp, _ := fbDisp.Block(b0).AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{uptrT, uptrT}, fnP, a0, a0, a0, a0)
		dispCallID := resDisp[0].ArgID(0)
		fbDisp.SetBlock(b0, goir.Ret())
		rtPkg.AddFunc(fbDisp)

		fnHashT := rtPkg.AddFuncType([]goir.TypeID{upT, uptrT}, []goir.TypeID{uptrT}, 0, false)
		fbMap := rtPkg.NewFuncBuilder("runtime.mapaccess1", rtPkg.AddFuncType([]goir.TypeID{fnHashT, upT, uptrT}, nil, 0, false))
		mb0 := fbMap.AddBlock()
		mm0 := fbMap.InitMem()
		resMap, _ := fbMap.Block(mb0).AddMemOp(goir.OpCallIndirect, mm0, 0, 0, 0, []goir.TypeID{uptrT}, fbMap.Param(0), fbMap.Param(1), fbMap.Param(2))
		mapCallID := resMap[0].ArgID(0)
		fbMap.SetBlock(mb0, goir.Ret())
		rtPkg.AddFunc(fbMap)

		if err := rtPkg.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		dispFn := rtPkg.Func("runtime.rtReflectCallDispatch")
		if !ValueMaySuspend(rtPkg, dispFn, dispFn.Value(dispCallID), pf, nil, false) {
			t.Fatalf("withMakeFunc=%v: ValueMaySuspend(rtReflectCallDispatch OpCallIndirect) = false, want true", withMakeFunc)
		}
		mapFn := rtPkg.Func("runtime.mapaccess1")
		if ValueMaySuspend(rtPkg, mapFn, mapFn.Value(mapCallID), pf, nil, false) {
			t.Fatalf("withMakeFunc=%v: ValueMaySuspend(mapaccess1 OpCallIndirect, sig=%s) = true, want false", withMakeFunc, sigMapHash)
		}
	}
}
