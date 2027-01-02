// Package ipa implements Stage 3 pure-metadata whole-program fixed-point
// analysis over []*goir.RawSummary with zero IR mutation, producing a frozen
// read-only ProgramFacts snapshot for Stage 4-6 Early-Cutoff caching.
//
// Cache Soundness Contract (SliceHash):
//   - Stage 1 (L1 ExportData) and Stage 2 (Canonical goir + L2 RawSummary) are
//     program-independent and 100% shared across all binaries/tests (e.g. a.test & b.test).
//   - Stage 4-7 outputs (Opt goir, Coro goir, lir.CGU, .o/.bc) depend on closed-world
//     assumptions and are keyed by ProgramFacts.SliceHash(pkgPath), which hashes EVERY
//     whole-program fact consumed when compiling pkgPath:
//     1. Each IfaceSlotFacts (and its devirtualized mono/bi target FuncFacts) for
//     every IfaceCallSlots entry invoked directly or via inlined callees;
//     2. Each callee FuncFacts (MaySuspend, MaySafepoint, IsPureLeaf, Escape),
//     InlineBodyHash (for InlineCandidate callees, closed transitively over their
//     own DirectCalls/IfaceCallSlots), and FactoryMethod targets;
//     3. Each own function's resolved FuncFacts (Reachable, MaySuspend, MaySafepoint, IsPureLeaf);
//     4. Package initialization and retention decisions, NeedsAllMethodTables,
//     HasCCallback and buildConfigSalt. Runtime startup flags belong to the
//     configuration of the CGU that emits entry startup.
package ipa

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/goir"
)

// EscapeSummary captures escape, read-only, and per-return-slot aliasing facts
// published by Stage 3 IPA for a function (normalized from its Stage 2
// goir.LocalEscape summary) or a closed-world interface method slot (computed
// as the sound lattice meet across all live concrete implementations of that
// slot). Stage 4 escape analysis applies these summaries against SSA call-site
// arguments.
//
// Its zero value (known == false) represents a missing, unreachable, or
// unresolved summary (such as an unindexed external callee, a pruned function,
// or an open-world / shared-stdlib interface slot) and answers every query
// conservatively: every parameter and closure-env field escapes, may be
// mutated, lacks exact return-slot precision, and may alias any non-negative
// return slot. Summaries constructed from a real goir.LocalEscape via
// escapeSummaryFromLocal set known == true.
type EscapeSummary struct {
	known                  bool
	noEscapeParamMask      uint64
	readOnlyParamMask      uint64
	retAliasParamMask      uint64
	retSlotParamMasks      []uint64
	envFieldNoEscapeMask   uint64
	contentEscapeParamMask uint64
}

func escapeSummaryFromLocal(e goir.LocalEscape) EscapeSummary {
	end := len(e.RetSlotParamMasks)
	for end > 0 && e.RetSlotParamMasks[end-1] == 0 {
		end--
	}
	var slots []uint64
	if end > 0 {
		slots = slices.Clone(e.RetSlotParamMasks[:end])
	}
	return EscapeSummary{
		known:                  true,
		noEscapeParamMask:      e.NoEscapeParamMask,
		readOnlyParamMask:      e.ReadOnlyParamMask,
		retAliasParamMask:      e.RetAliasParamMask,
		retSlotParamMasks:      slots,
		envFieldNoEscapeMask:   e.EnvFieldNoEscapeMask,
		contentEscapeParamMask: e.ContentEscapeParamMask & e.NoEscapeParamMask,
	}
}

// Known reports whether e came from an analyzed summary rather than the
// conservative missing-summary fallback.
func (e EscapeSummary) Known() bool { return e.known }

