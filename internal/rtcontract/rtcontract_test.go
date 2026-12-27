package rtcontract_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/target"
)

func TestHasStage6HardwareIntrinsicTargetAware(t *testing.T) {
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

	// Portable intrinsics are available across all targets.
	for _, sym := range []string{
		"math.Sqrt", "math.Abs",
		"math/bits.TrailingZeros64", "math/bits.RotateLeft32",
		"math/bits.Mul", "math/bits.Mul64", "math/bits.Mul32",
	} {
		for _, spec := range []*target.Spec{amd64, arm64, wasm, nil} {
			if !rtcontract.HasStage6HardwareIntrinsic(sym, spec) {
				t.Errorf("expected %q to be a Stage 6 intrinsic on %v", sym, spec)
			}
		}
	}

	// Baseline FP rounding is lowered in Stage 6 on arm64 & wasm, NOT baseline amd64.
	for _, sym := range []string{"math.Floor", "math.Ceil", "math.Trunc"} {
		if rtcontract.HasStage6HardwareIntrinsic(sym, amd64) {
			t.Errorf("expected %q to be false on baseline amd64 so Stage 4 may inline it", sym)
		}
		if !rtcontract.HasStage6HardwareIntrinsic(sym, arm64) {
			t.Errorf("expected %q to be true on arm64", sym)
		}
		if !rtcontract.HasStage6HardwareIntrinsic(sym, wasm) {
			t.Errorf("expected %q to be true on wasm", sym)
		}
	}

	// ARM64-only baseline intrinsics must not block Stage 4 inlining on amd64 or wasm.
	for _, sym := range []string{"math.Round", "math.RoundToEven", "math.FMA"} {
		if rtcontract.HasStage6HardwareIntrinsic(sym, amd64) {
			t.Errorf("expected %q to be false on baseline amd64", sym)
		}
		if rtcontract.HasStage6HardwareIntrinsic(sym, wasm) {
			t.Errorf("expected %q to be false on wasm", sym)
		}
		if !rtcontract.HasStage6HardwareIntrinsic(sym, arm64) {
			t.Errorf("expected %q to be true on arm64", sym)
		}
	}

	// Runtime hardware atomic & pause intrinsics: native only, not Wasm.
	for _, sym := range []string{
		"runtime.rtAtomicLoad32", "runtime.rtAtomicLoadSeq32", "runtime.rtAtomicCas32",
		"runtime.rtAtomicLoadSeq64", "runtime.rtAtomicStoreSeq64",
		"runtime.rtAtomicLoadRelaxed64", "runtime.rtAtomicStoreRelaxed64",
		"runtime.rtAtomicXadd64", "runtime.rtAtomicLoadPtr", "runtime.rtAtomicStoreRelaxedPtr", "runtime.rtAtomicCasPtr",
		"runtime.rtAtomicFence", "runtime.rtProcPause", "runtime.rtFrameAddress",
	} {
		if !rtcontract.HasStage6HardwareIntrinsic(sym, amd64) ||
			!rtcontract.HasStage6HardwareIntrinsic(sym, arm64) ||
			!rtcontract.HasStage6HardwareIntrinsic(sym, nil) {
			t.Errorf("expected %q to be true on native/nil specs", sym)
		}
		if rtcontract.HasStage6HardwareIntrinsic(sym, wasm) {
			t.Errorf("expected %q to be false on wasm", sym)
		}
	}

	// Zero-libc linuxCloneThread: linux/amd64 and linux/arm64 only.
	linuxArm64, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("resolve linux/arm64: %v", err)
	}
	linux386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("resolve linux/386: %v", err)
	}
	if !rtcontract.HasStage6HardwareIntrinsic("runtime.linuxCloneThread", amd64) {
		t.Errorf("expected linuxCloneThread true on linux/amd64")
	}
	if !rtcontract.HasStage6HardwareIntrinsic("runtime.linuxCloneThread", linuxArm64) {
		t.Errorf("expected linuxCloneThread true on linux/arm64")
	}
	for _, spec := range []*target.Spec{arm64, linux386, wasm, nil} {
		if rtcontract.HasStage6HardwareIntrinsic("runtime.linuxCloneThread", spec) {
			t.Errorf("expected linuxCloneThread false on %v", spec)
		}
	}

	if !rtcontract.IsStage6LoweredBuiltin("internal/abi.NoEscape", amd64) ||
		!rtcontract.IsStage6LoweredBuiltin("math.Sqrt", arm64) ||
		rtcontract.IsStage6LoweredBuiltin("example.com/pkg.Foo", arm64) {
		t.Error("unexpected IsStage6LoweredBuiltin result")
	}
	for _, sym := range []string{
		"runtime.gcCollect", "runtime.gcCollectImpl",
		"runtime.rtCallRawFn0", "runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0", "runtime.rtCallResume",
		"runtime.rtCallCoroFn", "runtime.rtCallTimerFunc", "runtime.rtTimersPoll",
		"runtime.rtTypeHash", "runtime.ifaceHashValue",
		"runtime.fsKeyEqual", "runtime.godebugNotify", "runtime.rtReadGodebugMetric",
	} {
		if !rtcontract.IsNonSuspendingRuntimeIndirect("runtime", sym) {
			t.Errorf("expected %q to be non-suspending runtime indirect", sym)
		}
	}
}
