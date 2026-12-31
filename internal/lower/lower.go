// Package lower orchestrates Stage 6 strictly monotonic lowering from post-coro
// GoIR to frozen Layer-2 LIR (composing reflectdata, staticdata, C-ABI/CFence,
// defer/EH, liveness/GC shadow stack, dwarfgen, and the final cgu.Verify gate).
package lower

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/dwarfgen"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	targetlower "github.com/xgo-dev/llgo/internal/lower/target"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 6 monotonic lowering and target ABI/GC/DWARF settings.
// Package-local `-ldflags -X` string overrides are applied here (Stage 6.1
// staticdata) so Stage 2 L2 Canonical goir stays shared across builds with
// different `-X` values.
type Options struct {
	Target    *target.Spec
	GoVersion string
	GCCaps    gc.GCModeCaps
	CallConv  directive.CallConv
	Cache     *ssa.Cache
	// DebugInfo controls whether Stage 6 emits source-location, inline-site,
	// and (unless LineTablesOnly is set) full DWARF metadata into the CGU.
	// On native OS targets the driver sets DebugInfo=true unconditionally (with
	// LineTablesOnly=true when -g was not requested) so Stage 7 can populate
	// .llgo_pcln for runtime.Caller/CallersFrames/tracebacks; separately,
	// backend.Options.DebugInfo controls whether full DWARF sections are kept
	// in the final object file. Like Go's default pclntab before -trimpath,
	// .llgo_pcln embeds compiler-visible source paths from these line tables.
	DebugInfo                       bool
	LineTablesOnly                  bool // Emit source locs/inline sites without DWARF types or local vars
	StringOverrides                 map[string]string
	HideInternalSymbols             bool
	InlineRuntimeHooks              bool // Attach alwaysinline GC/TLS hooks before Verify/ShardCGU
	DisableInline                   bool // Honor per-package -gcflags=-l (AttrNoInline + call-site FlagNoInline)
	DisableOpt                      bool // Honor per-package -gcflags=-N (AttrOptNone | AttrNoInline across LTO)
	OptimizeSize                    bool // -Os/-Oz: outline non-loop write barriers and range WB guards
	MinSize                         bool // -Oz: outline all write barriers and range WB guards
	DisableSingleThreadCCallElision bool // Force full m.cState isolation even when !UsesGoSpawn
	SaturatingFloatToInt            bool // Use saturating float-to-int lowering (-gcflags=-d=converthash=qy)
}

// MaxScalarAggregateBytes is the Stage 6 scalar-SROA ceiling above which
// aggregate values (`PhysArray` / `PhysStruct`) must be lowered by address
// (`OpGEP`/`OpFieldPtr` + `OpMemcpy`/`OpMemmove`/`OpMemset` + sret/byval) and
// checked via (*lir.CGU).VerifyAggregateLimit(MaxScalarAggregateBytes).
const MaxScalarAggregateBytes int64 = 64

// TypelinkRegisterSym returns the canonical symbol name of the package RTTI
// typelink registration helper emitted by Stage 6 when HasTypelinks(pkg) holds.
func TypelinkRegisterSym(pkgPath string) string {
	return reflectdata.TypelinkRegisterSym(pkgPath)
}

// HasTypelinks reports whether pkg emits at least one RTTI type descriptor that
// requires typelink registration when reflect is linked.
func HasTypelinks(pkg *goir.Package) bool {
	return reflectdata.HasTypelinks(pkg)
}

// Keep typed references to subpackage contracts explicit for arch_test boundary verification.
var (
	_ func(*goir.Package, *lir.CGU, reflectdata.Options) error                             = reflectdata.Lower
	_ func(*goir.Package, *lir.CGU, staticdata.Options) error                              = staticdata.Lower
	_ func(*lir.Func, liveness.RootInput, gc.GCModeCaps) (*liveness.Plan, error)           = liveness.Analyze
	_ func(*lir.CGU, int, gcshadow.Types, gcshadow.Input, gc.GCModeCaps, *ssa.Cache) error = gcshadow.Apply
	_ func(*lir.CGU, int64) error                                                          = gcshadow.AttachRuntimeInlineHooks
	_ func(*lir.CGU, dwarfgen.Options) error                                               = dwarfgen.Emit
	_ func(*lir.CGU, int64) error                                                          = (*lir.CGU).VerifyAggregateLimit
	_ bitvec.BitVec
)

