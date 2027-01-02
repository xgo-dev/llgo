package rtcontract_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/rtcontract"
)

func TestFormalIRLowerBoundContractAndNegativeSelfTests(t *testing.T) {
	t.Parallel()

	const sampleIR = `
define i64 @"main.TightLoopPreempt"(i64 %n, ptr swiftself %tls) {
entry:
  %fl = load atomic i32, ptr @"runtime.rtPreemptFlag" monotonic, align 4
  %cmp = icmp ne i32 %fl, 0
  br i1 %cmp, label %cold, label %body
cold:
  call preserve_mostcc void @"__llgo.pm.preemptPoll"(ptr swiftself %tls) cold nounwind
  br label %body
body:
  ret i64 %n
}

define void @"main.AtomicFenceSync"(ptr %p) {
entry:
  fence seq_cst
  %v = load atomic i64, ptr %p acquire, align 8
  store atomic i64 %v, ptr %p release, align 8
  ret void
}

define i32 @"main.BlockingCCallCB"(i32 %x, ptr swiftself %tls) {
entry:
  %tok = load atomic i32, ptr @__llgo_cfence_safe_token seq_cst, align 4
  %r = invoke i32 @"main.BlockingCCallCB.c_fn$cfence"(i32 %x, ptr swiftself %tls)
          to label %ok unwind label %lp
ok:
  ret i32 %r
lp:
  ret i32 0
}

define void @"main.HeapPtrStoreWB"(ptr %dst, ptr %val, ptr swiftself %tls) {
entry:
  call preserve_mostcc void @"__llgo.pm.gcWriteBarrier"(ptr %dst, ptr %val, ptr swiftself %tls) cold nounwind
  store ptr %val, ptr %dst, align 8
  ret void
}

define void @"main.HeapScalarNoWB"(ptr %dst, i64 %val) {
entry:
  store i64 %val, ptr %dst, align 8
  ret void
}

define void @"runtime.chansendParkSlow"(ptr %ch, ptr %val, ptr swiftself %tls) {
entry:
  call void @"runtime.rtPublishLeafFrame"(ptr swiftself %tls)
  ret void
}
`

	specs := []rtcontract.IRLowerBoundSpec{
		{
			ID:      "preempt_poll_survives",
			FuncSym: "main.TightLoopPreempt",
			Kind:    rtcontract.LowerBoundPreemptPoll,
		},
		{
			ID:         "atomic_fence_survives",
			FuncSym:    "main.AtomicFenceSync",
			Kind:       rtcontract.LowerBoundAtomicOrdering,
			RequireAll: []string{"fence seq_cst"},
		},
		{
			ID:         "cfence_survives",
			FuncSym:    "main.BlockingCCallCB",
			Kind:       rtcontract.LowerBoundCFence,
			RequireAll: []string{"$cfence", "__llgo_cfence_safe_token"},
		},
		{
			ID:      "gc_wb_survives",
			FuncSym: "main.HeapPtrStoreWB",
			Kind:    rtcontract.LowerBoundWriteBarrier,
		},
		{
			ID:             "scalar_store_no_wb_upper_bound",
			FuncSym:        "main.HeapScalarNoWB",
			Kind:           rtcontract.LowerBoundCustom,
			ForbidPatterns: []string{"gcWriteBarrier"},
		},
		{
			ID:      "park_transition_survives",
			FuncSym: "runtime.chansendParkSlow",
			Kind:    rtcontract.LowerBoundParkTransition,
		},
	}

	if viols := rtcontract.AuditLLVMIRLowerBounds(sampleIR, specs); len(viols) != 0 {
		t.Fatalf("clean IR unexpectedly failed lower-bound audit: %v", viols)
	}

	// Negative self-tests: stripping each barrier must make the auditor fail closed.
	negCases := []struct {
		name    string
		funcSym string
		kind    rtcontract.LowerBoundKind
		spec    rtcontract.IRLowerBoundSpec
	}{
		{"StripPreemptPoll", "main.TightLoopPreempt", rtcontract.LowerBoundPreemptPoll, specs[0]},
		{"StripAtomicFenceAndDowngradeOrdering", "main.AtomicFenceSync", rtcontract.LowerBoundAtomicOrdering, specs[1]},
		{"StripCFence", "main.BlockingCCallCB", rtcontract.LowerBoundCFence, specs[2]},
		{"StripWriteBarrier", "main.HeapPtrStoreWB", rtcontract.LowerBoundWriteBarrier, specs[3]},
		{"StripParkTransition", "runtime.chansendParkSlow", rtcontract.LowerBoundParkTransition, specs[5]},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mutated := rtcontract.StripIRBarrierForTest(sampleIR, tc.funcSym, tc.kind)
			viols := rtcontract.AuditLLVMIRLowerBounds(mutated, []rtcontract.IRLowerBoundSpec{tc.spec})
			if len(viols) == 0 {
				t.Fatalf("auditor failed to detect stripped %s barrier in %s", tc.kind, tc.funcSym)
			}
			if viols[0].Kind != tc.kind {
				t.Fatalf("violation kind = %s, want %s (%v)", viols[0].Kind, tc.kind, viols)
			}
		})
	}

	t.Run("UpperBoundForbidViolationCaught", func(t *testing.T) {
		t.Parallel()
		leaked := strings.Replace(sampleIR,
			"store i64 %val, ptr %dst, align 8",
			"call void @\"runtime.gcWriteBarrier\"(ptr %dst, ptr null)\n  store i64 %val, ptr %dst, align 8",
			1)
		viols := rtcontract.AuditLLVMIRLowerBounds(leaked, []rtcontract.IRLowerBoundSpec{specs[4]})
		if len(viols) == 0 || !strings.Contains(viols[0].Error(), "forbidden upper-bound pattern") {
			t.Fatalf("expected upper-bound leak violation, got: %v", viols)
		}
	})

	t.Run("MissingFuncFailsClosed", func(t *testing.T) {
		t.Parallel()
		viols := rtcontract.AuditLLVMIRLowerBounds(sampleIR, []rtcontract.IRLowerBoundSpec{
			{ID: "missing", FuncSym: "main.DoesNotExist", Kind: rtcontract.LowerBoundWriteBarrier},
		})
		if len(viols) == 0 || !strings.Contains(viols[0].Error(), "missing from post-O2") {
			t.Fatalf("expected missing function fail-closed violation, got: %v", viols)
		}
	})
}

