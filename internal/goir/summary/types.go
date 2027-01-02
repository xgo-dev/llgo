// Package summary defines the serializable per-package GoIR metadata schema
// (RawSummary, FuncSummary, LocalEscape, ReachSummary), its canonical SHA-256
// Digest, compact binary codec, and pure symbol/type-key classifiers.
//
// This package is intentionally a pure-data leaf depending only on
// internal/bincodec and the Go standard library so IPA and cache consumers
// do not need to pull in SSA IR structures or the AST/go/types builder.
package summary

import (
	"maps"
	"slices"
)

// RuntimeInitFlags names optional runtime startup services.
type RuntimeInitFlags uint8

const (
	UsesAlloc RuntimeInitFlags = 1 << iota
	UsesConcurrency
	UsesArgs
	UsesPanic
	UsesGoSpawn
	AllRuntimeInit = UsesAlloc | UsesConcurrency | UsesArgs | UsesPanic | UsesGoSpawn
)

// ReachUses is recorded on functions and init statements so the fixed point
// can combine capabilities from reachable code only:
//   - UsesMethodMetadata (Level 1): observes concrete method-table metadata
//     (e.g. reflect.Type.NumMethod, reflect.Value.NumMethod) without requiring
//     uncalled method bodies to remain callable.
//   - UsesReflect (Level 2): dynamically looks up/invokes methods via
//     Method / MethodByName / Methods, requiring callable method bodies.
//   - UsesDynamicIfaceAssert: performs dynamic interface assertions.
//   - UsesTypeLinks: performs dynamic RTTI typelinks lookup (typesByString /
//     PointerTo / SliceOf / StructOf / etc.).
//   - UsesStructOf: dynamically constructs/matches unnamed structs via StructOf.
//   - UsesDirectTypeLinks: directly invokes reflect.typelinks / compiledTypelinks
//     outside standard reflect type-constructor helpers.
//   - UsesReflectTypeSynth: dynamically derives or synthesizes composite types
//     (New / Zero / Addr / PointerTo / SliceOf / MapOf / MakeSlice / etc.).
//   - UsesDynamicIfaceMethod: registers dynamic method closures (abi.Method.Ifn)
//     via runtime.rtReflectAddDynamicMethodOff, requiring OpIfaceCall closure
//     context handoff and open-world interface dispatch assumptions.
type ReachUses struct {
	UsesReflect, UsesMethodMetadata, UsesDynamicIfaceAssert                bool
	UsesTypeLinks, UsesStructOf, UsesDirectTypeLinks, UsesReflectTypeSynth bool
	UsesDynamicIfaceMethod                                                 bool
	RuntimeInit                                                            RuntimeInitFlags
}

// InitStmtSummary describes one initializer in canonical source order.
// Pure means that skipping it preserves observable effects if its outputs
// are unused. InitFuncSym names the outlined 0-arg helper (<pkg>.init$v<idx>)
// for a pure dynamic single-var initializer. Defines and Refs use qualified
// symbol identities.
type InitStmtSummary struct {
	ReachUses
	Pure          bool
	InitFuncSym   string
	Defines, Refs []string
}

// ReachSummary records local per-package reachability inputs before any
// binary-specific pruning. A missing record requires conservative
// initialization and RTTI.
type ReachSummary struct {
	ReachUses
	Imports, AsmRefs []string
	// SymbolRefs holds outgoing references of static globals and method tables.
	SymbolRefs map[string][]string
	// GlobalFuncValSigs maps a statically initialized global symbol to the
	// Go function values embedded in its static initializer so IPA activates
	// their indirect-call signatures only when the global is reachable.
	GlobalFuncValSigs map[string][]FuncSigTarget
	// GlobalBoxedTypeRoots maps a statically initialized global symbol to root
	// indices into RawSummary.BoxedTypeNodes for concrete types boxed inside
	// its static initializer.
	GlobalBoxedTypeRoots map[string][]uint32
	// GlobalBoxedTypes maps a statically initialized global symbol to canonical
	// type keys boxed inside its static initializer (for closed-world reflect
	// visibility and method-table reachability).
	GlobalBoxedTypes map[string][]string
	InitPure         bool
	InitStmts        []InitStmtSummary
}

