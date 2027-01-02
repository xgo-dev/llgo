package goir

import "github.com/xgo-dev/llgo/internal/goir/summary"

// Re-export the pure-data summary schema, constants, codec, and symbol
// classifiers from internal/goir/summary so existing callers keep using goir.*
// seamlessly while IPA and cache consumers can depend on the leaf package.
type (
	RuntimeInitFlags       = summary.RuntimeInitFlags
	ReachUses              = summary.ReachUses
	InitStmtSummary        = summary.InitStmtSummary
	ReachSummary           = summary.ReachSummary
	EscapeCallEdge         = summary.EscapeCallEdge
	LocalEscape            = summary.LocalEscape
	FuncSigTarget          = summary.FuncSigTarget
	ParamSig               = summary.ParamSig
	ParamStaticArg         = summary.ParamStaticArg
	ParamForward           = summary.ParamForward
	ParamIfaceCall         = summary.ParamIfaceCall
	ParamIfaceArg          = summary.ParamIfaceArg
	ParamCallEdge          = summary.ParamCallEdge
	ParamInvokeEdge        = summary.ParamInvokeEdge
	FactoryCallSite        = summary.FactoryCallSite
	ScopedFuncSigTarget    = summary.ScopedFuncSigTarget
	ImmutableGlobalKind    = summary.ImmutableGlobalKind
	ImmutableGlobalBinding = summary.ImmutableGlobalBinding
	GlobalFuncCall         = summary.GlobalFuncCall
	GlobalIfaceCall        = summary.GlobalIfaceCall
	FuncStoreKind          = summary.FuncStoreKind
	FuncSlotStore          = summary.FuncSlotStore
	FieldFuncCall          = summary.FieldFuncCall
	StructFuncFieldMeta    = summary.StructFuncFieldMeta
	GlobalAddrCallEdge     = summary.GlobalAddrCallEdge
	NonNilCallArgs         = summary.NonNilCallArgs
	FuncSummary            = summary.FuncSummary
	FuncTypeMeta           = summary.FuncTypeMeta
	MethodFuncSig          = summary.MethodFuncSig
	IfaceImpl              = summary.IfaceImpl
	BoxedTypeNode          = summary.BoxedTypeNode
	MethodTypeEdge         = summary.MethodTypeEdge
	RawSummary             = summary.RawSummary
)

const (
	UsesAlloc                    = summary.UsesAlloc
	UsesConcurrency              = summary.UsesConcurrency
	UsesArgs                     = summary.UsesArgs
	UsesPanic                    = summary.UsesPanic
	UsesGoSpawn                  = summary.UsesGoSpawn
	AllRuntimeInit               = summary.AllRuntimeInit
	ImmutableGlobalNil           = summary.ImmutableGlobalNil
	ImmutableGlobalFunc          = summary.ImmutableGlobalFunc
	ImmutableGlobalFactory       = summary.ImmutableGlobalFactory
	ImmutableGlobalIfaceConcrete = summary.ImmutableGlobalIfaceConcrete
	ImmutableGlobalFuncSet       = summary.ImmutableGlobalFuncSet
	FuncStoreStatic              = summary.FuncStoreStatic
	FuncStoreFactory             = summary.FuncStoreFactory
	FuncStoreParam               = summary.FuncStoreParam
	MakeFuncGeneralBit           = summary.MakeFuncGeneralBit
)

// BasicTypeKeys lists the sorted canonical type keys of all 18 predeclared Go
// basic types (re-exported from internal/goir/summary).
var BasicTypeKeys = summary.BasicTypeKeys

// EncodeRawSummary deterministically encodes a frozen RawSummary into its
// compact versioned binary representation.
func EncodeRawSummary(s *RawSummary) ([]byte, error) { return summary.Encode(s) }

// DecodeRawSummary decodes a binary RawSummary produced by EncodeRawSummary.
func DecodeRawSummary(data []byte) (*RawSummary, error) { return summary.Decode(data) }

// IfaceMethodKey returns the canonical method-table key matching reflectdata.
func IfaceMethodKey(name, pkgPath, fallbackPkg string) string {
	return summary.IfaceMethodKey(name, pkgPath, fallbackPkg)
}

// IsBasicTypeKey reports whether key is the CanonicalTypeKey of an unnamed basic type.
func IsBasicTypeKey(key string) bool { return summary.IsBasicTypeKey(key) }

// IsNamedTypeKey reports whether key is the CanonicalTypeKey of a named type.
func IsNamedTypeKey(key string) bool { return summary.IsNamedTypeKey(key) }

// IsReflectTypeLinksSym reports whether sym performs dynamic RTTI typelinks lookup.
func IsReflectTypeLinksSym(sym string) bool { return summary.IsReflectTypeLinksSym(sym) }

// IsReflectStructOfSym reports whether sym dynamically synthesizes unnamed structs.
func IsReflectStructOfSym(sym string) bool { return summary.IsReflectStructOfSym(sym) }

// IsReflectTypeSynthSym reports whether sym can dynamically synthesize composite types.
func IsReflectTypeSynthSym(sym string) bool { return summary.IsReflectTypeSynthSym(sym) }

// IsDynamicIfaceMethodSym reports whether sym registers a dynamic interface method closure.
func IsDynamicIfaceMethodSym(sym string) bool { return summary.IsDynamicIfaceMethodSym(sym) }

// FuncBodyHash returns a deterministic semantic SHA-256 digest of f's canonical
// GoIR identity, policy (including PolicyNoInline, PolicyUintptrEscapes, and
// PolicySkipCrossInl), target features, signature, and SSA body. It is shared
// by L2 RawSummary.InlineBodyHash, IPA ProgramFacts.ComputeSliceHash, and
// cross-package inline verification, and is intentionally independent of
// human-readable Func.String() debug formatting, arena TypeID sharing, and
// unrelated package symbols.
func FuncBodyHash(f Func) [32]byte {
	if !f.Valid() {
		return [32]byte{}
	}
	return newSparseFuncBodyHasher(f.rec.pkg).hashFunc(f)
}