// Run lowers frozen post-coro pkg into a verified and frozen package-level
// Layer-2 lir.CGU (strictly read-only after handoff; Stage 7 optionally shards
// large package CGUs into multiple verified shard CGUs before backend codegen).
// Stage 6 lowering owns generating balanced GC shadow-stack frames (gcPush/gcPop)
// and C-call exit transitions (clearing in_c_since and reacquiring P if detached)
// on both normal and exceptional unwind exits; CGU.Verify enforces generic physical
// LIR/CFG/SSA structural invariants.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*lir.CGU, error) {
	if pkg == nil {
		return nil, fmt.Errorf("lower: nil goir.Package")
	}
	addrSize := pkg.AddrSize()
	if addrSize != 2 && addrSize != 4 && addrSize != 8 {
		return nil, fmt.Errorf("lower: unsupported package AddrSize %d (expected 2, 4, or 8)", addrSize)
	}
	if opts.Target != nil {
		if ps := opts.Target.PtrSize(); ps != 0 && ps != addrSize {
			return nil, fmt.Errorf("lower: target PtrSize %d disagrees with package AddrSize %d", ps, addrSize)
		}
		if ws := opts.Target.WordSize(); ws != 0 && ws != pkg.WordSize() {
			return nil, fmt.Errorf("lower: target WordSize %d disagrees with package WordSize %d", ws, pkg.WordSize())
		}
	}

	cgu := lir.NewCGU(pkg.PkgPath(), addrSize)
	tm := typelayout.NewMapper(pkg, cgu, opts.Target)

	// Stage 6.1a: Lower globals, //go:embed payloads, -ldflags -X string overrides,
	// and package init tasks without mutating the frozen Stage 2/5 goir.Package.
	prunedGlobals := computePrunedStaticGlobals(pkg, facts, opts)
	staticOpts := staticdata.Options{
		PrunedGlobals:       prunedGlobals,
		StringOverrides:     opts.StringOverrides,
		HideInternalSymbols: opts.HideInternalSymbols,
		Types:               tm,
		DisableTLS:          opts.Target != nil && !targetSupportsNativeTLS(opts.Target),
	}
	if facts != nil {
		if pf, ok := facts.PkgFacts(pkg.PkgPath()); ok {
			staticOpts.SkipInit = !pf.ReachableInit
			staticOpts.PrunedInitStmts = pf.PrunedInitStmts
		}
	}
	if err := staticdata.Lower(pkg, cgu, staticOpts); err != nil {
		return nil, fmt.Errorf("lower staticdata: %w", err)
	}

	// Stage 6.1b: Materialize RTTI type descriptors, synthesized Eq/Hash helpers,
	// and interface itables. Compute package recover reachability first so
	// synthesized rtti.thunk.* and rtti.promoted.* wrappers receive ehEnterWrap
	// and noinline guards whenever their target can reach recover().
	mayRecover := computePkgMayRecover(pkg)
	initialLiveFuncs := computeLowerLiveFuncs(pkg, cgu, facts)
	reflectOpts := buildReflectDataOptions(pkg, facts, opts, tm, mayRecover, initialLiveFuncs)
	if err := reflectdata.Lower(pkg, cgu, reflectOpts); err != nil {
		return nil, fmt.Errorf("lower reflectdata: %w", err)
	}

	// Stage 6.2 & 6.3: Physical type & function lowering, large-aggregate by-address
	// lowering, write barriers, open-coded defer/EH, and C-call boundary + unwind cleanup.
	tl := newTypeLowerer(pkg, cgu, tm)
	pl := newPkgLowerer(pkg, cgu, facts, opts, tl)
	pl.mayRecover = mayRecover
	liveFuncs := computeLowerLiveFuncs(pkg, cgu, facts)
	type shadowJob struct {
		fnIdx       int
		fn          goir.Func
		meta        *funcLowerMeta
		caps        gc.GCModeCaps
		restoreLPad bool
	}
	runShadowJob := func(job shadowJob, cache *ssa.Cache, paths map[goir.TypeID][][]int) error {
		markNoUnwindCalls(cgu.Funcs[job.fnIdx], facts)
		if err := applyShadowAndTLS(cgu, job.fnIdx, tl, job.meta, job.caps, job.restoreLPad, cache, paths); err != nil {
			return err
		}
		applyDeferRecoverCallAttrs(pkg, cgu.Funcs[job.fnIdx], job.fn, job.meta, facts, pl.mayRecover)
		applyFuncNoUnwindAttr(pkg, cgu.Funcs[job.fnIdx], job.fn, job.meta, facts)
		applyNoInlineTailCallAttr(pkg, cgu.Funcs[job.fnIdx], job.fn)
		return nil
	}
	shadowJobs := make([]shadowJob, 0, pkg.NumFuncs())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if fn.IsDefined() && liveFuncs != nil && !liveFuncs[fn.Sym()] {
			continue
		}
		if pkg.PkgPath() == "math" && fn.IsDefined() {
			if lowered, err := pl.tryLowerMathIntrinsicFunc(fn); err != nil {
				return nil, err
			} else if lowered {
				continue
			}
		}
		fnIdx, meta, err := pl.lowerFunc(fn)
		if err != nil {
			return nil, err
		}
		if fnIdx >= 0 && meta != nil {
			fnCaps := opts.GCCaps
			if pkg.PkgPath() == "runtime" && fn.IsNoSplit() {
				fnCaps.NeedsShadowRoots = false
			} else if pkg.PkgPath() == "internal/runtime/maps" && isReadOnlyMapsLookupSym(fn.Sym()) && !lirFuncCallsAlloc(cgu.Funcs[fnIdx]) {
				fnCaps.NeedsShadowRoots = false
				cgu.Funcs[fnIdx].Spec.Attr &^= lir.AttrPreserveFP | lir.AttrPreserveFPNonLeaf
			}
			job := shadowJob{fnIdx: fnIdx, fn: fn, meta: meta, caps: fnCaps, restoreLPad: opts.GCCaps.NeedsShadowRoots}
			shadowJobs = append(shadowJobs, job)
		}
	}

	prePaths := make(map[goir.TypeID][][]int)
	for _, job := range shadowJobs {
		for _, goTID := range job.meta.rootType {
			if _, ok := prePaths[goTID]; !ok {
				prePaths[goTID] = tl.ptrExtractPaths(tl.pkg.Type(goTID))
			}
		}
	}
	if workers := min(runtime.GOMAXPROCS(0), 4); workers > 1 && len(shadowJobs) >= 64 {
		var (
			nextIdx  atomic.Int64
			errMu    sync.Mutex
			firstErr error
			wg       sync.WaitGroup
		)
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				var localCache ssa.Cache
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(shadowJobs) {
						return
					}
					err := runShadowJob(shadowJobs[idx], &localCache, prePaths)
					shadowJobs[idx].meta = nil
					if err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
						return
					}
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	} else {
		for idx := range shadowJobs {
			err := runShadowJob(shadowJobs[idx], opts.Cache, prePaths)
			shadowJobs[idx].meta = nil
			if err != nil {
				return nil, err
			}
		}
	}

	// Emit deferred Scenario-2 C callback trampolines after post-shadow LIR.
	if err := pl.emitPendingCCallbackTrampolines(); err != nil {
		return nil, fmt.Errorf("lower c callbacks: %w", err)
	}
	if err := emitGlobalGCRoots(pkg, cgu, pl, tl, opts.GCCaps, prunedGlobals); err != nil {
		return nil, fmt.Errorf("lower gcroots: %w", err)
	}
	pl.emitCoroEnsureFrameHelper()
	lowerFreestandingEH(cgu, pkg, facts, opts, pl.mayRecover)
	attachRuntimeDeclAttrs(cgu, pl)

	// Attach alwaysinline runtime GC/TLS hooks before freezing CGU (ShardCGU
	// replicates them on demand into referencing shards).
	if opts.InlineRuntimeHooks && !opts.DisableInline {
		if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, pkg.WordSize(), gcshadow.InlineHookOptions{
			UseNativeTLS: targetSupportsNativeTLS(opts.Target),
			OptimizeSize: opts.OptimizeSize,
			MinSize:      opts.MinSize,
			SkipVerify:   true,
		}); err != nil {
			return nil, fmt.Errorf("lower inline runtime hooks: %w", err)
		}
	}

	if err := verifyNoWriteBarrierContracts(pkg, cgu); err != nil {
		return nil, err
	}
	if pkg.PkgPath() == "runtime" && opts.GCCaps.NeedsShadowRoots {
		if err := VerifyPreHandoffSafepoints(cgu); err != nil {
			return nil, err
		}
	}

	// Pin &runtime.gTLS in swiftself register on 64-bit native-TLS targets.
	applySwiftSelfTLS(cgu, pkg.WordSize(), opts.Target, collectTLSFreeLocalFuncs(pkg, facts, opts, cgu))

	// Route cold runtime helpers through preserve_mostcc thunks in optimized builds.
	if opts.InlineRuntimeHooks && !opts.DisableOpt {
		applyPreserveMostSlowPaths(cgu, opts.Target)
	}

	// Honor per-package -gcflags=-N and -gcflags=-l through LLVM optimization/LTO.
	applyDisableOptAndInlineAttrs(cgu, opts.DisableOpt, opts.DisableInline)

	if facts != nil && facts.HasPanicOnFault() {
		for _, fn := range cgu.Funcs {
			if fn != nil && fn.NumBlocks() > 0 {
				fn.Spec.Attr |= lir.AttrUWTableAsync
			}
		}
	}
	if opts.Target != nil && opts.Target.IsWasm() {
		finalizeWasmCGU(cgu, pkg, facts, pl, reflectOpts.FuncRelocSigs)
	}
	if opts.DebugInfo {
		if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: opts.Target, LineTablesOnly: opts.LineTablesOnly}); err != nil {
			return nil, fmt.Errorf("lower dwarfgen: %w", err)
		}
	}
	if err := cgu.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("lower verify: %w", err)
	}
	if lir.VerifyEnabled() {
		if err := cgu.VerifyAggregateLimit(MaxScalarAggregateBytes); err != nil {
			return nil, fmt.Errorf("lower aggregate limit: %w", err)
		}
	}
	return cgu, nil
}