// Clone returns a deep copy of r (or nil if r is nil).
func (r *ReachSummary) Clone() *ReachSummary {
	if r == nil {
		return nil
	}
	out := *r
	out.Imports = slices.Clone(r.Imports)
	out.AsmRefs = slices.Clone(r.AsmRefs)
	out.SymbolRefs = maps.Clone(r.SymbolRefs)
	for sym, refs := range r.SymbolRefs {
		out.SymbolRefs[sym] = slices.Clone(refs)
	}
	out.GlobalFuncValSigs = maps.Clone(r.GlobalFuncValSigs)
	for sym, fvts := range r.GlobalFuncValSigs {
		out.GlobalFuncValSigs[sym] = slices.Clone(fvts)
	}
	out.GlobalBoxedTypeRoots = maps.Clone(r.GlobalBoxedTypeRoots)
	for sym, roots := range r.GlobalBoxedTypeRoots {
		out.GlobalBoxedTypeRoots[sym] = slices.Clone(roots)
	}
	out.GlobalBoxedTypes = maps.Clone(r.GlobalBoxedTypes)
	for sym, types := range r.GlobalBoxedTypes {
		out.GlobalBoxedTypes[sym] = slices.Clone(types)
	}
	out.InitStmts = slices.Clone(r.InitStmts)
	for i, stmt := range r.InitStmts {
		out.InitStmts[i].Defines = slices.Clone(stmt.Defines)
		out.InitStmts[i].Refs = slices.Clone(stmt.Refs)
	}
	return &out
}

// EscapeCallEdge records one unresolved direct-call parameter-flow edge so
// IPA can propagate EscapeSummary across package boundaries using metadata
// alone (zero IR decoding).
type EscapeCallEdge struct {
	Callee             string   // Direct call target symbol
	ArgParamMasks      []uint64 // ArgParamMasks[j] bit k: caller param k flows into callee arg j
	ArgDerefParamMasks []uint64 `json:",omitempty"` // ArgDerefParamMasks[j] bit k: value dereferenced from caller param k flows into callee arg j
	ArgElemParamMasks  []uint64 `json:",omitempty"` // ArgElemParamMasks[j] bit k: container holding caller param k flows into callee arg j
	RetEscapes         bool     // Callee return value escapes locally in caller
	RetMutated         bool     // Callee return value is mutated locally in caller
	RetSlotMask        uint64   // Bit r: callee return value flows into caller return slot r
}

// LocalEscape records intra-procedural parameter and closure-environment escape
// masks extracted during GoIR summary construction and propagated to a
// whole-program fixed point by IPA. ReadOnlyParamMask, ContentEscapeParamMask,
// and RetSlotParamMasks preserve cross-package precision for non-inlined calls
// (zero-copy `[]byte(s)`, non-escaping container/variadic slices whose elements
// may escape, and per-return-slot pointer flow).
type LocalEscape struct {
	NoEscapeParamMask      uint64           // Bit k: param k does not locally escape
	ReadOnlyParamMask      uint64           // Bit k: callee never mutates memory reachable via param k
	RetAliasParamMask      uint64           // Bit k: param k only aliases into return values (coarse union)
	RetSlotParamMasks      []uint64         // RetSlotParamMasks[r] bit k: param k may flow into return slot r
	EnvFieldNoEscapeMask   uint64           // Bit f: closure .env field f does not locally escape
	ContentEscapeParamMask uint64           `json:",omitempty"` // Bit k: values dereferenced from param k may escape (when param k itself does not)
	BaseNoEscapeMask       uint64           `json:",omitempty"` // NoEscapeParamMask before conservative CallEdges fallback
	BaseReadOnlyMask       uint64           `json:",omitempty"` // ReadOnlyParamMask before conservative CallEdges fallback
	BaseRetAliasMask       uint64           `json:",omitempty"` // RetAliasParamMask before conservative CallEdges fallback
	BaseRetSlotMasks       []uint64         `json:",omitempty"` // RetSlotParamMasks before conservative CallEdges fallback
	BaseContentEscapeMask  uint64           `json:",omitempty"` // ContentEscapeParamMask before conservative CallEdges fallback
	CallEdges              []EscapeCallEdge `json:",omitempty"` // Unresolved direct-call edges for IPA propagation
}

// Clone returns a deep copy of le.
func (le LocalEscape) Clone() LocalEscape {
	le.RetSlotParamMasks = slices.Clone(le.RetSlotParamMasks)
	le.BaseRetSlotMasks = slices.Clone(le.BaseRetSlotMasks)
	if len(le.CallEdges) > 0 {
		edges := make([]EscapeCallEdge, len(le.CallEdges))
		for i, e := range le.CallEdges {
			e.ArgParamMasks = slices.Clone(e.ArgParamMasks)
			e.ArgDerefParamMasks = slices.Clone(e.ArgDerefParamMasks)
			e.ArgElemParamMasks = slices.Clone(e.ArgElemParamMasks)
			edges[i] = e
		}
		le.CallEdges = edges
	}
	return le
}

// FuncSigTarget records one reachable function-value or closure target keyed
// by its canonical Go function signature so IPA can partition OpCallIndirect
// MaySuspend propagation by signature instead of tainting all indirect callers.
type FuncSigTarget struct {
	SigKey    string // Canonical Go function signature key (CanonicalFuncSigKey)
	TargetSym string // Concrete function or closure body symbol
}

// ParamSig records the canonical Go function signature of one directly invoked
// function-typed parameter (bit ParamIdx of FuncSummary.ParamCallMask).
type ParamSig struct {
	ParamIdx uint8
	SigKey   string
}

