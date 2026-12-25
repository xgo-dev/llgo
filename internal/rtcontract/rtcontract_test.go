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
}
