// Package devirtualize implements Stage 4.1 closed-world RTA, factory-return,
// guarded bimorphic/monomorphic interface devirtualization, and higher-order
// static-callback specialization over a mutable working GoIR package
// (mirroring cmd/compile/internal/devirtualize).
package devirtualize

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// Options configures devirtualization diagnostics, guarded WPD tagging,
// optional cross-package body lookup for caller-local higher-order
// specialization, and optional Stage 4 facts overlay publication.
type Options struct {
	GuardedWPD bool                               // Tag 1-2 target interface fallback sites with goir.FlagGuardedWPD
	IfaceOnly  bool                               // Skip higher-order call specialization (used by post-inline devirtualize)
	Debug      int                                // -m diagnostic verbosity (0=off)
	ReadBody   func(sym string) (goir.Func, bool) // Optional frozen cross-package body reader for caller-local specialization
	DiagWriter io.Writer                          // Optional destination for -m diagnostics
	SpecFacts  map[string]ipa.FuncFacts           // Optional Stage 4 overlay populated with synthesized $spec.* FuncFacts
}

// MaySuspendWithStaticParams reports whether fn may suspend when the parameter
// positions in staticParams are bound to the given static function symbols.
// Unbound indirect calls, unresolved interface calls, suspending direct calls,
// direct suspension/defer/spawn/foreign ops, and (when LoopPreemptActive is
// enabled) functions with loops that require suspending preemption polls
// conservatively return true.
func MaySuspendWithStaticParams(fn goir.Func, staticParams map[int]string, facts *ipa.ProgramFacts) bool {
	if !fn.Valid() || !fn.IsDefined() || facts == nil {
		return true
	}
	if facts.LoopPreemptActive() && !fn.SuppressLoopPreempt() && !fn.IsNoSplit() && fn.HasLoops() {
		var esc goir.LocalEscape
		if es := facts.Func(fn.Sym()).Escape(); es.Known() {
			n := min(fn.Sig().NumParams(), 64)
			for i := range n {
				if !es.ParamEscapes(i) {
					esc.NoEscapeParamMask |= 1 << uint(i)
				}
			}
		}
		if !goir.FuncLoopsNoSuspend(fn, esc, nil) {
			return true
		}
	}
	fnPkgPath := fn.PkgPath()
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect,
				goir.OpDeferRun, goir.OpGoSpawn:
				return true
			case goir.OpForeignCall, goir.OpPreemptCheck:
				if !v.HasFlag(goir.FlagNonBlock) {
					return true
				}
			case goir.OpCall:
				calleeSym := v.SymName()
				if calleeSym == fn.Sym() {
					if selfCallPreservesParams(v, staticParams) {
						continue
					}
					return true
				}
				if facts.Func(calleeSym).MaySuspend() {
					return true
				}
			case goir.OpIfaceCall:
				// Interface call inside helper: conservative unless closed-world mono target is non-suspending.
				sf := facts.IfaceSlotForPkg(fnPkgPath, goir.IfaceCallSlotKey(v))
				mono, ok := sf.MonomorphicTarget()
				if !ok || facts.UsesDynamicIfaceMethod() || facts.Func(mono).MaySuspend() {
					return true
				}
			case goir.OpCallIndirect:
				if v.NumArgs() == 0 {
					return true
				}
				target := v.Arg(0)
				if target.Op() == goir.OpParam {
					cbSym, bound := staticParams[int(target.AuxInt())]
					if !bound || facts.Func(cbSym).MaySuspend() {
						return true
					}
					continue
				}
				if target.Op() == goir.OpFuncAddr {
					if facts.Func(target.SymName()).MaySuspend() {
						return true
					}
					continue
				}
				if !v.HasFlag(goir.FlagDirectCall) {
					if sk := goir.CanonicalFuncSigKey(target.Type()); sk != "" && !facts.FuncSigMaySuspendForPkg(fnPkgPath, sk) {
						continue
					}
				}
				return true
			}
		}
	}
	return false
}