// ParamStaticArg records a statically known function symbol (OpFuncAddr or
// OpMakeClosure) passed as argument ParamIdx at a direct call site. When
// IsFactoryRet is true, TargetSym names a zero-func-param closure factory whose
// returned FactoryClosureSym is passed at ParamIdx. When FieldIdxPlus1 > 0,
// this argument describes function-typed field (FieldIdxPlus1-1) of a *Struct
// or Struct argument; when IsGlobalSlot is also true, TargetSym names an
// immutable global struct-field slot ("pkg.Var#fieldIdx").
type ParamStaticArg struct {
	ParamIdx      uint8
	TargetSym     string
	IsFactoryRet  bool
	FieldIdxPlus1 uint16
	IsGlobalSlot  bool
}

// ParamForward records caller parameter CallerParam forwarded directly into
// callee parameter CalleeParam at a direct call site.
// When ViaSliceElem is true, CallerParam is a slice-of-interface parameter
// whose element flows into CalleeParam.
// When FieldIdxPlus1 > 0, CallerParam is a *Struct parameter whose field
// (FieldIdxPlus1-1) flows into CalleeParam.
// When CalleeFieldP1 > 0, the value flows into field (CalleeFieldP1-1) of
// a local non-escaping *Struct passed at CalleeParam.
type ParamForward struct {
	CallerParam   uint8
	CalleeParam   uint8
	ViaSliceElem  bool
	FieldIdxPlus1 uint16
	CalleeFieldP1 uint16
}

// ParamIfaceCall records an OpIfaceCall directly on interface-typed
// OpParam(ParamIdx) (or on an OpTypeAssert of OpParam(ParamIdx) when
// ViaTypeAssert is true, e.g. `if sw, ok := w.(io.StringWriter); ok`).
// When ViaSliceElem is true, the interface receiver is loaded from a
// slice-of-interface parameter (e.g. `...any`).
// When FieldIdxPlus1 > 0, the interface receiver is loaded from field
// (FieldIdxPlus1-1) of pointer-to-struct parameter ParamIdx.
type ParamIfaceCall struct {
	ParamIdx      uint8
	SlotKey       string
	ViaTypeAssert bool
	ViaSliceElem  bool
	FieldIdxPlus1 uint16
}

// ParamIfaceArg records a statically known concrete receiver type, narrower
// multi-method interface qualifier, or fresh slice-of-interface literal passed
// as argument ParamIdx at a direct call site.
// When IsSliceLit is true, ElemRecvs holds the sorted deduplicated element
// descriptors ("" for nil, "#hash" for narrowed interface set, else concrete
// receiver type string).
// When FieldIdxPlus1 > 0, this argument describes field (FieldIdxPlus1-1) of
// a local non-escaping *Struct written immediately before the call.
// When !IsSliceLit and ConcreteRecv == "" and IfaceSetHash == "", the argument
// is a literal nil interface.
type ParamIfaceArg struct {
	ParamIdx      uint8
	ConcreteRecv  string
	IfaceSetHash  string
	ElemRecvs     []string
	IsSliceLit    bool
	FieldIdxPlus1 uint16
}

// Clone returns a deep copy of a.
func (a ParamIfaceArg) Clone() ParamIfaceArg {
	a.ElemRecvs = slices.Clone(a.ElemRecvs)
	return a
}

// ParamInvokeEdge records the arguments passed at an OpCallIndirect site
// invoking OpParam(ParamIdx) so IPA can resolve higher-order parametric
// callbacks (such as iter.Seq consumers like slices.Sorted(maps.Keys(m))).
type ParamInvokeEdge struct {
	ParamIdx uint8
	CallArgs ParamCallEdge
}

// Clone returns a deep copy of e.
func (e ParamInvokeEdge) Clone() ParamInvokeEdge {
	e.CallArgs = e.CallArgs.Clone()
	return e
}

// ParamCallEdge summarizes one direct call site to Callee that accepts at least
// one function-typed or interface-typed argument (or one invocation of an
// immutable unexported package-level global initialized by closure factory Callee).
// Any parameter index absent from StaticArgs, IfaceArgs, and ForwardParams
// represents an unresolved dynamic argument at that call site.
type ParamCallEdge struct {
	Callee        string
	StaticArgs    []ParamStaticArg
	ForwardParams []ParamForward
	IfaceArgs     []ParamIfaceArg
}

// Clone returns a deep copy of e.
func (e ParamCallEdge) Clone() ParamCallEdge {
	e.StaticArgs = slices.Clone(e.StaticArgs)
	e.ForwardParams = slices.Clone(e.ForwardParams)
	if len(e.IfaceArgs) > 0 {
		ia := make([]ParamIfaceArg, len(e.IfaceArgs))
		for i, a := range e.IfaceArgs {
			ia[i] = a.Clone()
		}
		e.IfaceArgs = ia
	}
	return e
}