// ToLocalEscape converts an analyzed EscapeSummary back into a goir.LocalEscape
// representation for intra-package escape queries in Stage 4 optimization passes.
func (e EscapeSummary) ToLocalEscape() goir.LocalEscape {
	if !e.known {
		return goir.LocalEscape{}
	}
	return goir.LocalEscape{
		NoEscapeParamMask:      e.noEscapeParamMask,
		ContentEscapeParamMask: e.contentEscapeParamMask,
		ReadOnlyParamMask:      e.readOnlyParamMask,
		RetAliasParamMask:      e.retAliasParamMask,
		RetSlotParamMasks:      slices.Clone(e.retSlotParamMasks),
		EnvFieldNoEscapeMask:   e.envFieldNoEscapeMask,
	}
}

func (e EscapeSummary) ParamEscapes(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return true
	}
	return e.noEscapeParamMask&(1<<idx) == 0
}
func (e EscapeSummary) ParamContentEscapes(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return true
	}
	return e.noEscapeParamMask&(1<<idx) == 0 || e.contentEscapeParamMask&(1<<idx) != 0
}
func (e EscapeSummary) ParamReadOnly(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return false
	}
	return e.readOnlyParamMask&(1<<idx) != 0
}
func (e EscapeSummary) ParamAliasesReturn(idx int) bool {
	if idx < 0 {
		return false
	}
	if !e.known || idx >= 64 {
		return true
	}
	if e.retAliasParamMask&(1<<idx) != 0 {
		return true
	}
	bit := uint64(1) << idx
	for _, m := range e.retSlotParamMasks {
		if m&bit != 0 {
			return true
		}
	}
	return false
}

// HasExactReturnSlots reports whether per-return-slot aliasing precision is
// available for paramIdx. It returns false when the summary is missing
// (!e.known), when paramIdx is outside the 64-parameter bitmask range, or when
// coarse RetAliasParamMask marks paramIdx as aliasing a return value without
// any corresponding per-slot bit in RetSlotParamMasks (in which case
// ParamAliasesReturnSlot conservatively returns true for every non-negative
// retSlot).
func (e EscapeSummary) HasExactReturnSlots(paramIdx int) bool {
	if !e.known || paramIdx < 0 || paramIdx >= 64 {
		return false
	}
	bit := uint64(1) << paramIdx
	if e.retAliasParamMask&bit == 0 {
		return true
	}
	for _, m := range e.retSlotParamMasks {
		if m&bit != 0 {
			return true
		}
	}
	return false
}

// ParamAliasesReturnSlot reports whether paramIdx may alias return slot
// retSlot. When the summary is missing (!e.known), paramIdx >= 64, or coarse
// RetAliasParamMask marks paramIdx without exact per-slot bits in
// RetSlotParamMasks (HasExactReturnSlots(paramIdx) == false), it conservatively
// returns true for every non-negative retSlot so callers never drop escaping
// pointers from missing or coarse summaries.
func (e EscapeSummary) ParamAliasesReturnSlot(paramIdx, retSlot int) bool {
	if paramIdx < 0 || retSlot < 0 {
		return false
	}
	if !e.known || paramIdx >= 64 {
		return true
	}
	bit := uint64(1) << paramIdx
	if !e.HasExactReturnSlots(paramIdx) {
		return e.retAliasParamMask&bit != 0
	}
	if retSlot >= len(e.retSlotParamMasks) {
		return false
	}
	return e.retSlotParamMasks[retSlot]&bit != 0
}
func (e EscapeSummary) EnvFieldEscapes(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return true
	}
	return e.envFieldNoEscapeMask&(1<<idx) == 0
}

// FuncFacts is the frozen, read-only IPA view of one function symbol.
type FuncFacts struct {
	reachable         bool
	maySuspend        bool
	maySafepoint      bool
	mayPanic          bool
	mayNilFault       bool
	mayRecover        bool
	mayBareRecover    bool
	deferBareRecover  bool
	mayAlloc          bool
	noNormalSafepoint bool
	baseMaySuspend    bool   // MaySuspend excluding calls to own callback parameters (paramSuspendMask)
	pkgInternal       bool   // Reachable defined non-method/non-root/non-inline-candidate with zero external refs
	paramCount        uint8  // Signature parameter count (capped at 255)
	paramSuspendMask  uint64 // Bitmask of function-typed parameters whose invocation can cause suspension
	escape            EscapeSummary
}