func selfCallPreservesParams(v goir.Value, staticParams map[int]string) bool {
	for idx, cbSym := range staticParams {
		if idx >= v.NumArgs() {
			return false
		}
		arg := v.Arg(idx)
		if arg.Op() == goir.OpParam && int(arg.AuxInt()) == idx {
			continue
		}
		if arg.Op() == goir.OpFuncAddr && arg.SymName() == cbSym {
			continue
		}
		return false
	}
	return true
}

// Run rewrites provably monomorphic, factory-return, and guarded bimorphic
// interface calls, and specializes higher-order calls with static non-suspending
// callbacks into caller-local variants inside the mutable working package pkg
// (cloning only modified functions via fn.CloneInto(pkg) and pkg.ReplaceFunc).
// Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("devirtualize: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("devirtualize: expected mutable working package from opt.Run")
	}
	if facts == nil {
		return nil
	}

	// Shared stdlib packages intentionally opt out of entry-specific closed-world
	// specialization so their L3 cache artifacts stay reusable across entries.
	sharedStd := facts.IsSharedStdPkg(pkg.PkgPath())
	origNumFuncs := pkg.NumFuncs()
	tIdx := goir.NewTypeMapper(pkg)

	canFoldTypeAssert := !sharedStd && facts.ClosedTypeDomain() && !facts.ProgramCaps().UsesDirectTypeLinks
	needFeat := goir.FeatHasIfaceCall | goir.FeatHasDirectCall
	if opts.IfaceOnly {
		needFeat = goir.FeatHasIfaceCall
	}
	if canFoldTypeAssert {
		needFeat |= goir.FeatHasTypeAssert
	}

	for fi := range origNumFuncs {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() || !fn.HasFeature(needFeat) {
			continue
		}

		plan := analyzeFunc(pkg, fn, facts, opts, sharedStd, tIdx)
		if plan.empty() {
			continue
		}

		var pruned prunedCFGPlan
		if len(plan.deadTypeAsserts) > 0 {
			pruned = buildPrunedCFGPlan(fn, plan.deadTypeAsserts)
		}

		// Pre-create caller-local specialized variants for higher-order calls
		// in live blocks and publish their non-suspending facts onto pkg + opts.SpecFacts.
		specTargets := make(map[uint32]specCallRewrite, len(plan.specSites))
		for _, site := range plan.specSites {
			if len(pruned.liveBlocks) > 0 && !pruned.liveBlocks[site.blockID] {
				continue
			}
			specSym, paramRemap, created, ok := ensureSpecializedClone(pkg, site.callee, site.staticParams, site.crossPkg, tIdx)
			if !ok {
				continue
			}
			if created {
				specFn := pkg.Func(specSym)
				derived := computeSpecDerivedFacts(pkg, site.callee, specFn, paramRemap, facts)
				pkg.SetDerivedFuncFacts(specSym, derived)
				if opts.SpecFacts != nil {
					opts.SpecFacts[specSym] = ipa.FuncFactsFromDerived(derived)
				}
			} else if opts.SpecFacts != nil {
				if df, ok := pkg.DerivedFuncFacts(specSym); ok {
					opts.SpecFacts[specSym] = ipa.FuncFactsFromDerived(df)
				}
			}
			specTargets[site.callValKey] = specCallRewrite{
				specSym:      specSym,
				staticParams: site.staticParams,
			}
			if opts.Debug > 0 && opts.DiagWriter != nil {
				fmt.Fprintf(opts.DiagWriter, "%s: specialized higher-order call %s -> %s\n",
					fn.Sym(), site.callee.Sym(), specSym)
			}
		}

		if len(plan.monoSites) == 0 && len(plan.biSites) == 0 && len(plan.deadTypeAsserts) == 0 && len(specTargets) == 0 {
			continue
		}

		if len(plan.biSites) == 0 && len(plan.deadTypeAsserts) == 0 && !anyMonoNeedsRebuild(pkg, fn, plan.monoSites) {
			if err := applyInPlaceRewrites(pkg, fn, plan.monoSites, specTargets, tIdx, opts); err != nil {
				return err
			}
		} else {
			if err := rebuildWithDevirtRewrites(pkg, fn, plan.monoSites, plan.biSites, plan.deadTypeAsserts, pruned, specTargets, tIdx, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

func computeSpecDerivedFacts(
	pkg *goir.Package,
	callee goir.Func,
	specFn goir.Func,
	paramRemap map[int]int,
	facts *ipa.ProgramFacts,
) goir.DerivedFuncFacts {
	maySP, isPureLeaf := analyzeSpecSafepoints(pkg, specFn, facts)
	out := goir.DerivedFuncFacts{
		MaySuspend:   false,
		MaySafepoint: maySP,
		IsPureLeaf:   isPureLeaf,
	}
	calleeEsc := facts.Func(callee.Sym()).Escape()
	if calleeEsc.Known() {
		var loc goir.LocalEscape
		nRes := specFn.Sig().NumResults()
		var slotMasks []uint64
		for origIdx, newIdx := range paramRemap {
			if newIdx < 0 || newIdx >= 64 {
				continue
			}
			bit := uint64(1) << newIdx
			if !calleeEsc.ParamEscapes(origIdx) {
				loc.NoEscapeParamMask |= bit
				if calleeEsc.ParamContentEscapes(origIdx) {
					loc.ContentEscapeParamMask |= bit
				}
			}
			if calleeEsc.ParamReadOnly(origIdx) {
				loc.ReadOnlyParamMask |= bit
			}
			if calleeEsc.ParamAliasesReturn(origIdx) {
				loc.RetAliasParamMask |= bit
				if calleeEsc.HasExactReturnSlots(origIdx) && nRes > 0 {
					for r := range nRes {
						if calleeEsc.ParamAliasesReturnSlot(origIdx, r) {
							if len(slotMasks) <= r {
								grown := make([]uint64, r+1)
								copy(grown, slotMasks)
								slotMasks = grown
							}
							slotMasks[r] |= bit
						}
					}
				}
			}
		}
		loc.RetSlotParamMasks = slotMasks
		out.HasEscape = true
		out.Escape = loc
	}
	return out
}

func analyzeSpecSafepoints(pkg *goir.Package, specFn goir.Func, facts *ipa.ProgramFacts) (maySafepoint bool, isPureLeaf bool) {
	pkgPath := pkg.PkgPath()
	hasCall := false
	mayPanic := false
	for bi := range specFn.NumBlocks() {
		b := specFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if goir.IsLocalPanicValue(v) {
				mayPanic = true
			}
			if goir.IsLocalSafepointValue(v) {
				maySafepoint = true
				hasCall = true
				continue
			}
			switch v.Op() {
			case goir.OpCallIndirect:
				maySafepoint = true
				hasCall = true
			case goir.OpForeignCall:
				hasCall = true
			case goir.OpCall:
				hasCall = true
				sym := v.SymName()
				if sym == specFn.Sym() {
					continue
				}
				if df, ok := pkg.DerivedFuncFacts(sym); ok {
					if df.MaySafepoint {
						maySafepoint = true
					}
					continue
				}
				if facts.Func(sym).MaySafepoint() {
					maySafepoint = true
				}
			case goir.OpIfaceCall:
				hasCall = true
				sf := facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v))
				mono, ok := sf.MonomorphicTarget()
				if !ok || facts.ProgramCaps().PluginHostOpenWorld || facts.Func(mono).MaySafepoint() {
					maySafepoint = true
				}
			}
		}
	}
	if facts != nil && facts.LoopPreemptActive() && !specFn.SuppressLoopPreempt() && !specFn.IsNoSplit() && specFn.HasLoops() {
		maySafepoint = true
	}
	isPureLeaf = !maySafepoint && !mayPanic && !hasCall && !specFn.HasLoops()
	return maySafepoint, isPureLeaf
}