// FactoryCallSite records an invocation of the closure returned by a call to
// FactoryEdge.Callee (either directly as F(fArgs...)(cArgs...) or via an
// immutable unexported package-global func variable g = F(fArgs...); g(cArgs...)).
// CallArgs.Callee holds the canonical indirect-call signature key for fallback
// when FactoryEdge.Callee is not a single-closure factory.
type FactoryCallSite struct {
	FactoryEdge ParamCallEdge
	CallArgs    ParamCallEdge
}

// Clone returns a deep copy of fc.
func (fc FactoryCallSite) Clone() FactoryCallSite {
	fc.FactoryEdge = fc.FactoryEdge.Clone()
	fc.CallArgs = fc.CallArgs.Clone()
	return fc
}

// ScopedFuncSigTarget records an OpFuncAddr or OpMakeClosure whose only use in
// the enclosing function is as argument ParamIdx of a direct call to Callee
// (or, when ViaFactoryRet is true, of an indirect call to the closure returned
// by Callee). IPA promotes it into the global SigKey indirect-call partition
// only if the target may escape ParamIdx.
type ScopedFuncSigTarget struct {
	SigKey        string
	TargetSym     string
	Callee        string
	ParamIdx      uint8
	ViaFactoryRet bool
}

// ImmutableGlobalKind classifies an unexported package-level func or interface
// variable's defining-package initialization binding.
type ImmutableGlobalKind uint8

const (
	ImmutableGlobalNil           ImmutableGlobalKind = 0 // Zero-initialized (or stored nil in init)
	ImmutableGlobalFunc          ImmutableGlobalKind = 1 // Stored StaticSym (OpFuncAddr / OpMakeClosure) in init
	ImmutableGlobalFactory       ImmutableGlobalKind = 2 // Stored OpCall(FactoryEdge) in init (e.g. sync.OnceFunc)
	ImmutableGlobalIfaceConcrete ImmutableGlobalKind = 3 // Stored concrete OpMakeIface recv (in StaticSym) in init
	ImmutableGlobalFuncSet       ImmutableGlobalKind = 4 // Static array/slice of func values in StaticSyms
)

// ImmutableGlobalBinding records a candidate immutable binding for a
// package-level global (or global struct field "pkg.Var#fieldIdx") defined in
// RawSummary.PkgPath. IPA activates the binding only when no reachable
// function in any package unsafely writes or escapes the global.
type ImmutableGlobalBinding struct {
	Sym         string
	Kind        ImmutableGlobalKind
	IsIface     bool
	StaticSym   string
	StaticSyms  []string
	FactoryEdge ParamCallEdge
}

// Clone returns a deep copy of b.
func (b ImmutableGlobalBinding) Clone() ImmutableGlobalBinding {
	b.StaticSyms = slices.Clone(b.StaticSyms)
	b.FactoryEdge = b.FactoryEdge.Clone()
	return b
}

// GlobalFuncCall records an OpCallIndirect(OpLoad(OpGlobalAddr(GlobalSym))) site
// on an unexported package-level function variable (possibly defined in another
// package and accessed from a generic instantiation).
type GlobalFuncCall struct {
	GlobalSym string
	SigKey    string
	CallArgs  ParamCallEdge
}

// Clone returns a deep copy of c.
func (c GlobalFuncCall) Clone() GlobalFuncCall {
	c.CallArgs = c.CallArgs.Clone()
	return c
}

// GlobalIfaceCall records an OpIfaceCall on a receiver loaded from an unexported
// package-level interface variable (when SlotKey has no other plain calls).
type GlobalIfaceCall struct {
	GlobalSym string
	SlotKey   string
}

// MakeFuncGeneralBit marks a direct call to reflect.MakeFunc whose first
// argument is not a statically recognized realRType.In(constK) expression.
// Bits 0..62 of FuncSummary.MakeFuncInParamMask record observed constant
// parameter indices k passed to realRType.In(k).
const MakeFuncGeneralBit uint64 = 1 << 63

// FuncTypeMeta records the canonical Go function signature (CanonicalFuncSigKey)
// and any function-typed parameter signatures of one Go function type node
// (named or unnamed) present in a package's type graph.
type FuncTypeMeta struct {
	TypeKey   string     // CanonicalTypeKey of this func type
	SigKey    string     // CanonicalFuncSigKey of this func type
	ParamSigs []ParamSig // Non-variadic parameters of Kind == TypeFunc
}

// Clone returns a deep copy of m.
func (m FuncTypeMeta) Clone() FuncTypeMeta {
	m.ParamSigs = slices.Clone(m.ParamSigs)
	return m
}

