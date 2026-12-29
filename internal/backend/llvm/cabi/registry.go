package cabi

import (
	"fmt"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/lir"
)

// CallState holds optional per-signature register-allocation state maintained
// across parameters of a single signature (for example, System V AMD64's
// remaining GPR and SSE register counters). Stateless classifiers return nil
// from Classifier.NewState.
type CallState interface {
	// AccountDirectScalar updates register availability for a directly passed
	// scalar, pointer, or vector parameter.
	AccountDirectScalar(ty Type)
}

// Classifier implements target- and calling-convention-specific C ABI
// classification rules. Built-in platform ABIs and custom calling convention
// extensions implement this interface and register with a Registry.
type Classifier interface {
	// Name returns a stable diagnostic name for this classifier (e.g. "sysv-amd64").
	Name() string

	// Matches reports whether this classifier handles (t, cc).
	Matches(t Target, cc lir.CallConv) bool

	// ScalarExt derives the LLVM scalar integer extension attribute
	// (signext, zeroext, or none) for a scalar parameter or return value.
	ScalarExt(t Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr

	// ClassifyReturn classifies a non-empty aggregate return type.
	ClassifyReturn(t Target, ty Type) RetPlan

	// NewState creates optional per-call register tracking state once return
	// classification has determined whether a hidden sret pointer is used.
	// Stateless classifiers return nil.
	NewState(t Target, hasSRet bool) CallState

	// ClassifyParam classifies a non-empty aggregate parameter type, updating
	// state when non-nil.
	ClassifyParam(t Target, ty Type, state CallState) ParamPlan
}

// LLVMCallConvRule declaratively maps a lir.CallConv to its LLVM IR calling
// convention keyword (e.g. "x86_stdcallcc", "preserve_mostcc", or "" for
// LLVM's default C calling convention) per Target Family.
type LLVMCallConvRule struct {
	CallConv lir.CallConv

	// DefaultKeyword is emitted on target families not listed in FamilyKeywords.
	DefaultKeyword string

	// FamilyKeywords optionally overrides DefaultKeyword for specific target
	// families (e.g. FamilyX86_32 -> "x86_stdcallcc" for CCStdcall).
	FamilyKeywords map[Family]string

	// NeedsCABIOverride allows custom registries to specify NeedsCABI for
	// synthetic calling conventions not in lir's built-in CallConvSpec table.
	NeedsCABIOverride bool
	NeedsCABI         bool
}

// Registry holds a deterministic ordered list of Classifiers and declarative
// LLVM calling-convention keyword rules. Later classifier registrations take
// precedence over earlier ones so specialized (Target, CallConv) classifiers
// cleanly override generic per-family fallbacks.
type Registry struct {
	classifiers []Classifier
	ccRules     map[lir.CallConv]LLVMCallConvRule
	frozen      bool
}

// NewRegistry creates an empty mutable Registry isolated from DefaultRegistry.
func NewRegistry() *Registry {
	return &Registry{
		ccRules: make(map[lir.CallConv]LLVMCallConvRule),
	}
}

var defaultLLVMCallConvRules = []LLVMCallConvRule{
	{
		CallConv:       lir.CCGo,
		DefaultKeyword: "",
	},
	{
		CallConv:       lir.CCC,
		DefaultKeyword: "",
	},
	{
		CallConv:       lir.CCStdcall,
		DefaultKeyword: "",
		FamilyKeywords: map[Family]string{
			FamilyX86_32: "x86_stdcallcc",
		},
	},
	{
		CallConv:       lir.CCWasm,
		DefaultKeyword: "",
	},
	{
		CallConv:       lir.CCPreserveMost,
		DefaultKeyword: "preserve_mostcc",
	},
}

func newDefaultRegistry() *Registry {
	r := NewRegistry()
	for _, rule := range defaultLLVMCallConvRules {
		r.RegisterLLVMCallConv(rule)
	}
	for _, clf := range []Classifier{
		sysvAMD64Classifier{},
		aapcs64Classifier{},
		win64Classifier{},
		x86_32Classifier{},
		arm32Classifier{},
		riscv32Classifier{},
		riscv64Classifier{},
		wasmClassifier{},
		avrClassifier{},
		xtensaClassifier{},
	} {
		r.RegisterClassifier(clf)
	}
	r.frozen = true
	return r
}

var defaultRegistry = newDefaultRegistry()

// DefaultRegistry returns the canonical immutable built-in C ABI Registry.
// Call DefaultRegistry().Clone() or NewRegistry() to register custom extensions
// without mutating shared global state.
func DefaultRegistry() *Registry {
	return defaultRegistry
}

func (r *Registry) effective() *Registry {
	if r == nil {
		return defaultRegistry
	}
	return r
}

// Clone returns an independent mutable copy of r.
func (r *Registry) Clone() *Registry {
	src := r.effective()
	cp := &Registry{
		classifiers: slices.Clone(src.classifiers),
		ccRules:     make(map[lir.CallConv]LLVMCallConvRule, len(src.ccRules)),
	}
	for cc, rule := range src.ccRules {
		rule.FamilyKeywords = maps.Clone(rule.FamilyKeywords)
		cp.ccRules[cc] = rule
	}
	return cp
}

// RegisterClassifier appends c to r. Later registrations take precedence over
// earlier ones during LookupClassifier. Panics if r is nil/frozen or c is
// nil/unnamed.
func (r *Registry) RegisterClassifier(c Classifier) {
	if r == nil || r.frozen {
		panic("cabi: cannot mutate nil or frozen Registry (use Clone() or NewRegistry())")
	}
	if c == nil || c.Name() == "" {
		panic("cabi: RegisterClassifier requires a non-nil Classifier with a non-empty Name")
	}
	r.classifiers = append(r.classifiers, c)
}

// LookupClassifier returns the highest-priority Classifier matching (t, cc).
func (r *Registry) LookupClassifier(t Target, cc lir.CallConv) (Classifier, bool) {
	reg := r.effective()
	for i := len(reg.classifiers) - 1; i >= 0; i-- {
		if reg.classifiers[i].Matches(t, cc) {
			return reg.classifiers[i], true
		}
	}
	return nil, false
}

// Classifiers returns a snapshot of all Classifiers registered on r in
// registration order.
func (r *Registry) Classifiers() []Classifier {
	return slices.Clone(r.effective().classifiers)
}

// RegisterLLVMCallConv registers or overrides the declarative LLVM calling
// convention rule for rule.CallConv on r. Panics if r is nil or frozen.
func (r *Registry) RegisterLLVMCallConv(rule LLVMCallConvRule) {
	if r == nil || r.frozen {
		panic("cabi: cannot mutate nil or frozen Registry (use Clone() or NewRegistry())")
	}
	if r.ccRules == nil {
		r.ccRules = make(map[lir.CallConv]LLVMCallConvRule)
	}
	rule.FamilyKeywords = maps.Clone(rule.FamilyKeywords)
	r.ccRules[rule.CallConv] = rule
}

// LLVMCallConv translates cc to its LLVM IR calling convention keyword for
// target t using r's declarative calling-convention table.
func (r *Registry) LLVMCallConv(t Target, cc lir.CallConv) (string, error) {
	reg := r.effective()
	rule, ok := reg.ccRules[cc]
	if !ok {
		return "", fmt.Errorf("cabi: unknown lir.CallConv %d", cc)
	}
	if kw, has := rule.FamilyKeywords[t.Family]; has {
		return kw, nil
	}
	return rule.DefaultKeyword, nil
}

// NeedsCABI reports whether cc requires target C ABI classification and
// marshaling under r, consulting any custom rule override before lir.CallConvSpec.
func (r *Registry) NeedsCABI(cc lir.CallConv) bool {
	reg := r.effective()
	if rule, ok := reg.ccRules[cc]; ok && rule.NeedsCABIOverride {
		return rule.NeedsCABI
	}
	return cc.Spec().NeedsCABI
}

// NeedsCABI reports whether cc requires target C ABI classification and
// marshaling according to lir.CallConvSpec.
func NeedsCABI(cc lir.CallConv) bool {
	return cc.Spec().NeedsCABI
}

// LookupClassifier returns the highest-priority built-in Classifier matching (t, cc).
func LookupClassifier(t Target, cc lir.CallConv) (Classifier, bool) {
	return defaultRegistry.LookupClassifier(t, cc)
}

// LLVMCallConv translates a lir.CallConv to its LLVM IR calling convention
// keyword for target t via DefaultRegistry.
func LLVMCallConv(t Target, cc lir.CallConv) (string, error) {
	return defaultRegistry.LLVMCallConv(t, cc)
}

// standardScalarExt implements the common C ABI narrow-scalar extension rule
// shared by SysV AMD64, Darwin AAPCS64, x86-32, ARM32, RISC-V32, and Wasm.
func standardScalarExt(kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	switch kind {
	case lir.PhysI1:
		return ExtZeroExt
	case lir.PhysI8, lir.PhysI16:
		switch sign {
		case lir.SignSigned:
			return ExtSignExt
		case lir.SignUnsigned:
			return ExtZeroExt
		default:
			return ExtNone
		}
	default:
		return ExtNone
	}
}