func (f FuncFacts) Reachable() bool          { return f.reachable }
func (f FuncFacts) MaySuspend() bool         { return f.maySuspend }
func (f FuncFacts) MaySafepoint() bool       { return f.maySafepoint }
func (f FuncFacts) MayPanic() bool           { return f.mayPanic }
func (f FuncFacts) MayNilFault() bool        { return f.mayNilFault }
func (f FuncFacts) MayRecover() bool         { return f.mayRecover }
func (f FuncFacts) MayBareRecover() bool     { return f.mayBareRecover }
func (f FuncFacts) DeferBareRecover() bool   { return f.deferBareRecover }
func (f FuncFacts) NeedsEHCallDepth() bool   { return f.mayBareRecover || f.deferBareRecover }
func (f FuncFacts) MayAlloc() bool           { return f.mayAlloc }
func (f FuncFacts) IsPureLeaf() bool         { return f.noNormalSafepoint }
func (f FuncFacts) BaseMaySuspend() bool     { return f.baseMaySuspend }
func (f FuncFacts) PkgInternal() bool        { return f.pkgInternal }
func (f FuncFacts) ParamCount() int          { return int(f.paramCount) }
func (f FuncFacts) ParamSuspendMask() uint64 { return f.paramSuspendMask }
func (f FuncFacts) Escape() EscapeSummary    { return f.escape }

// IfaceSlotFacts is the frozen closed-world RTA/WPD view of one interface method slot.
// Zero value conservatively reports MaySuspend(), MaySafepoint(), MayPanic(),
// and MayRecover() == true for open-world, shared-stdlib, or unindexed slots.
type IfaceSlotFacts struct {
	monoTarget    string
	biTargets     [2]string
	hasBi         bool
	noSuspend     bool
	noSafepoint   bool
	noPanic       bool
	noRecover     bool
	noBareRecover bool
	escape        EscapeSummary
}

func (s IfaceSlotFacts) MonomorphicTarget() (string, bool)   { return s.monoTarget, s.monoTarget != "" }
func (s IfaceSlotFacts) BimorphicTargets() ([2]string, bool) { return s.biTargets, s.hasBi }
func (s IfaceSlotFacts) MaySuspend() bool                    { return !s.noSuspend }
func (s IfaceSlotFacts) MaySafepoint() bool                  { return !s.noSafepoint }
func (s IfaceSlotFacts) MayPanic() bool                      { return !s.noPanic }
func (s IfaceSlotFacts) MayRecover() bool                    { return !s.noRecover }
func (s IfaceSlotFacts) MayBareRecover() bool                { return !s.noBareRecover }
func (s IfaceSlotFacts) Escape() EscapeSummary               { return s.escape }

// FactoryKey uniquely identifies one (factory callee, interface method slot) devirtualization edge
// without runtime string concatenation.
type FactoryKey struct {
	CallSym string
	SlotKey string
}

type factorySlotEdge struct {
	slot   string
	target string
}

type factoryCallEdge struct {
	call   string
	target string
}

// ParamIfaceSlotFact publishes one parametric interface-receiver slot
// requirement for a pure parametric function (!BaseMaySuspend && ParamSuspendMask != 0)
// so ipa.ValueMaySuspend evaluates call-site arguments identically to IPA.
type ParamIfaceSlotFact struct {
	ParamIdx      uint8
	FieldIdxPlus1 uint16
	ViaTypeAssert bool
	ViaSliceElem  bool
	SlotKey       string
}