// MethodFuncSig records the canonical Go function signatures of one exported
// concrete method (or embedded-interface promoted method when TargetSym == "")
// so IPA can scope reflect.MakeFunc and (*reflect.rtype).Method precisely over
// reflect-visible types.
type MethodFuncSig struct {
	Receiver     string     // CanonicalTypeKey of receiver type (Param(0))
	NoRecvSigKey string     // CanonicalFuncSigKey of receiverless method type (Value.Method(i).Type())
	RecvSigKey   string     // CanonicalFuncSigKey of receiver-prepended method type (Type.Method(i).Type)
	RecvFuncSig  string     // Non-empty iff Receiver has Kind == TypeFunc (CanonicalFuncSigKey of Receiver)
	TargetSym    string     // Concrete exported method symbol (empty for embedded-interface dynamic methods)
	ParamSigs    []ParamSig // Receiverless non-variadic parameters of Kind == TypeFunc
}

// Clone returns a deep copy of m.
func (m MethodFuncSig) Clone() MethodFuncSig {
	m.ParamSigs = slices.Clone(m.ParamSigs)
	return m
}

// NonNilCallArgs records direct call-site argument positions proven locally
// non-nil across every OpCall to Callee inside a caller, allowing IPA to
// suppress callee LocalNilPanicParamMask propagation when all nil-checked
// parameters are guaranteed non-nil at every call site.
type NonNilCallArgs struct {
	Callee        string
	NonNilArgMask uint64
}

// FuncSummary captures local per-function facts needed by pure-metadata IPA.
type FuncSummary struct {
	ReachUses
	Sym                          string
	MethodSlotKey                string                // Signature-qualified method key (MethodSlotKey) for defined concrete methods
	DataRefs                     []string              // Referenced global, method-table and address-taken symbols
	DirectCalls                  []string              // Direct static call targets
	IfaceCallSlots               []string              // Canonical interface slot keys invoked dynamically
	IfaceMethodNames             []string              // Canonical interface method keys from calls, type asserts, and conversions
	BoxedImpls                   []IfaceImpl           // Concrete types boxed into interfaces inside this function
	BoxedTypeRoots               []uint32              // Root indices into RawSummary.BoxedTypeNodes for boxed concrete types
	BoxedTypes                   []string              // Canonical keys of concrete types boxed via OpMakeIface
	TypeAssertTypes              []string              // Canonical keys of concrete comma-ok OpTypeAssert targets
	FuncValSigs                  []FuncSigTarget       // Escaping address-taken functions and closures keyed by canonical signature
	ScopedFuncValSigs            []ScopedFuncSigTarget // Func values only passed to a single direct callee param (promoted iff callee escapes param)
	IndirectCallSigs             []string              // Canonical Go function signatures invoked via typed OpCallIndirect
	ParamCallMask                uint64                // Bit k: function directly invokes OpParam(k) via OpCallIndirect/OpDeferPush
	ParamCallSigs                []ParamSig            // Canonical signatures for ParamCallMask bits
	ParamIfaceCalls              []ParamIfaceCall      // OpIfaceCall invocations directly on interface-typed OpParam(k)
	ParamCallEdges               []ParamCallEdge       // Direct call sites passing function-typed or interface-typed arguments
	ParamInvokeEdges             []ParamInvokeEdge     // OpCallIndirect(OpParam(k), args...) sites for 2nd-order callback analysis
	ParamInvokeIncompleteMask    uint64                // Bit k: OpParam(k) has an invocation without full CallArgs (e.g. OpDeferPush)
	FactoryClosureSym            string                // Single closure symbol returned by a closure factory (e.g. sync.OnceFunc$func1)
	FactoryClosureParamMask      uint64                // Factory params captured and invoked as callbacks by FactoryClosureSym
	FactoryClosureCalls          []FactoryCallSite     // Invocations of closures returned by direct calls or immutable package-global func vars
	FactoryOwnerSym              string                // Enclosing closure factory symbol for a factory-owned closure body
	FactoryOwnerParamMask        uint64                // Owner factory params invoked as callbacks inside this closure body
	WrittenUnexportedGlobals     []string              // Package globals written or address-escaped by this function
	GlobalFuncCalls              []GlobalFuncCall      // OpCallIndirect sites loaded from package func/slice/array globals
	GlobalIfaceCalls             []GlobalIfaceCall     // OpIfaceCall sites loaded from package interface globals
	FieldFuncCalls               []FieldFuncCall       // OpCallIndirect sites loaded from named struct func fields
	FuncSlotStores               []FuncSlotStore       // Closed stores into tracked global/slice/struct func slots
	OpenStructFuncFields         []string              // Named struct func fields ("N(\"pkg.S\")#idx") written/escaped openly
	GlobalAddrCallEdges          []GlobalAddrCallEdge  // Non-escaping &Global passes to direct callees (for struct-field immutability)
	MakeFuncInParamMask          uint64                // Bits 0..62: reflect.MakeFunc(realRType.In(k), ...); bit 63: general MakeFunc call
	HasIndirectCall              bool                  // Invokes an unknown/untyped function value or raw code ptr; conservatively forces MaySafepoint & MaySuspend
	LocalSuspend                 bool                  // Contains direct suspend site (chan/select/park/yield)
	LocalSafepoint               bool                  // Contains direct GC safepoint (heap alloc, blocking C call, safepoint poll)
	LocalMayPanic                bool                  // Function body can locally initiate a Go panic / runtime unwind
	LocalMayNilFault             bool                  // Non-runtime, non-defer body may emit an implicit HW nil-check fault
	LocalRecover                 bool                  // Function body directly executes OpRecover / runtime.gorecover
	LocalBareRecover             bool                  // Function directly executes OpRecover / gorecover* or pushes a recover-only defer thunk
	HasDefer                     bool                  // Function body contains OpDeferPush or OpDeferRun
	DeferOnlyDirectCalls         []string              // Subset of DirectCalls invoked solely via non-recover-thunk OpDeferPush
	DeferOnlyIndirectSigs        []string              // Subset of IndirectCallSigs invoked solely via OpDeferPush
	DeferOnlyParamMask           uint64                // Bits of ParamCallMask invoked solely via OpDeferPush
	DeferOnlyHasIndirectCall     bool                  // True when HasIndirectCall originates solely from OpDeferPush
	LocalNilPanicParamMask       uint64                // Bit k: function has an unchecked OpNilCheck directly on OpParam(k)
	NonNilDirectCalls            []NonNilCallArgs      // Direct callees with argument masks proven non-nil at every call site
	LocalAlloc                   bool                  // Function body directly allocates on the Go heap (distinct from startup RuntimeInit UsesAlloc)
	HasLoop                      bool                  // Contains a CFG cycle
	LoopsNoSuspend               bool                  // Every loop in this function is small-bounded or eligible for non-suspending STW+step polling
	LoopsNoSuspendIfNoAtomicCall bool                  // Non-elided loops are non-suspending provided exit-controlling calls do not transitively use atomics
	LoopExitDynamic              bool                  // Under LoopsNoSuspendIfNoAtomicCall, a loop exit depends on a dynamic/interface/indirect/foreign call
	LoopExitDirectCalls          []string              // Direct calls controlling loop exits under LoopsNoSuspendIfNoAtomicCall
	LoopExitParamMask            uint64                // Bit k: under LoopsNoSuspendIfNoAtomicCall, loop exit invokes OpParam(k)
	HasAtomicOp                  bool                  // Directly executes OpAtomic or calls sync/atomic / internal/runtime/atomic
	SuppressLoopPreempt          bool                  // Loop preemption suppressed (//go:nosplit, //go:nowritebarrier*, //go:systemstack, or runtime pkg)
	IsNoSplit                    bool                  // //go:nosplit function (prohibits coroutine suspension outside contracted runtime leaf initiators)
	IsNoRace                     bool                  // //go:norace function (omits LLVM ThreadSanitizer instrumentation)
	ParamCount                   uint8                 // Signature parameter count (capped at 255) for exact escape attribute checks
	IsRoot                       bool                  // Entrypoint / init / exported symbol / runtime bridge
	IsDecl                       bool                  // Bodyless external/linkname declaration (overridden by cross-package def in IPA)
	NoInterface                  bool                  // //go:nointerface method omitted from runtime RTTI method tables and itabs
	Escape                       LocalEscape           // Local parameter & closure-env escape masks
	FactoryReturnType            string                // Concrete type returned via interface (e.g. "*sha256.digest")
	InlineCandidate              bool                  // Small body eligible for cross-package inlining
	InlineBodyHash               [32]byte              // Canonical digest of inline candidate body
}