type monoRewrite struct {
	targetSym string
	recvType  goir.Type
	crossPkg  bool
	isFactory bool
	derefRecv bool
}

type biRewrite struct {
	targets   [2]string
	recvTypes [2]goir.Type
	crossPkgs [2]bool
}

type specCandidate struct {
	blockID      int
	callValKey   uint32
	callee       goir.Func
	crossPkg     bool
	staticParams map[int]string
}

type specCallRewrite struct {
	specSym      string
	staticParams map[int]string
}

type funcDevirtPlan struct {
	monoSites       map[uint32]monoRewrite
	biSites         map[uint32]biRewrite
	deadTypeAsserts map[uint32]deadTypeAssertRewrite
	specSites       []specCandidate
}

func (p *funcDevirtPlan) empty() bool {
	return len(p.monoSites) == 0 && len(p.biSites) == 0 && len(p.deadTypeAsserts) == 0 && len(p.specSites) == 0
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options, sharedStd bool, tIdx *goir.TypeMapper) funcDevirtPlan {
	var plan funcDevirtPlan
	pkgPath := pkg.PkgPath()
	var constLive []bool

	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpIfaceCall:
				if sharedStd || v.NumArgs() == 0 {
					continue
				}
				slotKey := goir.IfaceCallSlotKey(v)
				if slotKey == "" {
					continue
				}

				// 0. Check local concrete OpMakeIface receiver (including through
				// const-reachable OpPhi merges exposed by Stage 4 inlining).
				if constLive == nil {
					constLive = goir.ConstReachableBlocks(fn)
				}
				if concT, ok := resolveConcreteMakeIface(fn, v.Arg(0), constLive, 0); ok {
					matched := false
					for _, candSym := range candidateMethodSyms(concT, slotKey) {
						if recvT, crossPkg, ok := resolveMethodTarget(pkg, v, candSym, opts.ReadBody, tIdx); ok {
							if concT.Kind() == goir.TypePointer && !isDirectIfaceReceiver(concT) && recvT.Kind() != goir.TypePointer {
								continue
							}
							if plan.monoSites == nil {
								plan.monoSites = make(map[uint32]monoRewrite)
							}
							plan.monoSites[uint32(v.ID())] = monoRewrite{
								targetSym: candSym,
								recvType:  recvT,
								crossPkg:  crossPkg,
								isFactory: true,
								derefRecv: concT.Kind() == goir.TypePointer && recvT.Kind() != goir.TypePointer,
							}
							matched = true
							break
						}
					}
					if matched {
						continue
					}
				}

				// 1. Check factory-return devirtualization (receiver came from a factory OpCall).
				if factorySym, ok := receiverFactorySym(v.Arg(0)); ok {
					if targetSym, found := facts.FactoryMethodForPkg(pkgPath, factorySym, slotKey); found {
						if recvT, crossPkg, ok := resolveMethodTarget(pkg, v, targetSym, opts.ReadBody, tIdx); ok {
							// Decline unguarded devirtualization for direct-iface or NotInHeap
							// value receivers: boxed T and boxed *T both map to (T).M but carry
							// incompatible interface data words (T vs *T, or *T vs **T).
							if recvT.Kind() != goir.TypePointer && (isDirectIfaceReceiver(recvT) || recvT.IsNotInHeap()) {
								continue
							}
							if plan.monoSites == nil {
								plan.monoSites = make(map[uint32]monoRewrite)
							}
							plan.monoSites[uint32(v.ID())] = monoRewrite{
								targetSym: targetSym,
								recvType:  recvT,
								crossPkg:  crossPkg,
								isFactory: true,
							}
							continue
						}
					}
				}

				// 2. Check closed-world RTA monomorphic / bimorphic slot facts.
				sf := facts.IfaceSlotForPkg(pkgPath, slotKey)
				if monoSym, ok := sf.MonomorphicTarget(); ok {
					if recvT, crossPkg, ok := resolveMethodTarget(pkg, v, monoSym, opts.ReadBody, tIdx); ok {
						if recvT.Kind() != goir.TypePointer && (isDirectIfaceReceiver(recvT) || recvT.IsNotInHeap()) {
							continue
						}
						if plan.monoSites == nil {
							plan.monoSites = make(map[uint32]monoRewrite)
						}
						plan.monoSites[uint32(v.ID())] = monoRewrite{
							targetSym: monoSym,
							recvType:  recvT,
							crossPkg:  crossPkg,
						}
					}
					continue
				}
				if biSyms, ok := sf.BimorphicTargets(); ok {
					recv0, cp0, ok0 := resolveMethodTarget(pkg, v, biSyms[0], opts.ReadBody, tIdx)
					recv1, cp1, ok1 := resolveMethodTarget(pkg, v, biSyms[1], opts.ReadBody, tIdx)
					if ok0 && ok1 && hasNamedTypeDesc(recv0, biSyms[0]) && hasNamedTypeDesc(recv1, biSyms[1]) {
						if plan.biSites == nil {
							plan.biSites = make(map[uint32]biRewrite)
						}
						plan.biSites[uint32(v.ID())] = biRewrite{
							targets:   biSyms,
							recvTypes: [2]goir.Type{recv0, recv1},
							crossPkgs: [2]bool{cp0, cp1},
						}
					}
				}

			case goir.OpCall:
				if opts.IfaceOnly || sharedStd || v.NumArgs() == 0 {
					continue
				}
				// Never synthesize top-level $spec.* clones from IPA-pruned dead
				// callers: synthesized $spec.* functions are absent from IPA facts
				// and would leak unhashed external callee references into cached objects.
				if facts.HasFunc(fn.Sym()) && !facts.Func(fn.Sym()).Reachable() {
					continue
				}
				calleeSym := v.SymName()
				if calleeSym == "" || calleeSym == fn.Sym() {
					continue
				}
				var staticParams map[int]string
				for ai := range v.NumArgs() {
					arg := v.Arg(ai)
					if cbSym, ok := staticFuncArgSym(arg); ok {
						if !facts.Func(cbSym).MaySuspend() {
							if staticParams == nil {
								staticParams = make(map[int]string)
							}
							staticParams[ai] = cbSym
						}
					}
				}
				if len(staticParams) == 0 {
					continue
				}
				callee, crossPkg, found := resolveHigherOrderCallee(pkg, calleeSym, facts, opts.ReadBody)
				if !found || !callee.IsDefined() || callee.IsNoInline() || callee.HasUintptrEscapes() {
					continue
				}
				if crossPkg && callee.SkipCrossPkgInline() {
					continue
				}
				// Never drop the trailing variadic parameter of a variadic signature.
				if callee.Sig().IsVariadic() {
					lastIdx := callee.Sig().NumParams() - 1
					if _, boundLast := staticParams[lastIdx]; boundLast {
						delete(staticParams, lastIdx)
						if len(staticParams) == 0 {
							continue
						}
					}
				}
				if !hasCompatibleIndirectCallOnParams(pkg, callee, staticParams, opts.ReadBody) {
					continue
				}
				if MaySuspendWithStaticParams(callee, staticParams, facts) {
					continue
				}
				if !sigMatchesDirectCall(callee, v) {
					continue
				}
				if crossPkg && !canMapFuncTypesIntoPkg(tIdx, callee) {
					continue
				}
				plan.specSites = append(plan.specSites, specCandidate{
					blockID:      bi,
					callValKey:   uint32(v.ID()),
					callee:       callee,
					crossPkg:     crossPkg,
					staticParams: staticParams,
				})

			case goir.OpTypeAssert:
				if sharedStd || v.AuxType() == 0 {
					continue
				}
				// Fold ONLY comma-ok assertions (targetT, bool, mem) to preserve exact
				// runtime.panicAssert semantics on non-comma-ok assertions.
				vt := v.Type()
				if !vt.IsTuple() || vt.NumTupleElems() != 3 ||
					vt.TupleElem(1).Kind() != goir.TypeBool || !vt.TupleElem(2).IsMemory() {
					continue
				}
				targetT := pkg.Type(v.AuxType())
				if !targetT.Valid() || targetT.Kind() == goir.TypeInterface {
					continue
				}
				if facts.CanRejectInterfaceTypeForPkg(pkgPath, goir.CanonicalTypeKey(targetT)) {
					if plan.deadTypeAsserts == nil {
						plan.deadTypeAsserts = make(map[uint32]deadTypeAssertRewrite)
					}
					plan.deadTypeAsserts[uint32(v.ID())] = deadTypeAssertRewrite{
						targetTID: vt.TupleElemID(0),
						boolTID:   vt.TupleElemID(1),
					}
				}
			}
		}
	}
	return plan
}