// ProgramFacts is the FROZEN, READ-ONLY output of Stage 3 whole-program IPA.
type ProgramFacts struct {
	packages            map[string]PkgFacts
	caps                ProgramCaps
	funcs               map[string]FuncFacts
	ifaceSlots          map[string]IfaceSlotFacts
	funcSigNoSuspend    map[string]bool // Closed-world canonical Go func signatures proven non-suspending
	funcSigNoPanic      map[string]bool // Closed-world canonical Go func signatures proven non-panicking
	paramIfaceSlots     map[string][]ParamIfaceSlotFact
	paramFuncFields     map[string][]ParamFuncFieldFact
	globalFuncTargets   map[string][]string
	slotSuspRecvs       map[string][]string
	slotSafeRecvs       map[string][]string
	factoryClosures     map[string]string
	paramPureInvoke     map[string]uint64
	liveMethodNames     []string // Sorted reachable interface method keys when !caps.NeedsAllMethodTables()
	liveMethodNamesHash [32]byte // Canonical digest of liveMethodNames for SliceHash invalidation
	factoryMethods      map[FactoryKey]string
	factoryIdxOnce      sync.Once
	factoryByCall       map[string][]factorySlotEdge
	factoryBySlot       map[string][]factoryCallEdge // Pre-sorted by call for deterministic hashing
	inlineSummaries     map[string]goir.FuncSummary  // Frozen summaries for InlineCandidate callees (transitive inline closure)
	pkgSliceHash        map[string][32]byte
	hasCCallback        bool
	hasPanicOnFault     bool
	usesMemProfile      bool
	usesNumCgoCall      bool
	loopPreemptActive   bool            // True when cooperative loop-backedge preemption is enabled for this program
	closedTypeDomain    bool            // True when Analyze proved closed-world interface/reflect type visibility
	visibleTypes        map[string]bool // Whole-program reflect-visible / interface-domain canonical type keys

	detailOnce              sync.Once
	detailRaw               []byte
	detailRawLen            int64
	hasLazyDetails          bool
	detailDecoded           atomic.Bool
	summaryQuickFlagsSet    bool
	reflectCallReflectReach bool
	reflectCallMethodReach  bool
	mainMaySuspend          bool
}

func (p *ProgramFacts) ensureDetails() {
	if p == nil || !p.hasLazyDetails || p.detailDecoded.Load() {
		return
	}
	p.detailOnce.Do(func() {
		_ = p.decodeDetails()
	})
}

// unknownFuncFacts is the conservative fallback returned for any symbol
// missing from ProgramFacts.funcs (such as unindexed external functions or
// unresolved targets). Func(sym), propagateDirectCalls, and ComputeSliceHash
// all share this fallback so call-site queries, transitive propagation, and
// cache keys agree on every unknown callee.
var unknownFuncFacts = FuncFacts{
	maySuspend:     true,
	maySafepoint:   true,
	mayPanic:       true,
	mayNilFault:    true,
	mayRecover:     true,
	mayBareRecover: true,
	mayAlloc:       true,
	baseMaySuspend: true,
}

// Func returns the resolved FuncFacts for sym. If p is nil, sym is missing
// from p, or Analyze proved sym unreachable (Reachable() == false), Func
// returns conservative unknownFuncFacts (Reachable=false, MaySuspend=true,
// MaySafepoint=true, IsPureLeaf=false, Escape().Known()==false) so consumers
// never mistake an unknown or pruned function for a pure leaf even if they do
// not inspect Reachable() first. Callers should still check Reachable() to
// distinguish live functions from pruned dead code.
func (p *ProgramFacts) Func(sym string) FuncFacts {
	if p == nil {
		return unknownFuncFacts
	}
	p.ensureDetails()
	if ff, ok := p.funcs[sym]; ok {
		return ff
	}
	return unknownFuncFacts
}

// HasFunc reports whether sym was indexed in ProgramFacts (either reachable or
// pruned unreachable). Returns false when p is nil or sym was synthesized after
// Stage 2 (or omitted from partial test facts).
func (p *ProgramFacts) HasFunc(sym string) bool {
	if p == nil {
		return false
	}
	p.ensureDetails()
	_, ok := p.funcs[sym]
	return ok
}