// IsLocallyPureLeaf reports whether f has no local suspend sites, safepoints,
// loops, calls, or panic paths.
func (f FuncSummary) IsLocallyPureLeaf() bool {
	return !f.LocalSuspend && !f.LocalSafepoint && !f.HasLoop &&
		!f.HasIndirectCall && len(f.DirectCalls) == 0 && len(f.IfaceCallSlots) == 0 &&
		len(f.IndirectCallSigs) == 0 && f.ParamCallMask == 0 && len(f.ParamIfaceCalls) == 0 &&
		len(f.FactoryClosureCalls) == 0 && f.FactoryOwnerParamMask == 0 &&
		len(f.GlobalFuncCalls) == 0 && len(f.GlobalIfaceCalls) == 0 &&
		len(f.FieldFuncCalls) == 0 &&
		f.RuntimeInit&UsesPanic == 0
}

// Clone returns a deep copy of f.
func (f FuncSummary) Clone() FuncSummary {
	f.DataRefs = slices.Clone(f.DataRefs)
	f.DirectCalls = slices.Clone(f.DirectCalls)
	f.IfaceCallSlots = slices.Clone(f.IfaceCallSlots)
	f.IfaceMethodNames = slices.Clone(f.IfaceMethodNames)
	f.BoxedImpls = slices.Clone(f.BoxedImpls)
	f.BoxedTypeRoots = slices.Clone(f.BoxedTypeRoots)
	f.BoxedTypes = slices.Clone(f.BoxedTypes)
	f.TypeAssertTypes = slices.Clone(f.TypeAssertTypes)
	f.FuncValSigs = slices.Clone(f.FuncValSigs)
	f.ScopedFuncValSigs = slices.Clone(f.ScopedFuncValSigs)
	f.IndirectCallSigs = slices.Clone(f.IndirectCallSigs)
	f.ParamCallSigs = slices.Clone(f.ParamCallSigs)
	f.ParamIfaceCalls = slices.Clone(f.ParamIfaceCalls)
	if len(f.ParamCallEdges) > 0 {
		edges := make([]ParamCallEdge, len(f.ParamCallEdges))
		for i, e := range f.ParamCallEdges {
			edges[i] = e.Clone()
		}
		f.ParamCallEdges = edges
	}
	if len(f.ParamInvokeEdges) > 0 {
		edges := make([]ParamInvokeEdge, len(f.ParamInvokeEdges))
		for i, e := range f.ParamInvokeEdges {
			edges[i] = e.Clone()
		}
		f.ParamInvokeEdges = edges
	}
	if len(f.FactoryClosureCalls) > 0 {
		edges := make([]FactoryCallSite, len(f.FactoryClosureCalls))
		for i, e := range f.FactoryClosureCalls {
			edges[i] = e.Clone()
		}
		f.FactoryClosureCalls = edges
	}
	f.WrittenUnexportedGlobals = slices.Clone(f.WrittenUnexportedGlobals)
	if len(f.GlobalFuncCalls) > 0 {
		calls := make([]GlobalFuncCall, len(f.GlobalFuncCalls))
		for i, c := range f.GlobalFuncCalls {
			calls[i] = c.Clone()
		}
		f.GlobalFuncCalls = calls
	}
	f.GlobalIfaceCalls = slices.Clone(f.GlobalIfaceCalls)
	if len(f.FieldFuncCalls) > 0 {
		calls := make([]FieldFuncCall, len(f.FieldFuncCalls))
		for i, c := range f.FieldFuncCalls {
			calls[i] = c.Clone()
		}
		f.FieldFuncCalls = calls
	}
	if len(f.FuncSlotStores) > 0 {
		stores := make([]FuncSlotStore, len(f.FuncSlotStores))
		for i, st := range f.FuncSlotStores {
			stores[i] = st.Clone()
		}
		f.FuncSlotStores = stores
	}
	f.OpenStructFuncFields = slices.Clone(f.OpenStructFuncFields)
	f.GlobalAddrCallEdges = slices.Clone(f.GlobalAddrCallEdges)
	f.LoopExitDirectCalls = slices.Clone(f.LoopExitDirectCalls)
	f.DeferOnlyDirectCalls = slices.Clone(f.DeferOnlyDirectCalls)
	f.DeferOnlyIndirectSigs = slices.Clone(f.DeferOnlyIndirectSigs)
	f.NonNilDirectCalls = slices.Clone(f.NonNilDirectCalls)
	f.Escape = f.Escape.Clone()
	return f
}