func runtimeDeclAttrs(sym string, spec *target.Spec) (lir.FuncAttr, bool) {
	a := rtcontract.Lookup(sym)
	if a.Has(rtcontract.AttrNoReturn) {
		if targetHasNoReturnTrap(spec) {
			return lir.AttrCold | lir.AttrNoReturn, true
		}
		return lir.AttrCold, true
	}
	if a.Has(rtcontract.AttrCold) && a.Has(rtcontract.AttrNoPanic) {
		return lir.AttrCold | lir.AttrNoUnwind, true
	}
	if a.Has(rtcontract.AttrCold) {
		return lir.AttrCold, true
	}
	if a.Has(rtcontract.AttrReadOnly) {
		return lir.AttrReadOnly | lir.AttrNoUnwind, true
	}
	return 0, false
}

func attachRuntimeDeclAttrs(cgu *lir.CGU, pl *pkgLowerer) {
	type declCall struct {
		ret    lir.TypeID
		cc     lir.CallConv
		params []lir.ParamSpec
		attr   lir.FuncAttr
	}
	found := make(map[string]declCall)
	mismatched := make(map[string]bool)
	var order []string
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op != lir.OpCall {
					continue
				}
				attr, ok := runtimeDeclAttrs(v.AuxSym, pl.opts.Target)
				if !ok || pl.seenFuncs[v.AuxSym] || mismatched[v.AuxSym] {
					continue
				}
				cc := lir.CallConv(v.AuxInt)
				var params []lir.ParamSpec
				if cs, hasSig := fn.CallSig(v.ID); hasSig {
					if cs.CallConv != lir.CCGo {
						cc = cs.CallConv
					}
					if len(cs.Params) == v.NumArgs() {
						params = slices.Clone(cs.Params)
					}
				}
				if params == nil {
					params = make([]lir.ParamSpec, v.NumArgs())
					for ai := range v.NumArgs() {
						params[ai] = lir.ParamSpec{TypeID: v.Arg(ai).TypeID}
					}
				}
				if prev, exists := found[v.AuxSym]; exists {
					if !lirTypesEqual(cgu, prev.ret, v.TypeID) || prev.cc != cc || !lirParamSpecsEqual(cgu, prev.params, params) {
						mismatched[v.AuxSym] = true
					}
					continue
				}
				found[v.AuxSym] = declCall{ret: v.TypeID, cc: cc, params: params, attr: attr}
				order = append(order, v.AuxSym)
			}
		}
	}
	for _, sym := range order {
		if mismatched[sym] {
			continue
		}
		dc := found[sym]
		var results []lir.TypeID
		if cgu.Type(dc.ret).Kind() != lir.PhysVoid {
			results = []lir.TypeID{dc.ret}
		}
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    dc.attr,
			Sig: lir.FuncSig{
				CallConv: dc.cc,
				Params:   dc.params,
				Results:  results,
			},
		})
		pl.seenFuncs[sym] = true
	}
}