// FuncSyms returns the sorted list of all function symbols indexed in p.
func (p *ProgramFacts) FuncSyms() []string {
	if p == nil {
		return nil
	}
	p.ensureDetails()
	if len(p.funcs) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.funcs))
	for sym := range p.funcs {
		out = append(out, sym)
	}
	slices.Sort(out)
	return out
}
func (p *ProgramFacts) IfaceSlot(slotKey string) IfaceSlotFacts {
	if p == nil {
		return IfaceSlotFacts{}
	}
	p.ensureDetails()
	return p.ifaceSlots[slotKey]
}
func (p *ProgramFacts) HasCCallback() bool                { return p.hasCCallback }
func (p *ProgramFacts) HasPanicOnFault() bool             { return p != nil && p.hasPanicOnFault }
func (p *ProgramFacts) UsesMemProfile() bool              { return p == nil || p.usesMemProfile }
func (p *ProgramFacts) UsesNumCgoCall() bool              { return p != nil && p.usesNumCgoCall }
func (p *ProgramFacts) LoopPreemptActive() bool           { return p != nil && p.loopPreemptActive }
func (p *ProgramFacts) SliceHash(pkgPath string) [32]byte { return p.pkgSliceHash[pkgPath] }
func (p *ProgramFacts) ClosedTypeDomain() bool            { return p != nil && p.closedTypeDomain }

// ReflectAsmReachable reports whether reflect.callReflect and reflect.callMethod
// are reachable, serving directly from compact summary metadata on lazy-decoded
// cached plans without unpacking per-function detail tables.
func (p *ProgramFacts) ReflectAsmReachable() (callReflect, callMethod bool) {
	if p == nil {
		return false, false
	}
	if p.summaryQuickFlagsSet {
		return p.reflectCallReflectReach, p.reflectCallMethodReach
	}
	return p.Func("reflect.callReflect").Reachable(), p.Func("reflect.callMethod").Reachable()
}

// EntryMainMaySuspend reports whether the entry main function may suspend,
// serving directly from compact summary metadata on lazy-decoded cached plans
// for standard "main.main" entries without unpacking per-function detail tables.
func (p *ProgramFacts) EntryMainMaySuspend(mainSym string) bool {
	if p == nil {
		return true
	}
	if p.summaryQuickFlagsSet && mainSym == "main.main" {
		return p.mainMaySuspend
	}
	return p.Func(mainSym).MaySuspend()
}
func (p *ProgramFacts) UsesDynamicIfaceMethod() bool {
	return p != nil && (p.caps.UsesDynamicIfaceMethod || p.caps.PluginHostOpenWorld)
}

// UsesDynamicIfaceMethodForPkg reports whether pkgPath must emit dynamic
// itab closure-context propagation before interface calls. Shared stdlib
// packages (KeepAllSafeStd) conservatively return true so a single compiled
// object can be shared across both closed-world test binaries and test
// binaries that register dynamic interface methods (e.g. reflect.MakeFunc).
func (p *ProgramFacts) UsesDynamicIfaceMethodForPkg(pkgPath string) bool {
	return p != nil && (p.UsesDynamicIfaceMethod() || p.IsSharedStdPkg(pkgPath))
}

// CanRejectInterfaceType reports whether a concrete non-interface type with
// canonical key typeKey is provably absent from the program's closed interface
// domain (so comma-ok x.(T) assertions always evaluate to (zero, false)).
// Basic and named types cannot be synthesized by reflect.*Of / New / Addr;
// unnamed composite types additionally require !UsesReflectTypeSynth.
func (p *ProgramFacts) CanRejectInterfaceType(typeKey string) bool {
	if p == nil || typeKey == "" || !p.closedTypeDomain || p.caps.UsesDirectTypeLinks {
		return false
	}
	p.ensureDetails()
	if p.visibleTypes[typeKey] {
		return false
	}
	if goir.IsBasicTypeKey(typeKey) || goir.IsNamedTypeKey(typeKey) {
		return true
	}
	return !p.caps.UsesReflectTypeSynth
}