// IfaceImpl records one concrete type boxed into an interface slot within the package.
// When EmbeddedSlot is non-empty (and ConcreteMethod is empty), Receiver promotes
// SlotKey from an embedded interface whose canonical slot key is EmbeddedSlot.
type IfaceImpl struct {
	SlotKey        string // Canonical structural interface method slot key
	ConcreteMethod string // Concrete implementing method symbol (empty for embedded-interface delegation)
	Receiver       string // Optional canonical concrete boxed receiver type name
	EmbeddedSlot   string // Optional embedded interface method slot delegated by Receiver
}

// MethodTypeEdge records the non-receiver parameter and result canonical type
// keys of one defined concrete method so IPA can propagate reflect-visibility
// across method signatures whenever that method's metadata is observable.
type MethodTypeEdge struct {
	Receiver  string
	MethodKey string
	Types     []string
}

// RawSummary is the frozen, cacheable L2 per-package IPA metadata produced by goir.
type RawSummary struct {
	PkgPath            string
	Hash               [32]byte
	Reach              *ReachSummary
	Funcs              []FuncSummary
	BoxedImpls         []IfaceImpl              // Concrete types converted to interfaces in this package
	BoxedTypeNodes     []BoxedTypeNode          // Deduplicated per-type boxed implementation graph referenced by FuncSummary.BoxedTypeRoots
	HasFuncBoxedImpls  bool                     // True when per-function boxed implementations are populated for RTA
	IfaceMethodSets    map[string][]string      // Qualified multi-method OpIfaceCall slot key -> sorted required bare slot keys
	TypeChildren       map[string][]string      // Canonical type key -> sorted direct structural child type keys
	EmbeddedFields     map[string][]string      // Canonical struct type key -> sorted embedded field canonical type keys
	MethodTypeChildren []MethodTypeEdge         // Defined concrete method signature param/result type edges
	FuncTypes          []FuncTypeMeta           // Canonical signature and func-param metadata for func types in the type graph
	ExportedMethodSigs []MethodFuncSig          // Canonical signature metadata for exported concrete methods in this package
	StructTypes        []string                 // Canonical keys of named field-bearing structs in this package
	TypelinkLeafTypes  []string                 // Canonical keys of non-basic typelink leaf types (named + non-empty unnamed iface)
	ImmutableGlobals   []ImmutableGlobalBinding // Candidate immutable package func/iface/slice/struct-field globals defined in this package
	StructFuncFields   []StructFuncFieldMeta    // Named struct func-field visibility and static initializers in this package
	HasTypelinks       bool                     // True when package contains at least one complete data type descriptor
	HasCCallback       bool                     // True if package exports C->Go callbacks
}