func lirParamSpecsEqual(cgu *lir.CGU, a, b []lir.ParamSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Attr != b[i].Attr || a[i].ByValSize != b[i].ByValSize || !lirTypesEqual(cgu, a[i].TypeID, b[i].TypeID) {
			return false
		}
	}
	return true
}

func lirTypesEqual(cgu *lir.CGU, a, b lir.TypeID) bool {
	if a == b {
		return true
	}
	ta, tb := cgu.Type(a), cgu.Type(b)
	if ta.Kind() != tb.Kind() || ta.Size() != tb.Size() || ta.Align() != tb.Align() {
		return false
	}
	switch ta.Kind() {
	case lir.PhysArray, lir.PhysVec:
		return ta.ArrayLen() == tb.ArrayLen() && lirTypesEqual(cgu, ta.Elem().ID(), tb.Elem().ID())
	case lir.PhysStruct:
		if ta.IsPacked() != tb.IsPacked() || ta.NumFields() != tb.NumFields() {
			return false
		}
		for i := range ta.NumFields() {
			if !lirTypesEqual(cgu, ta.FieldID(i), tb.FieldID(i)) {
				return false
			}
		}
	}
	return true
}

// targetSupportsNativeTLS reports whether spec supports OS-backed thread_local
// (initialexec) storage. WebAssembly and baremetal/embedded targets use plain
// single-thread globals instead.
func targetSupportsNativeTLS(spec *target.Spec) bool {
	if spec == nil || spec.IsWasm() || spec.IsEmbedded() || spec.IsBareMetal() {
		return false
	}
	switch spec.GOOS {
	case "", "none", "baremetal", "wasip1", "js":
		return false
	default:
		return true
	}
}