// CanRejectInterfaceTypeForPkg returns CanRejectInterfaceType(typeKey) guarded
// by shared-stdlib cache policy so KeepAllSafeStd objects stay entry-independent.
func (p *ProgramFacts) CanRejectInterfaceTypeForPkg(pkgPath, typeKey string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return false
	}
	return p.CanRejectInterfaceType(typeKey)
}

// CanDropStructFields reports whether abi.StructType.Fields may be omitted for
// the struct with canonical key typeKey. Structs in the reflect-visible closure
// and any struct under open-world / direct typelinks lookup are always kept.
// Unnamed structs are also retained when reflect.StructOf is reachable.
func (p *ProgramFacts) CanDropStructFields(typeKey string) bool {
	if p == nil || typeKey == "" || !p.closedTypeDomain || p.caps.UsesDirectTypeLinks {
		return false
	}
	p.ensureDetails()
	if p.visibleTypes[typeKey] {
		return false
	}
	if goir.IsNamedTypeKey(typeKey) {
		return true
	}
	return !p.caps.UsesStructOf
}

// CanDropStructFieldsForPkg returns CanDropStructFields(typeKey) guarded by
// shared-stdlib cache policy so KeepAllSafeStd objects stay entry-independent.
func (p *ProgramFacts) CanDropStructFieldsForPkg(pkgPath, typeKey string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return false
	}
	return p.CanDropStructFields(typeKey)
}

// IsReflectVisibleType reports whether typeKey is in the program's transitive
// reflect-visible closure (or conservatively true under open-world / direct
// typelinks mode).
func (p *ProgramFacts) IsReflectVisibleType(typeKey string) bool {
	if p == nil || !p.closedTypeDomain || p.caps.UsesDirectTypeLinks {
		return true
	}
	p.ensureDetails()
	return p.visibleTypes[typeKey]
}

// IsReflectVisibleTypeForPkg returns IsReflectVisibleType(typeKey) guarded by
// shared-stdlib cache policy.
func (p *ProgramFacts) IsReflectVisibleTypeForPkg(pkgPath, typeKey string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return true
	}
	return p.IsReflectVisibleType(typeKey)
}

// NeedsTypeLinksForPkg reports whether pkgPath must emit compiled typelinks
// tables and its $registerTypelinks helper. Shared stdlib packages and
// non-closed-world facts (including NewFactsFromSummaries) return true
// conservatively so cached objects and partial-summary lowering stay sound.
func (p *ProgramFacts) NeedsTypeLinksForPkg(pkgPath string) bool {
	if p == nil || !p.closedTypeDomain || p.IsSharedStdPkg(pkgPath) {
		return true
	}
	return p.caps.NeedsTypeLinks
}

// IsSharedStdPkg reports whether pkgPath is compiled under the shared-stdlib
// cache policy (KeepAllSafeStd). Shared stdlib packages intentionally opt out of
// entry-specific closed-world devirtualization, factory devirtualization,
// exported-interface escape specialization, and method-table pruning themselves,
// allowing one L3 object artifact to be reused across entries whenever all
// consumed direct-callee call facts and other codegen inputs (such as
// HasCCallback and build configuration) match (the normal case when the full
// safe-stdlib dependency closure is listed in KeepAllSafeStd). If a shared
// package calls a non-shared package whose resolved FuncFacts change, or a
// whole-program codegen flag such as HasCCallback changes, ComputeSliceHash
// invalidates that shared package automatically for soundness.
func (p *ProgramFacts) IsSharedStdPkg(pkgPath string) bool {
	return p != nil && p.packages[pkgPath].KeepAllSafeStd
}

// IfaceSlotForPkg returns the interface slot facts permitted when compiling
// pkgPath. For shared stdlib packages (IsSharedStdPkg), returns an empty
// IfaceSlotFacts so Stage 4-6 codegen and ComputeSliceHash consume the exact
// same conservative assumptions across entries.
func (p *ProgramFacts) IfaceSlotForPkg(pkgPath, slotKey string) IfaceSlotFacts {
	if p == nil || p.IsSharedStdPkg(pkgPath) || p.caps.PluginHostOpenWorld {
		return IfaceSlotFacts{}
	}
	p.ensureDetails()
	return p.ifaceSlots[slotKey]
}

