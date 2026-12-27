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
