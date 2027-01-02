package rtcontract_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/target"
)

func TestHasHardwareIntrinsicTargetAware(t *testing.T) {
	amd64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve amd64: %v", err)
	}
	arm64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("resolve arm64: %v", err)
	}
	wasm, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("resolve wasip1/wasm: %v", err)
	}
	linux386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("resolve linux/386: %v", err)
	}
	linuxArm64, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("resolve linux/arm64: %v", err)
	}
	cortexM0, err := target.Resolve("", "", "cortex-m0")
	if err != nil {
		t.Fatalf("resolve cortex-m0: %v", err)
	}

	// Portable intrinsics are available across all targets.
	for _, sym := range []string{
		"math.Sqrt", "math.Abs",
		"math/bits.TrailingZeros64", "math/bits.RotateLeft32",
		"math/bits.Mul", "math/bits.Mul64", "math/bits.Mul32",
		"runtime.memclrNoHeapPointers", "runtime.memmove",
	} {
		for _, spec := range []*target.Spec{amd64, arm64, wasm, cortexM0, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be a hardware intrinsic on %v", sym, spec)
			}
		}
	}

	// Baseline FP rounding is lowered directly on arm64 & wasm, NOT baseline amd64.
	for _, sym := range []string{"math.Floor", "math.Ceil", "math.Trunc"} {
		if rtcontract.HasHardwareIntrinsic(sym, amd64) {
			t.Errorf("expected %q to be false on baseline amd64 so inlining remains allowed", sym)
		}
		if !rtcontract.HasHardwareIntrinsic(sym, arm64) {
			t.Errorf("expected %q to be true on arm64", sym)
		}
		if !rtcontract.HasHardwareIntrinsic(sym, wasm) {
			t.Errorf("expected %q to be true on wasm", sym)
		}
	}

	// ARM64-only baseline intrinsics must not block inlining on amd64 or wasm.
	for _, sym := range []string{"math.Round", "math.RoundToEven", "math.FMA"} {
		if rtcontract.HasHardwareIntrinsic(sym, amd64) {
			t.Errorf("expected %q to be false on baseline amd64", sym)
		}
		if rtcontract.HasHardwareIntrinsic(sym, wasm) {
			t.Errorf("expected %q to be false on wasm", sym)
		}
		if !rtcontract.HasHardwareIntrinsic(sym, arm64) {
			t.Errorf("expected %q to be true on arm64", sym)
		}
	}

	// math/bits Div/Rem intrinsics:
	// - Div32/Rem32 are portable (64-bit widened udiv/urem).
	// - Div64/Rem64 are amd64-only (hardware divq; never slow __udivti3 on arm64/wasm).
	// - Div/Rem follow word size: amd64 (64-bit) or any 32-bit target, not arm64/wasm.
	// - All 6 retain MayPanic semantics (IntrinsicMayPanic == true, IsNoPanicDecl == false).
	for _, sym := range []string{"math/bits.Div32", "math/bits.Rem32"} {
		for _, spec := range []*target.Spec{amd64, arm64, linuxArm64, linux386, wasm, cortexM0, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be true on %v", sym, spec)
			}
		}
	}
	for _, sym := range []string{"math/bits.Div64", "math/bits.Rem64"} {
		for _, spec := range []*target.Spec{amd64, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be true on %v", sym, spec)
			}
		}
		for _, spec := range []*target.Spec{arm64, linuxArm64, linux386, wasm, cortexM0} {
			if rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be false on %v", sym, spec)
			}
		}
	}
	for _, sym := range []string{"math/bits.Div", "math/bits.Rem"} {
		for _, spec := range []*target.Spec{amd64, linux386, cortexM0, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be true on %v", sym, spec)
			}
		}
		for _, spec := range []*target.Spec{arm64, linuxArm64, wasm} {
			if rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be false on %v", sym, spec)
			}
		}
	}
	for _, sym := range []string{
		"math/bits.Div", "math/bits.Div64", "math/bits.Div32",
		"math/bits.Rem", "math/bits.Rem64", "math/bits.Rem32",
	} {
		if !rtcontract.IntrinsicMayPanic(sym) {
			t.Errorf("expected IntrinsicMayPanic(%q) == true", sym)
		}
		if rtcontract.IsNoPanicDecl(sym, 8) || rtcontract.IsNoPanicDecl(sym, 4) {
			t.Errorf("expected IsNoPanicDecl(%q) == false on 64-bit and 32-bit", sym)
		}
	}
	if rtcontract.IntrinsicMayPanic("math/bits.Mul64") {
		t.Error("expected IntrinsicMayPanic(math/bits.Mul64) == false")
	}
	if !rtcontract.HasAttr("runtime.panicoverflow", rtcontract.AttrDirectPanic|rtcontract.AttrNoReturn|rtcontract.AttrCold|rtcontract.AttrNoHeapArgTrap|rtcontract.AttrPrePopTrap) {
		t.Error("runtime.panicoverflow missing expected panic trap attributes")
	}

	// Runtime hardware atomic & pause intrinsics: native only, not Wasm or bare-metal.
	for _, sym := range []string{
		"runtime.rtAtomicLoad32", "runtime.rtAtomicLoadSeq32", "runtime.rtAtomicCas32",
		"runtime.rtAtomicLoadSeq64", "runtime.rtAtomicStoreSeq64",
		"runtime.rtAtomicLoadRelaxed64", "runtime.rtAtomicStoreRelaxed64",
		"runtime.rtAtomicXadd64", "runtime.rtAtomicLoadPtr", "runtime.rtAtomicStoreRelaxedPtr", "runtime.rtAtomicCasPtr",
		"runtime.rtAtomicFence", "runtime.rtProcPause", "runtime.rtFrameAddress",
	} {
		if !rtcontract.HasHardwareIntrinsic(sym, amd64) ||
			!rtcontract.HasHardwareIntrinsic(sym, arm64) ||
			!rtcontract.HasHardwareIntrinsic(sym, nil) {
			t.Errorf("expected %q to be true on native/nil specs", sym)
		}
		if rtcontract.HasHardwareIntrinsic(sym, wasm) || rtcontract.HasHardwareIntrinsic(sym, cortexM0) {
			t.Errorf("expected %q to be false on wasm/bare-metal", sym)
		}
	}

	// Stdlib 32-bit and uintptr hardware atomics: native (32-bit & 64-bit), not wasm/bare-metal.
	for _, sym := range []string{
		"sync/atomic.LoadInt32", "sync/atomic.StoreUint32", "sync/atomic.AddInt32",
		"sync/atomic.SwapUint32", "sync/atomic.CompareAndSwapInt32",
		"sync/atomic.LoadUintptr", "sync/atomic.CompareAndSwapUintptr",
		"internal/runtime/atomic.Load", "internal/runtime/atomic.Cas",
		"internal/runtime/atomic.LoadAcq", "internal/runtime/atomic.StoreRel",
		"internal/runtime/atomic.LoadAcquintptr", "internal/runtime/atomic.Casuintptr",
	} {
		for _, spec := range []*target.Spec{amd64, arm64, linux386, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be true on %v", sym, spec)
			}
		}
		if rtcontract.HasHardwareIntrinsic(sym, wasm) || rtcontract.HasHardwareIntrinsic(sym, cortexM0) {
			t.Errorf("expected %q to be false on wasm/bare-metal", sym)
		}
		if !rtcontract.IsNoPanicDecl(sym, 8) || !rtcontract.IsNoPanicDecl(sym, 4) {
			t.Errorf("expected %q IsNoPanicDecl true on both 64-bit and 32-bit", sym)
		}
	}

	// Stdlib 64-bit hardware atomics: 64-bit native only; 32-bit keeps alignment panic checks.
	for _, sym := range []string{
		"sync/atomic.LoadInt64", "sync/atomic.StoreUint64", "sync/atomic.AddInt64",
		"sync/atomic.SwapUint64", "sync/atomic.CompareAndSwapInt64",
		"internal/runtime/atomic.Load64", "internal/runtime/atomic.Cas64",
		"internal/runtime/atomic.LoadAcq64", "internal/runtime/atomic.StoreRel64",
	} {
		for _, spec := range []*target.Spec{amd64, arm64, nil} {
			if !rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be true on 64-bit %v", sym, spec)
			}
		}
		for _, spec := range []*target.Spec{linux386, wasm, cortexM0} {
			if rtcontract.HasHardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be false on %v", sym, spec)
			}
		}
		if !rtcontract.IsNoPanicDecl(sym, 8) {
			t.Errorf("expected %q IsNoPanicDecl true on 64-bit", sym)
		}
		if rtcontract.IsNoPanicDecl(sym, 4) {
			t.Errorf("expected %q IsNoPanicDecl false on 32-bit (must keep panicUnaligned)", sym)
		}
	}

	// Zero-libc linuxCloneThread: linux/amd64 and linux/arm64 only.
	if !rtcontract.HasHardwareIntrinsic("runtime.linuxCloneThread", amd64) {
		t.Errorf("expected linuxCloneThread true on linux/amd64")
	}
	if !rtcontract.HasHardwareIntrinsic("runtime.linuxCloneThread", linuxArm64) {
		t.Errorf("expected linuxCloneThread true on linux/arm64")
	}
	for _, spec := range []*target.Spec{arm64, linux386, wasm, nil} {
		if rtcontract.HasHardwareIntrinsic("runtime.linuxCloneThread", spec) {
			t.Errorf("expected linuxCloneThread false on %v", spec)
		}
	}

	// Zero-libc linuxSigreturnPtr: linux/amd64 only.
	if !rtcontract.HasHardwareIntrinsic("runtime.linuxSigreturnPtr", amd64) {
		t.Errorf("expected linuxSigreturnPtr true on linux/amd64")
	}
	for _, spec := range []*target.Spec{linuxArm64, arm64, linux386, wasm, nil} {
		if rtcontract.HasHardwareIntrinsic("runtime.linuxSigreturnPtr", spec) {
			t.Errorf("expected linuxSigreturnPtr false on %v", spec)
		}
	}

	if !rtcontract.IsLoweredBuiltin("internal/abi.NoEscape", amd64) ||
		!rtcontract.IsLoweredBuiltin("math.Sqrt", arm64) ||
		!rtcontract.IsLoweredBuiltin("sync/atomic.AddInt32", amd64) ||
		rtcontract.IsLoweredBuiltin("example.com/pkg.Foo", arm64) {
		t.Error("unexpected IsLoweredBuiltin result")
	}
	for _, sym := range []string{
		"runtime.gcCollect", "runtime.gcCollectImpl",
		"runtime.rtCallRawFn0", "runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0", "runtime.rtCallResume",
		"runtime.rtCoroRunInitial", "runtime.rtCoroRunResume",
		"runtime.rtCallCoroFn", "runtime.rtCallTimerFunc", "runtime.rtTimersPoll",
		"runtime.rtTypeHash", "runtime.ifaceHashValue",
		"runtime.fsKeyEqual", "runtime.godebugNotify", "runtime.rtReadGodebugMetric",
		"runtime.winSyscallCallN", "runtime.winRawVoidCall2",
	} {
		if !rtcontract.IsNonSuspendingRuntimeIndirect("runtime", sym) {
			t.Errorf("expected %q to be non-suspending runtime indirect", sym)
		}
	}
}