// Clone returns a deep copy of s (or nil if s is nil).
func (s *RawSummary) Clone() *RawSummary {
	if s == nil {
		return nil
	}
	var ims map[string][]string
	if len(s.IfaceMethodSets) > 0 {
		ims = make(map[string][]string, len(s.IfaceMethodSets))
		for k, v := range s.IfaceMethodSets {
			ims[k] = slices.Clone(v)
		}
	}
	var tc map[string][]string
	if len(s.TypeChildren) > 0 {
		tc = make(map[string][]string, len(s.TypeChildren))
		for k, v := range s.TypeChildren {
			tc[k] = slices.Clone(v)
		}
	}
	var ef map[string][]string
	if len(s.EmbeddedFields) > 0 {
		ef = make(map[string][]string, len(s.EmbeddedFields))
		for k, v := range s.EmbeddedFields {
			ef[k] = slices.Clone(v)
		}
	}
	var mtc []MethodTypeEdge
	if len(s.MethodTypeChildren) > 0 {
		mtc = make([]MethodTypeEdge, len(s.MethodTypeChildren))
		for i, e := range s.MethodTypeChildren {
			mtc[i] = MethodTypeEdge{
				Receiver:  e.Receiver,
				MethodKey: e.MethodKey,
				Types:     slices.Clone(e.Types),
			}
		}
	}
	var funcTypes []FuncTypeMeta
	if len(s.FuncTypes) > 0 {
		funcTypes = make([]FuncTypeMeta, len(s.FuncTypes))
		for i, ft := range s.FuncTypes {
			funcTypes[i] = ft.Clone()
		}
	}
	var expMethods []MethodFuncSig
	if len(s.ExportedMethodSigs) > 0 {
		expMethods = make([]MethodFuncSig, len(s.ExportedMethodSigs))
		for i, em := range s.ExportedMethodSigs {
			expMethods[i] = em.Clone()
		}
	}
	var immGlobs []ImmutableGlobalBinding
	if len(s.ImmutableGlobals) > 0 {
		immGlobs = make([]ImmutableGlobalBinding, len(s.ImmutableGlobals))
		for i, b := range s.ImmutableGlobals {
			immGlobs[i] = b.Clone()
		}
	}
	var structFuncFields []StructFuncFieldMeta
	if len(s.StructFuncFields) > 0 {
		structFuncFields = make([]StructFuncFieldMeta, len(s.StructFuncFields))
		for i, sf := range s.StructFuncFields {
			structFuncFields[i] = sf.Clone()
		}
	}
	var boxedNodes []BoxedTypeNode
	if len(s.BoxedTypeNodes) > 0 {
		boxedNodes = make([]BoxedTypeNode, len(s.BoxedTypeNodes))
		for i, bn := range s.BoxedTypeNodes {
			boxedNodes[i] = bn.Clone()
		}
	}
	cp := &RawSummary{
		PkgPath:            s.PkgPath,
		Hash:               s.Hash,
		Reach:              s.Reach.Clone(),
		Funcs:              make([]FuncSummary, len(s.Funcs)),
		BoxedImpls:         slices.Clone(s.BoxedImpls),
		BoxedTypeNodes:     boxedNodes,
		HasFuncBoxedImpls:  s.HasFuncBoxedImpls,
		IfaceMethodSets:    ims,
		TypeChildren:       tc,
		EmbeddedFields:     ef,
		MethodTypeChildren: mtc,
		FuncTypes:          funcTypes,
		ExportedMethodSigs: expMethods,
		StructTypes:        slices.Clone(s.StructTypes),
		TypelinkLeafTypes:  slices.Clone(s.TypelinkLeafTypes),
		ImmutableGlobals:   immGlobs,
		StructFuncFields:   structFuncFields,
		HasTypelinks:       s.HasTypelinks,
		HasCCallback:       s.HasCCallback,
	}
	for i := range s.Funcs {
		cp.Funcs[i] = s.Funcs[i].Clone()
	}
	return cp
}

// Func returns a defensive copy of the FuncSummary for sym, if present.
func (s *RawSummary) Func(sym string) (FuncSummary, bool) {
	if s == nil {
		return FuncSummary{}, false
	}
	for i := range s.Funcs {
		if s.Funcs[i].Sym == sym {
			return s.Funcs[i].Clone(), true
		}
	}
	return FuncSummary{}, false
}
