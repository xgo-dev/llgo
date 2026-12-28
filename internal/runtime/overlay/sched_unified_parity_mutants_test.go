package overlay_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFormalSchedCoreZeroBrainSplitParity enforces 1:1 constant and structural
// parity between internal/runtime/gc/sched_unified_core_model_test.go and the
// live runtime overlay files, proving zero duplicated 5-flag predicates remain
// and verifying all negative-control self-mutants are rejected.
func TestFormalSchedCoreZeroBrainSplitParity(t *testing.T) {
	modelBytes, err := os.ReadFile(filepath.Join("..", "gc", "sched_unified_core_model_test.go"))
	if err != nil {
		t.Fatalf("read formal model: %v", err)
	}
	normalizeLF := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	modelSrc := normalizeLF(string(modelBytes))
	rtDir := filepath.Join("_files", "runtime")
	entries, err := os.ReadDir(rtDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", rtDir, err)
	}
	rtFiles := make(map[string]string)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(rtDir, ent.Name()))
		if rerr != nil {
			t.Fatalf("read %s: %v", ent.Name(), rerr)
		}
		rtFiles[ent.Name()] = normalizeLF(string(b))
	}

	if errs := auditSchedCoreZeroBrainSplit(modelSrc, rtFiles); len(errs) != 0 {
		t.Fatalf("zero-brain-split parity check failed:\n  %s", strings.Join(errs, "\n  "))
	}
	t.Logf("Zero-brain-split parity audit PASSED across %d runtime files (10 constants, 0 duplicated predicates, 1:1 poller/park/preempt transitions)", len(rtFiles))

	cloneMap := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	replaceOnce := func(t *testing.T, files map[string]string, name, oldStr, newStr string) {
		t.Helper()
		src, ok := files[name]
		if !ok {
			t.Fatalf("missing runtime file %s", name)
		}
		if !strings.Contains(src, oldStr) {
			t.Fatalf("mutant needle not found in %s: %q", name, oldStr)
		}
		files[name] = strings.Replace(src, oldStr, newStr, 1)
	}

	mutants := []struct {
		name      string
		mutate    func(t *testing.T, model string, files map[string]string) (string, map[string]string)
		wantMatch string
	}{
		{
			name: "Mutant_ConstantDrift",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched.go", "gExecDirectThread uint32 = 0", "gExecDirectThread uint32 = 9")
				return model, f
			},
			wantMatch: "constant drift",
		},
		{
			name: "Mutant_NeedsDirectMParkInvertedPolarity",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go", "!rtCanSuspendOn(mp, gp)", "rtCanSuspendOn(mp, gp)")
				return model, f
			},
			wantMatch: "rtNeedsDirectMPark must return exact gp != nil && !rtCanSuspendOn(mp, gp)",
		},
		{
			name: "Mutant_NeedsDirectMParkDoubleNegated",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go", "!rtCanSuspendOn(mp, gp)", "!!rtCanSuspendOn(mp, gp)")
				return model, f
			},
			wantMatch: "rtNeedsDirectMPark must return exact gp != nil && !rtCanSuspendOn(mp, gp)",
		},
		{
			name: "Mutant_NetpollReleaseMaskedByOrdinaryPoll",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t}\n\tif ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t} else if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {")
				return model, f
			},
			wantMatch: "rtNetpollReleaseOwner must check external timer waiters independently",
		},
		{
			name: "Mutant_NetpollReleaseMaskedByBoolCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go",
					"if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {",
					"if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); rtPollWaiterCount() == 0 && ext != 0 {")
				return model, f
			},
			wantMatch: "rtNetpollReleaseOwner must check external timer waiters independently",
		},
		{
			name: "Mutant_NetpollReleaseEarlyReturnMasksExtWake",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_main.go",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t}",
					"\tif rtPollWaiterCount() > 0 {\n\t\trtWakeP()\n\t\treturn\n\t}")
				return model, f
			},
			wantMatch: "rtNetpollReleaseOwner must check external timer waiters independently",
		},
		{
			name: "Mutant_ShrinkDetachedMsIncludesForeignM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\tif mp.id >= 0 {\n\t\t\tst := int32(",
					"\t\tif true {\n\t\t\tst := int32(")
				return model, f
			},
			wantMatch: "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with positive mp.id >= 0",
		},
		{
			name: "Mutant_ShrinkDetachedMsInvertedIdGuard",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\tif mp.id >= 0 {\n\t\t\tst := int32(",
					"\t\tif mp.id < 0 {\n\t\t\tst := int32(")
				return model, f
			},
			wantMatch: "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with positive mp.id >= 0",
		},
		{
			name: "Mutant_ShrinkDetachedMsNegatedIdGuard",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\tif mp.id >= 0 {\n\t\t\tst := int32(",
					"\t\tif !(mp.id >= 0) {\n\t\t\tst := int32(")
				return model, f
			},
			wantMatch: "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with positive mp.id >= 0",
		},
		{
			name: "Mutant_SysmonTickDisablesWakeExtPoller",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go", "if needExt {", "if false && needExt {")
				return model, f
			},
			wantMatch: "rtSysmonTick must invoke rtWakeExtPoller under positive needExt",
		},
		{
			name: "Mutant_SysmonTickInvertedNeedExtGuard",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go", "if needExt {", "if !needExt {")
				return model, f
			},
			wantMatch: "rtSysmonTick must invoke rtWakeExtPoller under positive needExt",
		},
		{
			name: "Mutant_ExtTLSGateTryPinOmitsCAS",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"if rtAtomicCas32(&node.tlsGate, 1, 2) {",
					"if true {")
				return model, f
			},
			wantMatch: "rtExtTLSGateTryPin must CAS node.tlsGate 1->2",
		},
		{
			name: "Mutant_ExtTLSGateTryPinReturnsFalse",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"return (*tlsState)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)))), true",
					"return (*tlsState)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)))), false")
				return model, f
			},
			wantMatch: "rtExtTLSGateTryPin must CAS node.tlsGate 1->2 and return (mp.tls, true)",
		},
		{
			name: "Mutant_ExtTLSGateUnpinConditional",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"func rtExtTLSGateUnpin(mp *mState) {\n\tnode := (*gcExtThreadNode)(mp.extNode)\n\trtAtomicStoreSeq32(&node.tlsGate, 1)\n}",
					"func rtExtTLSGateUnpin(mp *mState) {\n\tnode := (*gcExtThreadNode)(mp.extNode)\n\tif mp.tls != nil {\n\t\trtAtomicStoreSeq32(&node.tlsGate, 1)\n\t}\n}")
				return model, f
			},
			wantMatch: "rtExtTLSGateUnpin must unconditionally release node.tlsGate",
		},
		{
			name: "Mutant_PreemptSetSTWReleasesGateBeforeTLSLoad",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"if t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t}\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t}",
					"if t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t}\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtPreemptSetSTW must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_PreemptSetSTWClearsInsteadOfSets",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)",
					"rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)")
				return model, f
			},
			wantMatch: "rtPreemptSetSTW must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_PreemptSetSTWConditionalGateRelease",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"if t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t}\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t}",
					"if t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t} else {\n\t\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t\t}\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtPreemptSetSTW must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_STWParkOmitsEnsureP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "gc_stw.go", "rtEnsurePForGo(mp)", "_ = mp")
				return model, f
			},
			wantMatch: "gcSTWPark must reacquire a valid P via rtEnsurePForGo",
		},
		{
			name: "Mutant_WaitIdlePOmitsExtWake",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtAtomicLoadSeq64(&rtExtWaiters) != 0 {\n\t\trtWakeExtPoller()\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtWaitForIdlePLoop must check rtExtWaiters and wake external poller",
		},
		{
			name: "Mutant_DuplicatedActiveLoopLockedPredicate",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				f["select.go"] += "\nfunc badSelectCheck(mp *mState, gp *g) bool { return mp.activeLoop && gp.lockedCount == 0 }\n"
				return model, f
			},
			wantMatch: "duplicates activeLoop+lockedCount",
		},
		{
			name: "Mutant_LegacyIsMainCoroReintroduced",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				f["netpoll.go"] += "\nfunc badLegacy(gp *g) bool { return gp.isMainCoro != 0 }\n"
				return model, f
			},
			wantMatch: "forbidden legacy identifier isMainCoro",
		},
		{
			name: "Mutant_WakeExtPollerOmitsMainM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				const needle = "if rtAtomicLoadSeq32(&rtMainParked) != 0 {\n\t\trtWakeMainM()\n\t\treturn\n\t}"
				replaceOnce(t, f, "sched_main.go", needle, "")
				return model, f
			},
			wantMatch: "rtWakeExtPoller must wake parked gMainM",
		},
		{
			name: "Mutant_SysmonRevertsToIdleWorkerHeuristic",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go", "rtAtomicLoadSeq32(&rtTimedParkers) == 0", "rtIdleWorkerCount() == 0")
				return model, f
			},
			wantMatch: "rtSysmonNeedsPoller must check rtTimedParkers",
		},
		{
			name: "Mutant_ExtIdleOmitsClearTLS",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go", "rtExtClearTLS(mp)", "_ = mp")
				return model, f
			},
			wantMatch: "rtExtCallbackCleanupBeforeIdle must clear preemption and detach mp.tls",
		},
		{
			name: "Mutant_SysmonScanSkipsForeignM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go",
					"\tfor mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {\n\t\tst := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))",
					"\tfor mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {\n\t\tif mp.id < 0 {\n\t\t\tcontinue\n\t\t}\n\t\tst := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))")
				return model, f
			},
			wantMatch: "rtSysmonScanMs must not blindly skip mp.id < 0",
		},
		{
			name: "Mutant_SysmonRetakeLeaksDetachedMsOnForeignM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go",
					"\t\t\tif mp.id >= 0 {\n\t\t\t\trtAtomicStore32(&mp.inSyscallDetached, 1)\n\t\t\t\trtAtomicXadd32(&rtDetachedMs, 1)\n\t\t\t}",
					"\t\t\trtAtomicStore32(&mp.inSyscallDetached, 1)\n\t\t\trtAtomicXadd32(&rtDetachedMs, 1)")
				return model, f
			},
			wantMatch: "rtSysmonRetakeOne must guard every rtDetachedMs increment with positive mp.id >= 0",
		},
		{
			name: "Mutant_ClearMPOmitsForeignTLSGate",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"func rtClearMP(mp *mState) *pState {\n\tpp := (*pState)(rtAtomicXchgPtr(&mp.p, nil))\n\tif mp.id < 0 {\n\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\tif t != nil {\n\t\t\t\trtAtomicStorePtr(&t.p, nil)\n\t\t\t}\n\t\t\trtExtTLSGateUnpin(mp)\n\t\t}\n\t\treturn pp\n\t}",
					"func rtClearMP(mp *mState) *pState {\n\tpp := (*pState)(rtAtomicXchgPtr(&mp.p, nil))")
				return model, f
			},
			wantMatch: "rtClearMP must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicStorePtr(&t.p, nil) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_ClearMPReleasesGateBeforeTLSLoad",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\tif t != nil {\n\t\t\t\trtAtomicStorePtr(&t.p, nil)\n\t\t\t}\n\t\t\trtExtTLSGateUnpin(mp)\n\t\t}",
					"\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\trtExtTLSGateUnpin(mp)\n\t\t\tif t != nil {\n\t\t\t\trtAtomicStorePtr(&t.p, nil)\n\t\t\t}\n\t\t}")
				return model, f
			},
			wantMatch: "rtClearMP must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicStorePtr(&t.p, nil) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_PreemptArmMReleasesGateBeforeTLSLoad",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc)\n\t\t\t\t}\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t}",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc)\n\t\t\t\t}\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtPreemptArmM must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_PreemptClearMReleasesGateBeforeTLSLoad",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc)\n\t\t\t\t}\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t}",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc)\n\t\t\t\t}\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtPreemptClearM must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_PreemptClearSTWOmitsForeignTLSGate",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t}\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t}",
					"\t\t\tif t, pinned := rtExtTLSGateTryPin(mp); pinned {\n\t\t\t\trtExtTLSGateUnpin(mp)\n\t\t\t\tif t != nil {\n\t\t\t\t\trtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)\n\t\t\t\t}\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtPreemptClearSTW must pin mp.tls via rtExtTLSGateTryPin and call rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW) strictly before unconditional rtExtTLSGateUnpin",
		},
		{
			name: "Mutant_ExitsyscallSlowSkipsForeignSteppedG",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go",
					"haveStateGo:\n\tif rtNeedsPForGo(mp) {\n\t\trtEnsurePForGo(mp)",
					"haveStateGo:\n\tif mp.id >= 0 && rtMultiM != 0 {\n\t\trtEnsurePForGo(mp)")
				return model, f
			},
			wantMatch: "exitsyscallSlow must positively guard rtEnsurePForGo(mp) and rtReacquirePFromSyscall(mp) with rtNeedsPForGo(mp)",
		},
		{
			name: "Mutant_ExitsyscallSlowInvertedNeedsPForGo",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go",
					"haveStateGo:\n\tif rtNeedsPForGo(mp) {\n\t\trtEnsurePForGo(mp)",
					"haveStateGo:\n\tif !rtNeedsPForGo(mp) {\n\t\trtEnsurePForGo(mp)")
				return model, f
			},
			wantMatch: "exitsyscallSlow must positively guard rtEnsurePForGo(mp) and rtReacquirePFromSyscall(mp) with rtNeedsPForGo(mp)",
		},
		{
			name: "Mutant_NeedsPForGoInvertedRoleCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"return gp != nil && gp.role != gRoleForeignExt",
					"return gp != nil && gp.role == gRoleForeignExt")
				return model, f
			},
			wantMatch: "rtNeedsPForGo must return exact gp != nil && gp.role != gRoleForeignExt",
		},
		{
			name: "Mutant_PreemptPollDropsSingleMCoroStep",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\tif gp.isCoro {\n\t\tif rtMultiM == 0 && osSupportsThreads() {\n\t\t\trtEnableMultiMForce()\n\t\t}\n\t\tif rtMultiM != 0 {\n\t\t\tif rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\t\t\trtTimersPoll(osNanotime())\n\t\t\t}\n\t\t\tif rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {\n\t\t\t\tnetpollPoll(0)\n\t\t\t}\n\t\t\trtLockedMYield(mp)\n\t\t} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {\n\t\t\tif rtPollWaiterCount() > 0 || rtTimerCount() > 0 {\n\t\t\t\tmp.schedPollTicks |= 63\n\t\t\t}\n\t\t\tmp.preemptStepDepth++\n\t\t\trtScheduleStep(false)\n\t\t\tmp.preemptStepDepth--\n\t\t}\n\t\treturn\n\t}",
					"\tif gp.isCoro {\n\t\tif rtMultiM == 0 && osSupportsThreads() {\n\t\t\trtEnableMultiMForce()\n\t\t}\n\t\tif rtMultiM != 0 {\n\t\t\trtLockedMYield(mp)\n\t\t}\n\t\treturn\n\t}")
				return model, f
			},
			wantMatch: "preemptPoll must promote multi-M via rtEnableMultiMForce, route multi-M coro yield through rtLockedMYield, and keep single-M rtScheduleStep fallback inside its gp.isCoro branch",
		},
		{
			name: "Mutant_PreemptPollOmitsMultiMPromoteForCoro",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\tif gp.isCoro {\n\t\tif rtMultiM == 0 && osSupportsThreads() {\n\t\t\trtEnableMultiMForce()\n\t\t}\n\t\tif rtMultiM != 0 {\n\t\t\tif rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\t\t\trtTimersPoll(osNanotime())\n\t\t\t}\n\t\t\tif rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {\n\t\t\t\tnetpollPoll(0)\n\t\t\t}\n\t\t\trtLockedMYield(mp)\n\t\t} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {\n\t\t\tif rtPollWaiterCount() > 0 || rtTimerCount() > 0 {\n\t\t\t\tmp.schedPollTicks |= 63\n\t\t\t}\n\t\t\tmp.preemptStepDepth++\n\t\t\trtScheduleStep(false)\n\t\t\tmp.preemptStepDepth--\n\t\t}\n\t\treturn\n\t}",
					"\tif gp.isCoro {\n\t\tif rtMultiM != 0 {\n\t\t\trtLockedMYield(mp)\n\t\t} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {\n\t\t\tmp.preemptStepDepth++\n\t\t\trtScheduleStep(false)\n\t\t\tmp.preemptStepDepth--\n\t\t}\n\t\treturn\n\t}")
				return model, f
			},
			wantMatch: "preemptPoll must promote multi-M via rtEnableMultiMForce",
		},
		{
			name: "Mutant_PreemptPollBypassesFairYieldWithWaiterPingPong",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "preempt.go",
					"\t\tif rtMultiM != 0 {\n\t\t\tif rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\t\t\trtTimersPoll(osNanotime())\n\t\t\t}\n\t\t\tif rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {\n\t\t\t\tnetpollPoll(0)\n\t\t\t}\n\t\t\trtLockedMYield(mp)\n\t\t} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {\n\t\t\tif rtPollWaiterCount() > 0 || rtTimerCount() > 0 {\n\t\t\t\tmp.schedPollTicks |= 63\n\t\t\t}\n\t\t\tmp.preemptStepDepth++\n\t\t\trtScheduleStep(false)\n\t\t\tmp.preemptStepDepth--\n\t\t}\n\t\treturn\n\t}",
					"\t\tif rtMultiM != 0 {\n\t\t\tif rtTryYieldPForWaiter(mp) {\n\t\t\t\trtEnsurePForGo(mp)\n\t\t\t} else {\n\t\t\t\trtLockedMYield(mp)\n\t\t\t}\n\t\t} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {\n\t\t\tmp.preemptStepDepth++\n\t\t\trtScheduleStep(false)\n\t\t\tmp.preemptStepDepth--\n\t\t}\n\t\treturn\n\t}")
				return model, f
			},
			wantMatch: "preemptPoll must promote multi-M via rtEnableMultiMForce, route multi-M coro yield through rtLockedMYield",
		},
		{
			name: "Mutant_LockedMYieldEarlyDecrement",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtReacquirePFromSyscall(mp)\n\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}",
					"\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}\n\trtReacquirePFromSyscall(mp)")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, hold rtLockedMs until after rtReacquirePFromSyscall",
		},
		{
			name: "Mutant_LockedMYieldOmitsPreemptClear",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go", "\trtPreemptClearM(mp)\n", "")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, hold rtLockedMs until after rtReacquirePFromSyscall, and clear preemption via rtPreemptClearM",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsAlternation",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tturn := rtAtomicXadd32(&rtPReleaseTurn, 1)\n\t\tchooseWorker = (turn & 1) == 1",
					"\t\tchooseWorker = false")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must alternate rtPReleaseTurn",
		},
		{
			name: "Mutant_ReleasePOmitsFIFOWakeOnePWaiter",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go", "\t\t\trtWakeOnePWaiter()", "\t\t\tosFutexWake(&rtPIdleSeq, 1)")
				return model, f
			},
			wantMatch: "rtReleasePCommonMode must wake FIFO P-waiters via rtWakeOnePWaiter",
		},
		{
			name: "Mutant_WaitIdlePOmitsNonBargingCanClaim",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tif rtPWaitCanClaim(mp, &staleEpoch, &staleTicks) {",
					"\t\tif queued || rtAtomicLoadRelaxed32(&rtPWaitCount) == 0 {")
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\tif rtPWaitCanClaim(mp, nil, nil) {",
					"\t\t\tif true {")
				return model, f
			},
			wantMatch: "rtWaitForIdlePLoop must gate P claims via non-barging FIFO rtPWaitCanClaim",
		},
		{
			name: "Mutant_WakeOnePWaiterOmitsGrantM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM != 0 {\n\t\traw = rtPWaitGrantM\n\t} else {\n\t\tcnt := rtAtomicLoadRelaxed32(&rtPWaitCount)\n\t\tif cnt > 0 {\n\t\t\traw = rtPWaitRing[rtPWaitHead]\n\t\t\trtPWaitRing[rtPWaitHead] = 0\n\t\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\t\tcnt--\n\t\t\trtAtomicStoreRelaxed32(&rtPWaitCount, cnt)\n\t\t\trtPWaitGrantM = raw\n\t\t\trtPWaitGrantEpoch++\n\t\t\trtAtomicStoreRelaxed32(&rtPWaitGranted, 1)\n\t\t\tif cnt < rtPWaitRingSize && rtAtomicLoadRelaxed32(&rtPWaitOverflow) > 0 {\n\t\t\t\tadmitOverflow = true\n\t\t\t}\n\t\t}\n\t}",
					"\tcnt := rtAtomicLoadRelaxed32(&rtPWaitCount)\n\tif cnt > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtAtomicStoreRelaxed32(&rtPWaitCount, cnt-1)\n\t}")
				return model, f
			},
			wantMatch: "rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM",
		},
		{
			name: "Mutant_AttachPOmitsPreemptRunSeqBump",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtAtomicStoreRelaxed32(&mp.preemptRunSeq, rtAtomicLoadRelaxed32(&mp.preemptRunSeq)+1)\n",
					"")
				return model, f
			},
			wantMatch: "rtAttachP must bump mp.preemptRunSeq",
		},
		{
			name: "Mutant_PWaitPushRejectsFullBeforeMembershipScan",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tcnt := rtAtomicLoadRelaxed32(&rtPWaitCount)\n\tfor i := uint32(0); i < cnt; i++ {\n\t\tidx := (rtPWaitHead + i) % rtPWaitRingSize\n\t\tif rtPWaitRing[idx] == want {\n\t\t\tseq := rtAtomicLoad32(&mp.parkFutex)\n\t\t\trtPWaitLock.unlock()\n\t\t\treturn seq, true\n\t\t}\n\t}\n\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitLock.unlock()\n\t\treturn 0, false\n\t}",
					"\tcnt := rtAtomicLoadRelaxed32(&rtPWaitCount)\n\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitLock.unlock()\n\t\treturn 0, false\n\t}\n\tfor i := uint32(0); i < cnt; i++ {\n\t\tidx := (rtPWaitHead + i) % rtPWaitRingSize\n\t\tif rtPWaitRing[idx] == want {\n\t\t\tseq := rtAtomicLoad32(&mp.parkFutex)\n\t\t\trtPWaitLock.unlock()\n\t\t\treturn seq, true\n\t\t}\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitPush must scan existing membership before checking rtPWaitRingSize capacity",
		},
		{
			name: "Mutant_ReleasePFairYieldIgnoresTimerNetpoll",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif !hasWorkerWork && rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\thasWorkerWork = true\n\t}\n\tif !hasWorkerWork && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\tif next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= osNanotime() {\n\t\t\thasWorkerWork = true\n\t\t} else if rtAtomicLoadSeq32(&rtTimedParkers) == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\t\thasWorkerWork = true\n\t\t}\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must alternate rtPReleaseTurn between worker work (runq/netpoll/timers)",
		},
		{
			name: "Mutant_CoroLogicalRootUsesLoop",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"func rtCoroLogicalRootG(gp *g) *g {\n\tif gp == nil || !gp.isCoro {\n\t\treturn gp\n\t}\n\tif c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner; c != nil && c.logicalRoot != nil {\n\t\treturn c.logicalRoot\n\t}\n\treturn gp\n}",
					"func rtCoroLogicalRootG(gp *g) *g {\n\tfor steps := 0; steps < 64 && gp != nil && gp.isCoro; steps++ {\n\t\tc := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner\n\t\tif c == nil || c.caller == nil {\n\t\t\tbreak\n\t\t}\n\t\tgp = c.caller\n\t}\n\treturn gp\n}")
				return model, f
			},
			wantMatch: "rtCoroLogicalRootG must resolve c.logicalRoot in O(1) without a loop",
		},
		{
			name: "Mutant_CoroStepOmitsDynamicLogicalRoot",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go", "\tc.logicalRoot = rtCoroLogicalRootG(caller)\n", "")
				replaceOnce(t, f, "sched_pull.go", "\tc.logicalRoot = nil\n}\n", "}\n")
				return model, f
			},
			wantMatch: "rtCoroStepOnce must dynamically update and clear c.logicalRoot",
		},
		{
			name: "Mutant_CoroThreadLockStateGatesOnRootLockedCount",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"\tlockExt = mp.lockedThread\n\tif lockExt == 0 && cbDepth == 0 {",
					"\tlockExt = mp.lockedThread\n\tif rootG.lockedCount == 0 && cbDepth == 0 {")
				return model, f
			},
			wantMatch: "rtCoroThreadLockState must use mp.lockedThread directly",
		},
		{
			name: "Mutant_GoreadyModeEnqueuesCoroGDirectly",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched.go",
					"\t\t\t\tif gp.isCoro {\n\t\t\t\t\trtGoreadyCoro(gp, next)\n\t\t\t\t\treturn\n\t\t\t\t}",
					"")
				return model, f
			},
			wantMatch: "goreadyMode must redirect gp.isCoro wakeups via rtGoreadyCoro/rtGoreadyCoroSingleM",
		},
		{
			name: "Mutant_GoreadyModeDropsCoroDirectParkOnParkNone",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched.go",
					"\t\t// Cold path (st == gParkNone): gp (including a coro producer inside a\n\t\t// Go->C->Go callback) may be direct-parked on its OS thread.\n\t\trtWakeDirectParkedG(gp)",
					"\t\tif gp.isCoro {\n\t\t\treturn\n\t\t}\n\t\trtWakeDirectParkedG(gp)")
				return model, f
			},
			wantMatch: "goreadyMode must not suppress rtWakeDirectParkedG on st==gParkNone for gp.isCoro",
		},
		{
			name: "Mutant_CoroDriveCommitsGPBeforePrepareCaller",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"\t\t\t\trtAtomicStoreSeq32(&c.waitDone, 0)\n\t\t\t\trtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitStackless)\n\t\t\t\tgoparkOnG(caller, gp.waitReason)\n\t\t\t\tvar committed bool\n\t\t\t\tif rtMultiM == 0 {\n\t\t\t\t\tif gp.parkState == gParkParking {\n\t\t\t\t\t\tgp.parkState = gParkWaiting\n\t\t\t\t\t\tcommitted = true\n\t\t\t\t\t}\n\t\t\t\t} else {\n\t\t\t\t\tcommitted = rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting)\n\t\t\t\t}",
					"\t\t\t\tvar committed bool\n\t\t\t\tif rtMultiM == 0 {\n\t\t\t\t\tif gp.parkState == gParkParking {\n\t\t\t\t\t\tgp.parkState = gParkWaiting\n\t\t\t\t\t\tcommitted = true\n\t\t\t\t\t}\n\t\t\t\t} else {\n\t\t\t\t\tcommitted = rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting)\n\t\t\t\t}\n\t\t\t\trtAtomicStoreSeq32(&c.waitDone, 0)\n\t\t\t\trtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitStackless)\n\t\t\t\tgoparkOnG(caller, gp.waitReason)")
				return model, f
			},
			wantMatch: "rtCoroDrive must check c.switched, ehInUnwind(), set coroWaitActive, wait via rtMainWaitFlag(&c.waitDone), and call goparkOnG(caller) strictly before committing gp.parkState",
		},
		{
			name: "Mutant_CoroStepOmitsEHIsolation",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go", "prevEHPanic, prevEHSlot := ehSaveAndClear()", "var prevEHPanic, prevEHSlot unsafe.Pointer")
				return model, f
			},
			wantMatch: "rtCoroStepOnce must isolate EH via ehSaveAndClear/ehRestore, check lock state, and use rtCoroRunInitial/rtCoroRunResume",
		},
		{
			name: "Mutant_CoroStepKillsGoexitPendingWithLiveSusp",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"if gp.hasFlag(gFlagGoexitForceKill) || susp == nil {",
					"if gp.hasFlag(gFlagGoexitPending|gFlagGoexitForceKill) || susp == nil {")
				return model, f
			},
			wantMatch: "rtCoroStepOnce must not kill c.gp on gFlagGoexitPending while live suspFrame exists",
		},
		{
			name: "Mutant_CoroDriveUsesScheduleStepWithoutDone",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"rtMainWaitFlag(&c.waitDone)",
					"rtScheduleStep(true)")
				return model, f
			},
			wantMatch: "rtCoroDrive must check c.switched, ehInUnwind(), set coroWaitActive, wait via rtMainWaitFlag(&c.waitDone)",
		},
		{
			name: "Mutant_WakeDirectOmitsExtAndLockedResult",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched.go",
					"\twokeLocked := rtLockedWorkerWake(gp, wakeSeq)\n\tif wokeLocked || gp.usesDirectPark() || gp.role != gRoleNormal ||\n\t\trtAtomicLoadSeq32(&rtLockedMs) > 0 || rtAtomicLoadSeq64(&rtExtWaiters) != 0 {",
					"\trtLockedWorkerWake(gp, wakeSeq)\n\tif gp.usesDirectPark() || gp.role != gRoleNormal || rtAtomicLoadSeq32(&rtLockedMs) > 0 {")
				return model, f
			},
			wantMatch: "rtWakeDirectParkedG must capture rtLockedWorkerWake result and check rtExtWaiters",
		},
		{
			name: "Mutant_CoroExitClobbersDonatedLockedThread",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"\t\trtCoroCheckLock(c, mp, doneGP)\n\t\tdoneGP.lockedCount = 0",
					"\t\trtCoroCheckLock(c, mp, doneGP)\n\t\tmp.lockedThread -= int32(doneGP.lockedCount)\n\t\tdoneGP.lockedCount = 0")
				return model, f
			},
			wantMatch: "rtCoroStepOnce must not subtract doneGP.lockedCount from caller's donated mp.lockedThread",
		},
		{
			name: "Mutant_CoroThreadLockStateOmitsPerGCBDepth",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pull.go",
					"cbDepth := rtCoroCallbackDepth(mp, rootG)",
					"var cbDepth uintptr")
				return model, f
			},
			wantMatch: "rtCoroThreadLockState must use mp.lockedThread directly with per-logical-G callback depth",
		},
		{
			name: "Mutant_LockOSThreadMigratesCoroG",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_coro.go",
					"if mp.isMain && gp.role == gRoleNormal && !gp.isCoro && rtMultiM != 0 && rtCanSuspend() {",
					"if mp.isMain && gp.role == gRoleNormal && rtMultiM != 0 && rtCanSuspend() {")
				return model, f
			},
			wantMatch: "LockOSThread must guard gFlagNeedWorkerM migration with !gp.isCoro",
		},
	}

	// Verify CRLF checkouts (e.g. Windows core.autocrlf) normalize cleanly so
	// every mutant mutates the source and gets rejected identically.
	crlfModel := normalizeLF(strings.ReplaceAll(modelSrc, "\n", "\r\n"))
	crlfFiles := make(map[string]string, len(rtFiles))
	for k, v := range rtFiles {
		crlfFiles[k] = normalizeLF(strings.ReplaceAll(v, "\n", "\r\n"))
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			m, f := tc.mutate(t, crlfModel, crlfFiles)
			if m == crlfModel && maps.Equal(f, crlfFiles) {
				t.Fatalf("mutant %s was a no-op", tc.name)
			}
			errs := auditSchedCoreZeroBrainSplit(m, f)
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					t.Logf("mutant %s rejected cleanly: %s", tc.name, e)
					return
				}
			}
			t.Fatalf("mutant %s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}