func TestSymAttrInvariants(t *testing.T) {
	// AttrNoPanic and AttrDirectPanic must be strictly disjoint.
	for _, sym := range rtcontract.NoPanicRuntimeSyms() {
		a := rtcontract.Lookup(sym)
		if !a.Has(rtcontract.AttrNoPanic) {
			t.Errorf("NoPanicRuntimeSyms entry %q missing AttrNoPanic", sym)
		}
		if a.Has(rtcontract.AttrDirectPanic) {
			t.Errorf("symbol %q marked both AttrNoPanic and AttrDirectPanic", sym)
		}
	}
	for _, sym := range rtcontract.HardwareIntrinsicSyms() {
		if !rtcontract.HasAttr(sym, rtcontract.AttrLowerIntrinsic) {
			t.Errorf("HardwareIntrinsicSyms entry %q missing AttrLowerIntrinsic", sym)
		}
	}
}

func TestClosedWorldRuntimeRegistryInvariants(t *testing.T) {
	all := rtcontract.AllRuntimeContracts()
	if got := rtcontract.RuntimeContractCount(); got < 200 || got > 400 || got != len(all) {
		t.Fatalf("unexpected slimmed runtime contract count: got %d (all=%d)", got, len(all))
	}

	var (
		leafInitiators  int
		nosplitWrappers int
		rawCallbacks    int
		coroutines      int
		expectsSuspend  int
		nonSuspIndir    int
		allocRoots      int
		localSafepoints int
		pureLeafCount   int
		noAllocAnchor   int
		exemptCount     int
		noEscapeCount   int
		yesWBRecCount   int
		wbHelperCount   int
		externDeclCount int
	)
	for _, c := range all {
		if c.Sym == "" {
			t.Fatal("empty symbol in runtime contract registry")
		}
		// Verify lookup round-trips identically.
		got, ok := rtcontract.LookupRuntimeContract(c.Sym)
		if !ok || got != c {
			t.Fatalf("LookupRuntimeContract(%q) mismatch: ok=%v got=%+v want=%+v", c.Sym, ok, got, c)
		}
		switch c.Suspend {
		case rtcontract.SuspendLeafInitiator:
			leafInitiators++
			if !rtcontract.HasAttr(c.Sym, rtcontract.AttrLeafSuspendInitiator) {
				t.Errorf("%q is SuspendLeafInitiator but missing AttrLeafSuspendInitiator", c.Sym)
			}
			if !rtcontract.IsRuntimeLeafSuspendInitiator(c.Sym) || !rtcontract.AllowsRuntimeNoSplitSuspend(c.Sym) {
				t.Errorf("%q leaf initiator query helpers disagree", c.Sym)
			}
		case rtcontract.SuspendNoSplitWrapper:
			nosplitWrappers++
			if !rtcontract.AllowsRuntimeNoSplitSuspend(c.Sym) {
				t.Errorf("%q is SuspendNoSplitWrapper but AllowsRuntimeNoSplitSuspend is false", c.Sym)
			}
		case rtcontract.SuspendRawCallback:
			rawCallbacks++
			if !rtcontract.AllowsRuntimeNoSplitSuspend(c.Sym) {
				t.Errorf("%q is SuspendRawCallback but AllowsRuntimeNoSplitSuspend is false", c.Sym)
			}
		case rtcontract.SuspendCoroutine:
			coroutines++
			if rtcontract.AllowsRuntimeNoSplitSuspend(c.Sym) {
				t.Errorf("%q is SuspendCoroutine but AllowsRuntimeNoSplitSuspend is true", c.Sym)
			}
		case rtcontract.SuspendNonSuspendingIndirect:
			nonSuspIndir++
			if !c.IsNoSuspend() {
				t.Errorf("%q is SuspendNonSuspendingIndirect but IsNoSuspend() is false", c.Sym)
			}
			if !rtcontract.IsNonSuspendingRuntimeIndirect("runtime", c.Sym) {
				t.Errorf("%q is SuspendNonSuspendingIndirect but IsNonSuspendingRuntimeIndirect is false", c.Sym)
			}
		}
		if c.ExpectsSuspendWhenSchedActive() {
			expectsSuspend++
		}
		if c.Alloc == rtcontract.AllocRoot {
			allocRoots++
			if !c.ExpectsSafepointWhenGCActive() {
				t.Errorf("%q is AllocRoot but ExpectsSafepointWhenGCActive is false", c.Sym)
			}
		}
		if c.Safepoint == rtcontract.SafepointLocal {
			localSafepoints++
			if !c.ExpectsSafepointWhenGCActive() {
				t.Errorf("%q is SafepointLocal but ExpectsSafepointWhenGCActive is false", c.Sym)
			}
		}
		if c.PureLeaf {
			pureLeafCount++
			if !c.IsNoSuspend() || c.Alloc != rtcontract.AllocNone || c.Safepoint != rtcontract.SafepointNone {
				t.Errorf("%q is PureLeaf but violates no-suspend/no-alloc/no-safepoint: %+v", c.Sym, c)
			}
		}
		if c.Alloc == rtcontract.AllocNone && c.Safepoint == rtcontract.SafepointNone && c.Panic == rtcontract.PanicNone {
			noAllocAnchor++
		}
		if c.NonBlockingExempt {
			exemptCount++
			if !rtcontract.IsRuntimeNonBlockingExempt(c.Sym) {
				t.Errorf("%q has NonBlockingExempt but IsRuntimeNonBlockingExempt is false", c.Sym)
			}
		}
		if c.NoEscape {
			noEscapeCount++
		}
		if c.YesWBRecBoundary {
			yesWBRecCount++
			if !rtcontract.IsYesWriteBarrierRecBoundary(c.Sym) {
				t.Errorf("%q has YesWBRecBoundary but IsYesWriteBarrierRecBoundary is false", c.Sym)
			}
		}
		if c.WBHelper {
			wbHelperCount++
			if !rtcontract.IsWriteBarrierHelper(c.Sym) {
				t.Errorf("%q has WBHelper but IsWriteBarrierHelper is false", c.Sym)
			}
		}
		if c.ExternDecl {
			externDeclCount++
			if !rtcontract.IsKnownRuntimeDecl(c.Sym) {
				t.Errorf("%q has ExternDecl but IsKnownRuntimeDecl is false", c.Sym)
			}
		}
		// Ensure all enum String() methods return non-empty names.
		for _, s := range []string{
			c.Suspend.String(), c.Alloc.String(), c.Safepoint.String(), c.Panic.String(),
		} {
			if s == "" {
				t.Errorf("%q produced empty enum String()", c.Sym)
			}
		}
	}
	if leafInitiators != 31 {
		t.Errorf("expected 31 leaf suspend initiators, got %d", leafInitiators)
	}
	if nosplitWrappers != 25 {
		t.Errorf("expected 25 nosplit suspend wrappers, got %d", nosplitWrappers)
	}
	if rawCallbacks != 9 {
		t.Errorf("expected 9 raw callback suspend trampolines, got %d", rawCallbacks)
	}
	if coroutines != 12 {
		t.Errorf("expected 12 coroutine suspend functions, got %d", coroutines)
	}
	if expectsSuspend != 68 {
		t.Errorf("expected 68 ExpectsSuspendWhenSchedActive contracts, got %d", expectsSuspend)
	}
	if nonSuspIndir != 83 {
		t.Errorf("expected 83 SuspendNonSuspendingIndirect contracts, got %d", nonSuspIndir)
	}
	if allocRoots != 12 {
		t.Errorf("expected 12 AllocRoot contracts, got %d", allocRoots)
	}
	if localSafepoints != 28 {
		t.Errorf("expected 28 SafepointLocal contracts, got %d", localSafepoints)
	}
	if pureLeafCount != 5 {
		t.Errorf("expected 5 pinned Color-0 PureLeaf contracts, got %d", pureLeafCount)
	}
	if noAllocAnchor != 13 {
		t.Errorf("expected 13 pinned Color-0 NoAlloc/NoSafepoint/NoPanic anchors, got %d", noAllocAnchor)
	}
	if exemptCount != 13 {
		t.Errorf("expected exactly 13 audited nonblocking runtime exemptions, got %d", exemptCount)
	}
	if noEscapeCount != 60 {
		t.Errorf("expected 60 NoEscape external declarations, got %d", noEscapeCount)
	}
	if yesWBRecCount != 34 {
		t.Errorf("expected 34 YesWBRecBoundary contracts, got %d", yesWBRecCount)
	}
	if wbHelperCount != 5 {
		t.Errorf("expected 5 WBHelper contracts, got %d", wbHelperCount)
	}
	if externDeclCount < 110 {
		t.Errorf("expected >= 110 ExternDecl contracts, got %d", externDeclCount)
	}

	// Verify IsKnownRuntimeDecl covers both ExternDecl and symTable-owned decls
	// (such as map_swiss.go linkname pulls) while rejecting unlisted decls.
	for _, sym := range []string{
		"mmap", "fstat", "fstat$INODE64", "_Unwind_ForcedUnwind", "_Unwind_Backtrace",
		"runtime.rtArm64FaultTrampoline", "runtime.rtArm64FaultTrampolineRetOff",
		"llvm.wasm.memory.grow.i32", "llvm.wasm.memory.grow.i64",
		"wasi_snapshot_preview1.fd_write", "internal/abi.NoEscape",
		"internal/cpu.doinit", "internal/cpu.processOptions",
		"runtime.mapaccess1", "runtime.mapassign_faststr", "runtime.mapdelete_fast64",
	} {
		if !rtcontract.IsKnownRuntimeDecl(sym) {
			t.Errorf("expected IsKnownRuntimeDecl(%q) == true", sym)
		}
	}
	for _, sym := range []string{"runtime.unregisteredSecretDecl", "unknown_c_symbol"} {
		if rtcontract.IsKnownRuntimeDecl(sym) {
			t.Errorf("expected IsKnownRuntimeDecl(%q) == false", sym)
		}
	}

	// Verify IsWriteBarrierHelper matches only the 5 audited WB helpers.
	for _, sym := range []string{
		"runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
		"runtime.rtAtomicStorePtrWB", "runtime.rtAtomicStoreRelaxedPtrWB",
		"runtime.rtMemclrHasPointers",
	} {
		if !rtcontract.IsWriteBarrierHelper(sym) {
			t.Errorf("expected IsWriteBarrierHelper(%q) == true", sym)
		}
	}
	for _, sym := range []string{"runtime.gcAlloc", "runtime.tlsPtr", "runtime.unregistered"} {
		if rtcontract.IsWriteBarrierHelper(sym) {
			t.Errorf("expected IsWriteBarrierHelper(%q) == false", sym)
		}
	}

	// Verify symTable-derived synthesis and soundness rules:
	// - AttrAlloc -> AllocRoot, AttrLocalSafepoint -> SafepointLocal,
	//   AttrNonSuspendingIndirect -> SuspendNonSuspendingIndirect.
	// - AttrNoPanic / AttrNoSafepoint MUST NOT synthesize PanicNone / SafepointNone.
	// - Zero-value Alloc/Safepoint/Panic MUST remain *Default (unchecked).
	if c, ok := rtcontract.LookupRuntimeContract("runtime.gcAlloc"); !ok ||
		c.Alloc != rtcontract.AllocRoot || c.Safepoint != rtcontract.SafepointLocal ||
		c.Panic != rtcontract.PanicDefault || !c.IsNoSuspend() {
		t.Errorf("unexpected synthesized contract for runtime.gcAlloc: ok=%v c=%+v", ok, c)
	}
	if c, ok := rtcontract.LookupRuntimeContract("runtime.ifaceEq"); !ok ||
		c.Suspend != rtcontract.SuspendNonSuspendingIndirect ||
		c.Alloc != rtcontract.AllocDefault || c.Safepoint != rtcontract.SafepointDefault ||
		c.Panic != rtcontract.PanicDefault {
		t.Errorf("unexpected synthesized contract for runtime.ifaceEq: ok=%v c=%+v", ok, c)
	}
	if c, ok := rtcontract.LookupRuntimeContract("runtime.ehDrivePanicDeferChild"); !ok ||
		!c.YesWBRecBoundary || c.Safepoint != rtcontract.SafepointLocal ||
		c.Suspend != rtcontract.SuspendNonSuspendingIndirect {
		t.Errorf("unexpected merged contract for runtime.ehDrivePanicDeferChild: ok=%v c=%+v", ok, c)
	}
	if c, ok := rtcontract.LookupRuntimeContract("runtime.mapaccess1_fast64"); !ok ||
		c.Suspend != rtcontract.SuspendNonSuspendingIndirect ||
		c.Panic != rtcontract.PanicDefault || c.Safepoint != rtcontract.SafepointDefault {
		t.Errorf("unexpected synthesized contract for runtime.mapaccess1_fast64: ok=%v c=%+v", ok, c)
	}
	if c, ok := rtcontract.LookupRuntimeContract("runtime.coroFreeFrame"); ok {
		t.Errorf("runtime.coroFreeFrame must not synthesize a contract from AttrNoPanic/AttrNoSafepoint, got %+v", c)
	}
	if c, ok := rtcontract.LookupRuntimeContract("runtime.chansend"); !ok ||
		c.Suspend != rtcontract.SuspendLeafInitiator ||
		c.Alloc != rtcontract.AllocDefault || c.Safepoint != rtcontract.SafepointDefault ||
		c.Panic != rtcontract.PanicDefault {
		t.Errorf("unexpected contract for runtime.chansend (zero values must remain *Default): ok=%v c=%+v", ok, c)
	}

	// Verify non-exempt blocking/callback OS symbols are NOT exempted.
	for _, sym := range []string{"qsort", "bsearch", "recv", "poll", "select", "WaitForSingleObject", "EnumWindows"} {
		if rtcontract.IsRuntimeNonBlockingExempt(sym) {
			t.Errorf("unexpected runtime nonblocking exemption for %q", sym)
		}
	}
	// Verify Darwin $-suffixed exempt symbol still resolves via base name.
	if !rtcontract.IsRuntimeNonBlockingExempt("nanosleep$UNIX2003") {
		t.Error("expected nanosleep$UNIX2003 to match audited runtime exemption for nanosleep")
	}

	// Verify synthetic symbol and generic base name helpers.
	for _, sym := range []string{
		"runtime.init", "runtime.init#1", "runtime.gcFinalizerLoop$resume",
		"runtime.foo$func1", "runtime.bar$thunk", "__llgo.inline.gcWriteBarrier",
	} {
		if !rtcontract.IsSyntheticRuntimeSym(sym) {
			t.Errorf("expected %q to be classified synthetic", sym)
		}
	}
	if rtcontract.IsSyntheticRuntimeSym("runtime.rtPublishLeafFrame") {
		t.Error("runtime.rtPublishLeafFrame must not be synthetic")
	}
	for _, sym := range []string{
		"runtime.rtPublishLeafFrame",
		"runtime.rtParkCurrent",
		"runtime.rtParkCurrentPoll",
		"runtime.rtParkCurrentForever",
		"runtime.rtParkCurrentYield",
	} {
		if !rtcontract.IsRuntimeLeafParkBoundary(sym) {
			t.Errorf("expected %q to be a runtime leaf park boundary", sym)
		}
		if !rtcontract.IsRuntimeLeafSuspendInitiator(sym) {
			t.Errorf("expected %q to be a runtime leaf suspend initiator", sym)
		}
	}
	for _, sym := range []string{
		"runtime.rtParkPrepare",
		"runtime.rtParkPreparePoll",
		"runtime.rtParkWaitFlagDirect",
		"runtime.rtParkPollDirect",
		"runtime.rtParkYieldDirect",
	} {
		if rtcontract.IsRuntimeLeafParkBoundary(sym) {
			t.Errorf("non-suspending helper %q must not be a leaf park boundary", sym)
		}
		if rtcontract.IsRuntimeLeafSuspendInitiator(sym) {
			t.Errorf("non-suspending helper %q must not be a leaf suspend initiator", sym)
		}
	}
	if got := rtcontract.CanonicalRuntimeBaseSym("runtime.AddCleanup[int, string]"); got != "runtime.AddCleanup" {
		t.Errorf("CanonicalRuntimeBaseSym generic func = %q", got)
	}
	if got := rtcontract.CanonicalRuntimeBaseSym("(*runtime.atomicPointer[runtime.m]).Load"); got != "(*runtime.atomicPointer).Load" {
		t.Errorf("CanonicalRuntimeBaseSym generic method = %q", got)
	}
}