// AttachRuntimeInlineHooks delegates to gcshadow.AttachRuntimeInlineHooks to
// attach Stage 6 alwaysinline LIR fast-path bodies for runtime GC/TLS hooks.
func AttachRuntimeInlineHooks(cgu *lir.CGU, wordSize int64) error {
	return gcshadow.AttachRuntimeInlineHooks(cgu, wordSize)
}

// AttachRuntimeInlineHooksForTarget attaches alwaysinline LIR fast-path bodies
// configured for spec (native TLS on hosted OS targets).
func AttachRuntimeInlineHooksForTarget(cgu *lir.CGU, wordSize int64, spec *target.Spec) error {
	return gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, wordSize, gcshadow.InlineHookOptions{
		UseNativeTLS: targetSupportsNativeTLS(spec),
	})
}

func applyShadowAndTLS(
	cgu *lir.CGU,
	fnIdx int,
	tl *typeLowerer,
	meta *funcLowerMeta,
	caps gc.GCModeCaps,
	restoreLPad bool,
	cache *ssa.Cache,
	prePaths map[goir.TypeID][][]int,
) error {
	var typePaths map[goir.TypeID][][]int
	disableResumeTLS := false
	if goFn := tl.pkg.Func(cgu.Funcs[fnIdx].Spec.Sym); goFn.Valid() {
		disableResumeTLS = !isCoroResumeFunc(tl.pkg, goFn)
	}
	in := gcshadow.Input{
		RootInput:              meta.rootInput,
		SafepointHoldBlocks:    meta.safepointHoldBlocks,
		NoEdgeSyncBlocks:       meta.noEdgeSyncBlocks,
		TLSCalls:               meta.tlsCalls,
		StackRanges:            meta.stackRanges,
		HasDefer:               meta.hasDefer,
		RestoreShadowTopOnLPad: restoreLPad,
		DisableResumeTLSParam:  disableResumeTLS,
		EHSlot:                 meta.ehSlot,
		DeferDrainBlk:          meta.deferDrainBlk,
		DeferDrainExPhi:        meta.deferDrainExPhi,
		ExtractPaths: func(val ssa.ValueID) [][]int {
			goTID, ok := meta.rootType[val]
			if !ok {
				return nil
			}
			if prePaths != nil {
				if paths, cached := prePaths[goTID]; cached {
					return paths
				}
			}
			if typePaths == nil {
				typePaths = make(map[goir.TypeID][][]int, len(meta.rootType))
			}
			if paths, cached := typePaths[goTID]; cached {
				return paths
			}
			paths := tl.ptrExtractPaths(tl.pkg.Type(goTID))
			typePaths[goTID] = paths
			return paths
		},
	}
	types := gcshadow.Types{
		VoidT:    tl.voidT,
		I8T:      tl.i8T,
		I32T:     tl.i32T,
		WordT:    tl.wordT,
		PtrT:     tl.ptrT,
		WordSize: tl.wordSize,
		AddrSize: tl.addrSize,
	}
	return gcshadow.Apply(cgu, fnIdx, types, in, caps, cache)
}