// FuncSigMaySuspendForPkg reports whether a typed Go OpCallIndirect with
// canonical signature sigKey inside pkgPath may suspend. Shared stdlib packages,
// open-world hosts, package runtime (which type-puns raw unsafe.Pointer code
// pointers to synthetic ABI signatures in reflectcall/finalizer trampolines),
// and unknown signatures conservatively return true.
func (p *ProgramFacts) FuncSigMaySuspendForPkg(pkgPath, sigKey string) bool {
	if p == nil || sigKey == "" || p.caps.PluginHostOpenWorld || p.IsSharedStdPkg(pkgPath) || pkgPath == "runtime" {
		return true
	}
	p.ensureDetails()
	return !p.funcSigNoSuspend[sigKey]
}

// FuncSigMayPanicForPkg reports whether a typed Go OpCallIndirect with
// canonical signature sigKey inside pkgPath may panic / unwind. Shared stdlib
// packages, open-world hosts, package runtime, and unknown signatures
// conservatively return true.
func (p *ProgramFacts) FuncSigMayPanicForPkg(pkgPath, sigKey string) bool {
	if p == nil || sigKey == "" || p.caps.PluginHostOpenWorld || p.IsSharedStdPkg(pkgPath) || pkgPath == "runtime" {
		return true
	}
	p.ensureDetails()
	return !p.funcSigNoPanic[sigKey]
}

// FactoryMethodForPkg returns the factory-devirtualized target permitted when
// compiling pkgPath (always false for shared stdlib packages).
func (p *ProgramFacts) FactoryMethodForPkg(pkgPath, callSym, slotKey string) (string, bool) {
	if p == nil || p.IsSharedStdPkg(pkgPath) || p.caps.PluginHostOpenWorld {
		return "", false
	}
	return p.FactoryMethod(callSym, slotKey)
}

// MethodMetadataObservableForPkg reports Level 1 IPA reachability: whether
// pkgPath must retain full concrete UncommonType method metadata (Mcount,
// Xcount, Name, Mtyp) so reflect.Type.NumMethod / reflect.Value.NumMethod
// return exact Go counts without retaining uncalled method bodies. Shared
// stdlib packages conservatively return true.
func (p *ProgramFacts) MethodMetadataObservableForPkg(pkgPath string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return true
	}
	return p.caps.MethodMetadataObservable()
}

// MethodBodyCallable reports Level 2 IPA reachability: whether sym's body may
// be invoked directly, via interface dispatch, or via dynamic reflection
// lookup (Method / MethodByName / Methods).
func (p *ProgramFacts) MethodBodyCallable(sym string) bool {
	return p.Func(sym).Reachable()
}

// NeedsAllMethodTablesForPkg reports Level 2 full-table reachability: whether
// pkgPath must retain all concrete method bodies and callable method tables.
// Shared stdlib packages conservatively return true so one cached `.o` works
// for both reflect-using and reflect-free entries.
func (p *ProgramFacts) NeedsAllMethodTablesForPkg(pkgPath string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return true
	}
	return p.caps.NeedsAllMethodTables()
}

// LiveMethodNamesForPkg returns the sorted set of canonical interface method
// keys that pkgPath must retain in UncommonType method tables, or nil when
// pkgPath must retain all method tables (NeedsAllMethodTablesForPkg == true).
// An empty non-nil slice indicates that no interface methods are live and all
// concrete UncommonType tables may be omitted.
func (p *ProgramFacts) LiveMethodNamesForPkg(pkgPath string) []string {
	if p == nil || p.NeedsAllMethodTablesForPkg(pkgPath) {
		return nil
	}
	p.ensureDetails()
	if len(p.liveMethodNames) == 0 {
		return []string{}
	}
	return slices.Clone(p.liveMethodNames)
}

