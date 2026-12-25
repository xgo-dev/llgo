// Package targetlower owns target-specific Stage 6 lowering: portable hardware
// math/bits intrinsics, Linux direct inline-asm syscalls, and architecture
// feature queries.
package targetlower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// IsWasm reports whether spec targets WebAssembly (wasip1, js, or wasm32/64).
func IsWasm(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if spec.IsWasm() {
		return true
	}
	return spec.GOARCH == "wasm" || spec.GOARCH == "wasm32" || spec.GOARCH == "wasm64" ||
		spec.GOOS == "wasip1" || spec.GOOS == "js" ||
		strings.HasPrefix(strings.ToLower(spec.Triple), "wasm")
}

// IsFreestandingOrWasm reports whether spec is a freestanding/bare-metal or Wasm target.
func IsFreestandingOrWasm(spec *target.Spec) bool {
	if IsWasm(spec) {
		return true
	}
	return spec != nil && (spec.GOOS == "none" || spec.GOOS == "baremetal")
}

// IsARM64 reports whether spec targets 64-bit ARM.
func IsARM64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "arm64"
}

// IsAMD64 reports whether spec targets x86-64.
func IsAMD64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "amd64"
}

// HasBaselineRoundFP reports whether the target baseline ISA has single-instruction
// IEEE-754 floor/ceil/trunc without libm calls.
func HasBaselineRoundFP(spec *target.Spec) bool {
	return IsARM64(spec) || IsWasm(spec)
}

// Emitter carries the narrow physical LIR emission context needed by target
// intrinsic and inline-syscall lowerers without importing internal/lower.
type Emitter struct {
	Target   *target.Spec
	WordSize int64
	GoFnSym  string
	LIRFn    *lir.Func
	CurBlk   ssa.BlockID

	I1T   lir.TypeID
	I8T   lir.TypeID
	I16T  lir.TypeID
	I32T  lir.TypeID
	I64T  lir.TypeID
	WordT lir.TypeID
	F32T  lir.TypeID
	F64T  lir.TypeID

	GetVal         func(ssa.ValueID) ssa.ValueID
	Bind           func(goir.Value, ssa.ValueID)
	CoerceToWord   func(goir.Value, ssa.ValueID) ssa.ValueID
	DataResultType func(goir.Value) []goir.Type
	LowerSSAType   func(goir.TypeID) (lir.TypeID, error)
}
