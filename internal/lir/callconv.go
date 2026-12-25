package lir

import (
	"fmt"
	"strings"
)

// CallConv identifies a backend-agnostic logical calling convention carried on
// LIR function signatures and call instructions.
type CallConv uint8

const (
	CCGo CallConv = iota
	CCC
	CCStdcall
	CCWasm
	CCPreserveMost // Cold runtime slow paths (gc alloc slow, panic)
	ccCount
)

// CallConvSpec is the canonical backend-agnostic declarative specification for
// a built-in lir.CallConv. Backend-specific spellings (such as LLVM IR calling
// convention keywords and ABI classifiers) live in backend registries keyed by
// lir.CallConv rather than in this package.
type CallConvSpec struct {
	// Name is the unique canonical display identifier (e.g. "go", "c",
	// "stdcall", "wasm", "preserve_most").
	Name string

	// DirectiveAlias is the user-facing directive calling-convention name
	// (e.g. "go", "cdecl", "stdcall") when this CallConv maps directly from
	// directive.CallConv, or "" for compiler-internal/platform conventions.
	DirectiveAlias string

	// NeedsCABI reports whether calls and definitions using this convention
	// require target C ABI aggregate classification, register coercion, and
	// scalar extension attributes in Stage 7 backends.
	NeedsCABI bool

	// SupportsVariadic reports whether C-style variadic signatures (`...`) are
	// valid under this calling convention during Stage 6 lowering.
	SupportsVariadic bool

	// IsForeign reports whether calls cross out of the Go calling convention.
	IsForeign bool

	// CalleeCleanupOn386 reports whether 32-bit x86 callees pop stack arguments
	// (Windows stdcall semantics).
	CalleeCleanupOn386 bool

	// AllowTailCall reports whether calls using this convention are eligible
	// for tail-call emission when call-site constraints permit.
	AllowTailCall bool

	// AllowNoSplitFastPath reports whether compiler-generated nosplit/cold fast
	// paths may invoke functions under this convention directly without C ABI
	// boundary marshaling.
	AllowNoSplitFastPath bool

	// RequiresExplicitCallSig reports whether Stage 6 call sites must attach
	// explicit lir.FuncSig metadata (via SetCallSig) for Stage 7 lowering.
	RequiresExplicitCallSig bool
}

var callConvSpecs = [ccCount]CallConvSpec{
	CCGo: {
		Name:                    "go",
		DirectiveAlias:          "go",
		NeedsCABI:               false,
		SupportsVariadic:        false,
		IsForeign:               false,
		CalleeCleanupOn386:      false,
		AllowTailCall:           true,
		AllowNoSplitFastPath:    true,
		RequiresExplicitCallSig: false,
	},
	CCC: {
		Name:                    "c",
		DirectiveAlias:          "cdecl",
		NeedsCABI:               true,
		SupportsVariadic:        true,
		IsForeign:               true,
		CalleeCleanupOn386:      false,
		AllowTailCall:           true,
		AllowNoSplitFastPath:    false,
		RequiresExplicitCallSig: true,
	},
	CCStdcall: {
		Name:                    "stdcall",
		DirectiveAlias:          "stdcall",
		NeedsCABI:               true,
		SupportsVariadic:        false,
		IsForeign:               true,
		CalleeCleanupOn386:      true,
		AllowTailCall:           false,
		AllowNoSplitFastPath:    false,
		RequiresExplicitCallSig: true,
	},
	CCWasm: {
		Name:                    "wasm",
		DirectiveAlias:          "",
		NeedsCABI:               false,
		SupportsVariadic:        false,
		IsForeign:               true,
		CalleeCleanupOn386:      false,
		AllowTailCall:           true,
		AllowNoSplitFastPath:    false,
		RequiresExplicitCallSig: true,
	},
	CCPreserveMost: {
		Name:                    "preserve_most",
		DirectiveAlias:          "",
		NeedsCABI:               false,
		SupportsVariadic:        false,
		IsForeign:               false,
		CalleeCleanupOn386:      false,
		AllowTailCall:           true,
		AllowNoSplitFastPath:    true,
		RequiresExplicitCallSig: true,
	},
}

// Valid reports whether cc is a defined built-in CallConv.
func (cc CallConv) Valid() bool {
	return int(cc) < len(callConvSpecs)
}

// LookupSpec returns the declarative CallConvSpec for cc and ok=true when cc is
// a defined built-in calling convention.
func (cc CallConv) LookupSpec() (CallConvSpec, bool) {
	if int(cc) >= len(callConvSpecs) {
		return CallConvSpec{}, false
	}
	return callConvSpecs[cc], true
}

// Spec returns the declarative CallConvSpec for cc, or the zero CallConvSpec
// when cc is not a defined built-in calling convention.
func (cc CallConv) Spec() CallConvSpec {
	spec, _ := cc.LookupSpec()
	return spec
}

// String returns the canonical Name for cc, or "CallConv(<n>)" when unknown.
func (cc CallConv) String() string {
	if spec, ok := cc.LookupSpec(); ok {
		return spec.Name
	}
	return fmt.Sprintf("CallConv(%d)", cc)
}

// AllCallConvs returns all defined built-in calling conventions in enum order.
func AllCallConvs() []CallConv {
	out := make([]CallConv, len(callConvSpecs))
	for i := range callConvSpecs {
		out[i] = CallConv(i)
	}
	return out
}

// ParseCallConv resolves a canonical calling convention Name or DirectiveAlias
// (case-insensitive, whitespace-trimmed) to its built-in lir.CallConv.
func ParseCallConv(name string) (CallConv, bool) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if norm == "" {
		return CCGo, false
	}
	for i, spec := range callConvSpecs {
		if spec.Name == norm || (spec.DirectiveAlias != "" && spec.DirectiveAlias == norm) {
			return CallConv(i), true
		}
	}
	return CCGo, false
}