// InlineCandidate returns a cloned FuncSummary for sym if and only if Stage 3
// IPA recorded sym as an inline candidate in the exact candidate table hashed
// by ComputeSliceHash. Cross-package inlining MUST consult InlineCandidate so
// Stage 4 never expands a callee body omitted from callers' SliceHash.
func (p *ProgramFacts) InlineCandidate(sym string) (goir.FuncSummary, bool) {
	if p == nil {
		return goir.FuncSummary{}, false
	}
	p.ensureDetails()
	fs, ok := p.inlineSummaries[sym]
	if !ok || !fs.InlineCandidate {
		return goir.FuncSummary{}, false
	}
	return fs.Clone(), true
}

func (p *ProgramFacts) FactoryMethod(callSym, slotKey string) (string, bool) {
	if p == nil {
		return "", false
	}
	p.ensureDetails()
	if len(p.factoryMethods) == 0 {
		return "", false
	}
	m, ok := p.factoryMethods[FactoryKey{CallSym: callSym, SlotKey: slotKey}]
	return m, ok
}

// ensureFactoryIndex builds read-only bidirectional adjacency indexes over
// existing factoryMethods entries once (thread-safe across concurrent Stage 4-7
// workers). When factoryMethods is empty, returns (nil, nil) with zero allocations.
func (p *ProgramFacts) ensureFactoryIndex() (map[string][]factorySlotEdge, map[string][]factoryCallEdge) {
	if p == nil {
		return nil, nil
	}
	p.ensureDetails()
	if len(p.factoryMethods) == 0 {
		return nil, nil
	}
	p.factoryIdxOnce.Do(func() {
		byCall := make(map[string][]factorySlotEdge)
		bySlot := make(map[string][]factoryCallEdge)
		for k, target := range p.factoryMethods {
			byCall[k.CallSym] = append(byCall[k.CallSym], factorySlotEdge{slot: k.SlotKey, target: target})
			bySlot[k.SlotKey] = append(bySlot[k.SlotKey], factoryCallEdge{call: k.CallSym, target: target})
		}
		for sl := range bySlot {
			slices.SortFunc(bySlot[sl], func(a, b factoryCallEdge) int {
				return cmp.Compare(a.call, b.call)
			})
		}
		p.factoryByCall = byCall
		p.factoryBySlot = bySlot
	})
	return p.factoryByCall, p.factoryBySlot
}

// ParamIfaceSlots returns the verified parametric interface-receiver slot
// requirements for sym, if any.
func (p *ProgramFacts) ParamIfaceSlots(sym string) []ParamIfaceSlotFact {
	if p == nil {
		return nil
	}
	p.ensureDetails()
	return p.paramIfaceSlots[sym]
}

// FactoryClosureSym returns the single closure body symbol returned by
// zero-func-param closure factory sym when that closure has !BaseMaySuspend.
func (p *ProgramFacts) FactoryClosureSym(sym string) string {
	if p == nil {
		return ""
	}
	p.ensureDetails()
	return p.factoryClosures[sym]
}

// ParamHasPureInvoke reports whether sym's invocations of callback parameter
// paramIdx are completely enumerated and pass strictly non-suspending static args.
func (p *ProgramFacts) ParamHasPureInvoke(sym string, paramIdx uint8) bool {
	if p == nil || paramIdx >= 64 {
		return false
	}
	p.ensureDetails()
	return p.paramPureInvoke[sym]&(uint64(1)<<paramIdx) != 0
}

// IsPrunedReflectCall reports whether a direct call to sym inside pkgPath is
// dynamically unreachable under closed-world IPA (deferred reflect.makeMethodValue
// with no reachable flagMethod producer) and is lowered to a cold trap.
func (p *ProgramFacts) IsPrunedReflectCall(pkgPath, sym string) bool {
	return p != nil && sym == "reflect.makeMethodValue" &&
		p.HasFunc(sym) && !p.Func(sym).Reachable()
}
