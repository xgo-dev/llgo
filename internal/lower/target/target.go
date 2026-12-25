// Package targetlower owns target-specific Stage 6 lowering: portable hardware
// math/bits intrinsics, Linux direct inline-asm syscalls, and architecture
// feature queries.
package targetlower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// IsWasm reports whether spec targets WebAssembly (wasip1, js, or wasm32/64).
func IsWasm(spec *target.Spec) bool {
	return rtcontract.IsWasm(spec)
}

// IsFreestandingOrWasm reports whether spec is a freestanding/bare-metal or Wasm target.
func IsFreestandingOrWasm(spec *target.Spec) bool {
	if IsWasm(spec) {
		return true
	}
	return spec != nil && (spec.IsBareMetal() || spec.GOOS == "none" || spec.GOOS == "baremetal")
}

// IsARM64 reports whether spec targets 64-bit ARM.
func IsARM64(spec *target.Spec) bool {
	return rtcontract.IsARM64(spec)
}

// IsAMD64 reports whether spec targets x86-64.
func IsAMD64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "amd64"
}

// HasBaselineRoundFP reports whether the target baseline ISA has single-instruction
// IEEE-754 floor/ceil/trunc without libm calls.
func HasBaselineRoundFP(spec *target.Spec) bool {
	return rtcontract.HasBaselineRoundFP(spec)
}

// Emitter carries the narrow physical LIR emission context needed by target
// intrinsic and inline-syscall lowerers without importing internal/lower.
type Emitter struct {
	Target    *target.Spec
	PkgPath   string
	WordSize  int64
	AddrSize  int64
	GoFnSym   string
	CGU       *lir.CGU
	SeenFuncs map[string]bool
	LIRFn     *lir.Func
	CurBlk    ssa.BlockID

	VoidT lir.TypeID
	I1T   lir.TypeID
	I8T   lir.TypeID
	I16T  lir.TypeID
	I32T  lir.TypeID
	I64T  lir.TypeID
	WordT lir.TypeID
	PtrT  lir.TypeID
	F32T  lir.TypeID
	F64T  lir.TypeID

	GetVal         func(ssa.ValueID) ssa.ValueID
	Bind           func(goir.Value, ssa.ValueID)
	BindTuple      func(goir.Value, []ssa.ValueID)
	CoerceToWord   func(goir.Value, ssa.ValueID) ssa.ValueID
	DataResultType func(goir.Value) []goir.Type
	LowerSSAType   func(goir.TypeID) (lir.TypeID, error)
	V16I8          func() lir.TypeID
	V8I16          func() lir.TypeID
	V4I32          func() lir.TypeID
	V2I64          func() lir.TypeID
	U64Pair        func() lir.TypeID
	RegisterGCRoot func(ssa.ValueID, goir.TypeID)
}