func lirFuncCallsAlloc(fn *lir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && rtcontract.IsAllocRuntimeSym(v.AuxSym) {
				return true
			}
		}
	}
	return false
}

// computeLowerLiveFuncs delegates to IPA's shared Level 2 live-function closure
// while adding Stage 6.1 staticdata/reflectdata relocation and helper targets.
func computeLowerLiveFuncs(pkg *goir.Package, cgu *lir.CGU, facts *ipa.ProgramFacts) map[string]bool {
	if pkg == nil || facts == nil {
		return nil
	}
	relocRefs := make(map[string]bool, len(cgu.Globals))
	for i := range cgu.Globals {
		for _, r := range cgu.Globals[i].Relocs {
			if r.Sym != "" {
				relocRefs[r.Sym] = true
			}
		}
	}
	for _, lf := range cgu.Funcs {
		for bi := range lf.NumBlocks() {
			b := lf.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := lf.Value(b.ValueID(vi))
				if v.AuxSym != "" {
					relocRefs[v.AuxSym] = true
				}
			}
		}
	}
	return facts.LiveDefinedFuncsForPkg(pkg, relocRefs)
}

// computePrunedStaticGlobals identifies pure statically initialized globals (and
// their orphaned synthetic `$static.*` backing globals) proven unreachable by
// Stage 3 IPA (`PrunedInitStmts`), skipping any global referenced by live code,
// non-pruned globals, `-ldflags -X`, custom sections, weak/external/TLS/GLS
// linkage, or open-world/shared-stdlib builds.
func computePrunedStaticGlobals(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) map[string]bool {
	if pkg == nil || facts == nil || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkgPath == "runtime" || pkg.Policy().SeedAllFuncsInReach() || facts.IsSharedStdPkg(pkgPath) {
		return nil
	}
	pf, ok := facts.PkgFacts(pkgPath)
	if !ok || !pf.Reachable || len(pf.PrunedInitStmts) == 0 {
		return nil
	}
	sum := pkg.Summary()
	if sum == nil || sum.Reach == nil || len(sum.Reach.InitStmts) == 0 {
		return nil
	}

	candDead := make(map[string]bool, len(pf.PrunedInitStmts))
	for _, idx := range pf.PrunedInitStmts {
		if int(idx) >= len(sum.Reach.InitStmts) {
			continue
		}
		stmt := sum.Reach.InitStmts[idx]
		if !stmt.Pure {
			continue
		}
		for _, defSym := range stmt.Defines {
			if defSym != "" {
				candDead[defSym] = true
			}
		}
	}
	if len(candDead) == 0 {
		return nil
	}

	liveFuncs := facts.LiveDefinedFuncsForPkg(pkg, nil)
	codeRefGlobals := make(map[string]bool)
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if liveFuncs != nil && !liveFuncs[fn.Sym()] {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				if v.Op() == goir.OpGlobalAddr {
					if sym := v.SymName(); sym != "" {
						codeRefGlobals[sym] = true
					}
				}
			}
		}
	}

	globalBySym := make(map[string]int, pkg.NumGlobals())
	for i := range pkg.NumGlobals() {
		globalBySym[pkg.Global(i).Sym] = i
	}
	retained := make(map[string]bool, pkg.NumGlobals())
	var queue []string
	retain := func(sym string) {
		if sym == "" || retained[sym] {
			return
		}
		retained[sym] = true
		queue = append(queue, sym)
	}
	pkgPrefix := pkgPath + "."
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if g.Internal {
			if codeRefGlobals[g.Sym] {
				retain(g.Sym)
			}
			continue
		}
		if g.External || g.Weak || g.IsTLS() || g.IsGLS() ||
			!strings.HasPrefix(g.Sym, pkgPrefix) ||
			codeRefGlobals[g.Sym] ||
			!candDead[g.Sym] {
			retain(g.Sym)
		}
	}
	for sym := range opts.StringOverrides {
		if _, ok := globalBySym[sym]; ok {
			retain(sym)
		}
	}
	for head := 0; head < len(queue); head++ {
		gi, ok := globalBySym[queue[head]]
		if !ok {
			continue
		}
		g := pkg.Global(gi)
		for ri := range g.RelocsLen() {
			rel := g.Reloc(ri)
			if rel.Kind == goir.GlobalRelocAddr {
				if _, isLocalGlobal := globalBySym[rel.Sym]; isLocalGlobal {
					retain(rel.Sym)
				}
			}
		}
	}

	pruned := make(map[string]bool)
	for i := range pkg.NumGlobals() {
		sym := pkg.Global(i).Sym
		if !retained[sym] {
			pruned[sym] = true
		}
	}
	if len(pruned) == 0 {
		return nil
	}
	return pruned
}