func TestParkTransitionMatcherMatchesDefaultSpecs(t *testing.T) {
	t.Parallel()

	checkedSpecs := 0
	for _, sp := range rtcontract.DefaultRuntimeLowerBoundSpecs() {
		if sp.Kind != rtcontract.LowerBoundParkTransition {
			continue
		}
		checkedSpecs++
		if len(sp.RequireAny) == 0 {
			t.Fatalf("spec %s (%s) has empty RequireAny", sp.ID, sp.FuncSym)
		}
		for _, marker := range sp.RequireAny {
			ir := "\ndefine void @\"" + sp.FuncSym + "\"(ptr %arg) {\nentry:\n  call void @\"runtime." + marker + "\"(ptr %arg)\n  ret void\n}\n"
			if viols := rtcontract.AuditLLVMIRLowerBounds(ir, []rtcontract.IRLowerBoundSpec{sp}); len(viols) != 0 {
				t.Errorf("spec %s accepted marker %q in RequireAny, but failed audit: %v", sp.ID, marker, viols)
			}
			stripped := rtcontract.StripIRBarrierForTest(ir, sp.FuncSym, rtcontract.LowerBoundParkTransition)
			if viols := rtcontract.AuditLLVMIRLowerBounds(stripped, []rtcontract.IRLowerBoundSpec{sp}); len(viols) == 0 {
				t.Errorf("spec %s marker %q was not stripped by LowerBoundParkTransition", sp.ID, marker)
			}
		}
	}
	if checkedSpecs == 0 {
		t.Fatal("expected at least one LowerBoundParkTransition spec in DefaultRuntimeLowerBoundSpecs")
	}

	customSpec := rtcontract.IRLowerBoundSpec{
		ID:      "custom_park_transition",
		FuncSym: "runtime.testParkCaller",
		Kind:    rtcontract.LowerBoundParkTransition,
	}
	for _, wantMatch := range []string{
		"rtParkCurrent",
		"rtParkCurrentPoll",
		"rtParkCurrentForever",
		"rtParkCurrentYield",
		"rtParkWaitFlagDirect",
		"rtParkPollDirect",
		"rtParkYieldDirect",
		"rtMainWaitFlag",
	} {
		ir := "\ndefine void @\"runtime.testParkCaller\"(ptr %arg) {\nentry:\n  call void @\"runtime." + wantMatch + "\"(ptr %arg)\n  ret void\n}\n"
		if viols := rtcontract.AuditLLVMIRLowerBounds(ir, []rtcontract.IRLowerBoundSpec{customSpec}); len(viols) != 0 {
			t.Errorf("expected %q to satisfy LowerBoundParkTransition, got: %v", wantMatch, viols)
		}
	}
	for _, wantReject := range []string{
		"chanMainWaitSend",
		"chanMainWaitRecv",
		"rtParkPrepare",
		"rtParkPreparePoll",
	} {
		ir := "\ndefine void @\"runtime.testParkCaller\"(ptr %arg) {\nentry:\n  call void @\"runtime." + wantReject + "\"(ptr %arg)\n  ret void\n}\n"
		if viols := rtcontract.AuditLLVMIRLowerBounds(ir, []rtcontract.IRLowerBoundSpec{customSpec}); len(viols) == 0 {
			t.Errorf("expected removed/non-park symbol %q to be rejected by LowerBoundParkTransition", wantReject)
		}
	}
}