func (pl *pkgLowerer) tryLowerMathIntrinsicFunc(fn goir.Func) (bool, error) {
	if pl.seenFuncs[fn.Sym()] || !fn.IsDefined() || fn.Sig().IsNativeFunc() {
		return false, nil
	}
	esc := pl.funcEscape(fn.Sym())
	lsig, err := pl.tl.lowerFuncSig(fn.Sig(), esc, pl.opts.CallConv)
	if err != nil {
		return false, fmt.Errorf("lower %s sig: %w", fn.Sym(), err)
	}
	vis := lir.VisDefault
	if pl.opts.HideInternalSymbols && !fn.IsExported() {
		vis = lir.VisHidden
	}
	spec := lir.FuncSpec{
		Sym:     fn.Sym(),
		Sig:     lsig.sig,
		Linkage: lir.LinkExternal,
		Vis:     vis,
		Attr:    lir.AttrPreserveFPNonLeaf,
	}
	applyGoFuncPolicyAttrs(&spec, fn)
	applyEmbeddedFuncSpec(&spec, fn, pl.opts.Target)
	cand := pl.cgu.NewDetachedFunc(spec)
	if !targetlower.TryLowerStdIntrinsicBody(pl.opts.Target, cand, fn.Sym(), pl.tl.f64T) {
		return false, nil
	}
	if pl.opts.DebugInfo {
		cand.DebugMeta = &lir.FuncDebugMeta{
			Name: fn.Sym(),
			Loc:  pl.mapLoc(fn.Loc()),
		}
	}
	pl.cgu.Funcs = append(pl.cgu.Funcs, cand)
	pl.seenFuncs[fn.Sym()] = true
	return true, nil
}
