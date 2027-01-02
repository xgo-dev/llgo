// Package inline implements Stage 4.2 unified intra- and cross-package
// cost-model inlining (single-block and multi-block CFG splicing) over a
// mutable working GoIR package (mirroring cmd/compile/internal/inline).
package inline

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// DefaultMaxCost mirrors cmd/compile/internal/inline's default inline budget.
const DefaultMaxCost int32 = 80

const (
	maxInlinesPerCaller      = 64
	maxCallerValueLimit      = 4096
	tinyLeafMaxCost          = 20
	smallLoopHelperMaxCost   = 45
	maxSmallInlinesPerCaller = 512
	maxSmallCallerValueLimit = 32768
	loopDepthBonusStep       = 20
	maxLoopDepthBonus        = 60
	thinWrapperMaxOps        = 10
	thinWrapperBudgetFactor  = 15
	thinWrapperMaxBudget     = 1200
	thinWrapperMaxCallSites  = 2
)

// BodyReader resolves a frozen cross-package callee function body by canonical
// symbol name from the L2 canonical GoIR cache (mirroring cmd/compile's
// importBodyReader). Stage 3 IPA stays strictly metadata-only; Stage 4 inline
// fetches callee IR bodies on demand through this callback, and ONLY expands a
// cross-package callee when it is recorded in ProgramFacts.InlineCandidate with
// a matching InlineBodyHash so L3 SliceHash caching remains sound.
type BodyReader func(sym string) (goir.Func, bool)

// Options configures inline budget, PGO hot-edge overrides, cross-package body
// lookup, cache reuse, and -m diagnostics.
type Options struct {
	Target          *target.Spec
	MaxCost         int32
	HotMaxCost      int32             // Optional budget for PGO-hot call sites (defaults to 4*MaxCost)
	OptimizeSize    bool              // -Os/-Oz: tighten inline budget and reject suspend/cold/alloc bloat
	MinSize         bool              // -Oz: tighter size-mode inline thresholds than -Os
	Race            bool              // -race: block inlining //go:norace callees into non-norace callers
	PGO             *pgo.Profile      // Optional parsed Go CPU pprof profile for hot-edge inlining
	HotEdges        map[string]uint64 // Optional PGO hotness weights keyed by "callerSym->calleeSym"
	ReadBody        BodyReader        // Resolves imported frozen callee bodies from L2 cache
	ReadRuntimeBody BodyReader        // Resolves audited tiny hot runtime helper bodies from package runtime
	Cache           *ssa.Cache
	Debug           int       // -m diagnostic verbosity (0=off)
	DiagWriter      io.Writer // Optional destination for -m diagnostics
}

// ComputeCost estimates the instruction/CFG inlining cost of fn over its
// reachable CFG (delegating to canonical goir.ComputeInlineCost).
func ComputeCost(fn goir.Func) int32 {
	return goir.ComputeInlineCost(fn)
}

// canMapCalleeTypes verifies without mutating pkg that every type referenced
// anywhere in callee's reachable CFG can be mapped into pkg; if not, optional
// inlining cleanly skips this call site rather than failing compilation.
func canMapCalleeTypes(typeIdx *goir.TypeMapper, callee goir.Func, cache *ssa.Cache) bool {
	checked := make(map[goir.TypeID]bool, 16)
	checkType := func(t goir.Type) bool {
		if !t.Valid() {
			return false
		}
		if res, ok := checked[t.ID()]; ok {
			return res
		}
		res := typeIdx.CanMap(t)
		checked[t.ID()] = res
		return res
	}
	dt := callee.DomTreeWithCache(cache)
	for _, bid := range dt.RPO() {
		cb := callee.Block(bid)
		for ci := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(ci))
			if cv.Op() == goir.OpInitMem || cv.Op() == goir.OpParam {
				continue
			}
			if goir.IsTupleWithTrailingMem(cv.Type()) {
				nRes := cv.Type().NumTupleElems() - 1
				for ri := range nRes {
					if !checkType(cv.Type().TupleElem(ri)) {
						return false
					}
				}
			} else if !checkType(cv.Type()) {
				return false
			}
			if cv.Op().UsesAuxType() && cv.AuxType() != 0 {
				t, ok := cv.AuxTypeHandle()
				if !ok || !checkType(t) {
					return false
				}
			}
		}
	}
	return true
}

// thinWrapperCallTarget reports whether caller is a single-block tail-forwarding
// wrapper: <= thinWrapperMaxOps pure/read-only setup ops ending in BlockRet,
// containing exactly one direct OpCall (no allocations, stores, other calls, or
// post-call computation), forwarding caller parameters when caller has any, and
// returning only call results, constants, or parameters. Flattening an
// intra-package callee into a thin forwarding wrapper eliminates an extra call
// hop and lets downstream passes specialize discarded results (e.g.
// single-result map lookup wrappers delegating to comma-ok implementations)
// without symbol hardcoding.
func thinWrapperCallTarget(caller goir.Func, liveBlks []bool) (ssa.ValueID, bool) {
	liveCount := 0
	for _, live := range liveBlks {
		if live {
			liveCount++
		}
	}
	if liveCount != 1 || caller.NumBlocks() == 0 {
		return ssa.NoValue, false
	}
	b0 := caller.Block(0)
	if b0.Kind() != goir.BlockRet {
		return ssa.NoValue, false
	}

	callID := ssa.NoValue
	nonPlumbing := 0
	for vi := range b0.NumValues() {
		v := caller.Value(b0.ValueID(vi))
		op := v.Op()
		cost := goir.OpInlineCost(op)
		if cost < 0 {
			return ssa.NoValue, false
		}
		if callID == ssa.NoValue {
			switch op {
			case goir.OpInitMem, goir.OpParam, goir.OpSelectN, goir.OpUndef,
				goir.OpConstInt, goir.OpConstFloat, goir.OpConstString, goir.OpConstNil,
				goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpConvert,
				goir.OpFieldAddr, goir.OpIndexAddr,
				goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
				goir.OpStringPtr, goir.OpStringLen,
				goir.OpLoad, goir.OpNilCheck:
			case goir.OpCall:
				callID = v.ID()
			default:
				return ssa.NoValue, false
			}
		} else {
			// After the single direct call, only result extraction and constant
			// return values (e.g. returning (res, nil)) are allowed.
			switch op {
			case goir.OpSelectN:
				if v.NumArgs() == 0 || v.ArgID(0) != callID {
					return ssa.NoValue, false
				}
			case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString, goir.OpConstNil, goir.OpUndef:
			default:
				return ssa.NoValue, false
			}
		}
		if cost > 0 {
			nonPlumbing++
			if nonPlumbing > thinWrapperMaxOps {
				return ssa.NoValue, false
			}
		}
	}
	if callID == ssa.NoValue {
		return ssa.NoValue, false
	}
	for ci := range b0.NumControls() {
		rid := b0.Control(ci)
		if rid == callID {
			continue
		}
		rv := caller.Value(rid)
		switch rv.Op() {
		case goir.OpSelectN:
			if rv.NumArgs() == 0 || rv.ArgID(0) != callID {
				return ssa.NoValue, false
			}
		case goir.OpParam, goir.OpConstInt, goir.OpConstFloat, goir.OpConstString, goir.OpConstNil, goir.OpUndef:
		default:
			return ssa.NoValue, false
		}
	}
	if caller.Sig().NumParams() > 0 && !callForwardsParam(caller, caller.Value(callID)) {
		return ssa.NoValue, false
	}
	return callID, true
}

// bottomUpFuncOrder returns defined function indices in pkg ordered callees
// before callers (postorder DFS over intra-package direct call edges) so
// transitive local inlining completes in a single forward pass, together with
// intra-package direct call counts and address-taken symbols.
func bottomUpFuncOrder(pkg *goir.Package) ([]int, map[string]int, map[string]bool) {
	n := pkg.NumFuncs()
	idxBySym := make(map[string]int, n)
	for i := range n {
		f := pkg.FuncAt(i)
		if f.IsDefined() {
			idxBySym[f.Sym()] = i
		}
	}
	adj := make([][]int, n)
	localCalls := make(map[string]int, n)
	localAddrTaken := make(map[string]bool)
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		for ri := range g.RelocsLen() {
			if sym := g.Reloc(ri).Sym; sym != "" {
				localAddrTaken[sym] = true
			}
		}
	}
	for i := range n {
		f := pkg.FuncAt(i)
		if !f.IsDefined() {
			continue
		}
		seen := make(map[int]bool)
		liveBlks := goir.ConstReachableBlocks(f)
		for bi := range f.NumBlocks() {
			if !liveBlks[bi] {
				continue
			}
			b := f.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case goir.OpCall:
					sym := v.SymName()
					if targetIdx, ok := idxBySym[sym]; ok {
						localCalls[sym]++
						if targetIdx != i && !seen[targetIdx] {
							seen[targetIdx] = true
							adj[i] = append(adj[i], targetIdx)
						}
					}
				case goir.OpCallIndirect:
					if sym, _, ok := resolveIndirectClosureCall(f, v); ok {
						if targetIdx, ok := idxBySym[sym]; ok {
							localCalls[sym]++
							if targetIdx != i && !seen[targetIdx] {
								seen[targetIdx] = true
								adj[i] = append(adj[i], targetIdx)
							}
						}
					}
				case goir.OpFuncAddr, goir.OpMakeClosure:
					if sym := v.SymName(); sym != "" {
						localAddrTaken[sym] = true
					}
				}
			}
		}
	}

	state := make([]uint8, n) // 0=unvisited, 1=visiting, 2=done
	order := make([]int, 0, n)
	type frame struct {
		fnIdx int
		edge  int
	}
	for root := range n {
		if state[root] != 0 || !pkg.FuncAt(root).IsDefined() {
			continue
		}
		state[root] = 1
		stack := []frame{{fnIdx: root}}
		for len(stack) > 0 {
			tos := len(stack) - 1
			u := stack[tos].fnIdx
			if stack[tos].edge < len(adj[u]) {
				v := adj[u][stack[tos].edge]
				stack[tos].edge++
				if state[v] == 0 {
					state[v] = 1
					stack = append(stack, frame{fnIdx: v})
				}
				continue
			}
			state[u] = 2
			order = append(order, u)
			stack = stack[:tos]
		}
	}
	return order, localCalls, localAddrTaken
}

// Run performs single-pass intra- and cross-package inlining (supporting both
// single-block and multi-block CFGs) inside the mutable working package pkg,
// cloning only caller functions that actually expand a callee (via
// fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("inline: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("inline: expected mutable working package from opt.Run")
	}
	if opts.OptimizeSize && pkg.Policy().IsRuntimePkg() {
		opts.OptimizeSize = false
		opts.MinSize = false
	}
	lim := resolveInlineLimits(opts)
	pgoProf := opts.PGO.WithIndexes()

	typeIdx := goir.NewTypeMapper(pkg)
	order, localCallCount, localAddrTaken := bottomUpFuncOrder(pkg)

	type crossPkgEntry struct {
		fn                  goir.Func
		cost                int32
		profile             calleeProfile
		eligible            bool
		suppressLoopPreempt bool
		runtimeHelper       bool
		noRace              bool
	}
	crossCache := make(map[string]crossPkgEntry)
	localProfileCache := make(map[string]calleeProfile)
	localDeferCostCache := make(map[string]int32)

	calleeCost := func(f goir.Func) (int32, calleeProfile) {
		info := analyzeCalleeProfile(f, facts, opts.OptimizeSize)
		return info.cost, info
	}

	wrapperMayRecover := func(f goir.Func) bool {
		if !f.Valid() || !f.IsWrapper() {
			return false
		}
		if facts != nil {
			if ff := facts.Func(f.Sym()); ff.Reachable() {
				return ff.MayRecover()
			}
		}
		return true
	}

	bodyHasher := goir.NewBodyHasher()
	resolveCallee := func(sym string) (callee goir.Func, cost int32, prof calleeProfile, crossPkg, suppressLoopPreempt, runtimeHelper, hasDefer, ok bool) {
		if rtcontract.IsLoweredBuiltin(sym, opts.Target) || isPureInitHelperSym(pkg.PkgPath(), sym) {
			return goir.Func{}, -1, calleeProfile{}, false, false, false, false, false
		}
		if local := pkg.Func(sym); local.Valid() {
			if local.IsNoInline() || local.HasUintptrEscapes() || wrapperMayRecover(local) {
				return goir.Func{}, -1, calleeProfile{}, false, false, false, false, false
			}
			if local.IsDefined() {
				sinfo, cached := localProfileCache[sym]
				if !cached {
					_, sinfo = calleeCost(local)
					localProfileCache[sym] = sinfo
				}
				c := sinfo.cost
				sup := local.SuppressLoopPreempt() || local.IsNoSplit()
				if c >= 0 {
					return local, c, sinfo, false, sup, false, false, true
				}
				if local.HasFeature(goir.FeatHasDefer) && (!opts.OptimizeSize || (localCallCount[sym] <= 1 && !local.IsExported() && !localAddrTaken[sym])) {
					dc, dcached := localDeferCostCache[sym]
					if !dcached {
						dc = computeLocalDeferInlineCost(pkg, local)
						localDeferCostCache[sym] = dc
					}
					if dc >= 0 {
						return local, dc, calleeProfile{cost: dc, fullCost: dc}, false, sup, false, true, true
					}
				}
				return goir.Func{}, -1, calleeProfile{}, false, false, false, false, false
			}
		}
		if ent, cached := crossCache[sym]; cached {
			return ent.fn, ent.cost, ent.profile, true, ent.suppressLoopPreempt, ent.runtimeHelper, false, ent.eligible
		}
		if opts.ReadRuntimeBody != nil && pkg.PkgPath() != "runtime" && rtcontract.IsCrossPkgInlineRuntimeSym(sym) {
			ent := crossPkgEntry{cost: -1}
			if facts == nil || !facts.Func(sym).MaySuspend() {
				if f, found := opts.ReadRuntimeBody(sym); found && f.Valid() && f.IsDefined() {
					if !f.IsNoInline() && !f.HasUintptrEscapes() && !f.HasLoops() &&
						canInlineRuntimeHelper(typeIdx, f) {
						if c, sinfo := calleeCost(f); c >= 0 {
							ent = crossPkgEntry{
								fn:                  f,
								cost:                c,
								profile:             sinfo,
								eligible:            true,
								suppressLoopPreempt: true,
								runtimeHelper:       true,
							}
						}
					}
				}
			}
			crossCache[sym] = ent
			return ent.fn, ent.cost, ent.profile, true, ent.suppressLoopPreempt, ent.runtimeHelper, false, ent.eligible
		}
		if opts.ReadBody == nil {
			return goir.Func{}, -1, calleeProfile{}, true, false, false, false, false
		}
		// Cross-package inlining MUST consult the exact IPA InlineCandidate table
		// hashed into ProgramFacts.SliceHash and verify the body digest matches.
		ent := crossPkgEntry{cost: -1}
		cand, recorded := facts.InlineCandidate(sym)
		if recorded && cand.InlineBodyHash != ([32]byte{}) {
			if f, found := opts.ReadBody(sym); found && f.Valid() && f.IsDefined() {
				if !f.IsNoInline() && !f.HasUintptrEscapes() && !f.SkipCrossPkgInline() && !wrapperMayRecover(f) &&
					bodyHasher.Hash(f) == cand.InlineBodyHash {
					if c, sinfo := calleeCost(f); c >= 0 && canMapCalleeTypes(typeIdx, f, opts.Cache) {
						sup := cand.SuppressLoopPreempt || f.SuppressLoopPreempt() || f.IsNoSplit()
						ent = crossPkgEntry{fn: f, cost: c, profile: sinfo, eligible: true, suppressLoopPreempt: sup, noRace: cand.IsNoRace || f.IsNoRace()}
					}
				}
			}
		}
		crossCache[sym] = ent
		return ent.fn, ent.cost, ent.profile, true, ent.suppressLoopPreempt, ent.runtimeHelper, false, ent.eligible
	}

	budgetForSite := func(callerSym string, callLine int64, callee goir.Func, loopDepth int, crossPkg, isThinWrapperCall bool) (int32, bool) {
		calleeSym := callee.Sym()
		budget := lim.maxCost
		if loopDepth > 0 && lim.loopDepthBonusStep > 0 {
			bonus := min(int32(loopDepth)*lim.loopDepthBonusStep, lim.maxLoopDepthBonus)
			budget += bonus
		}
		pgoBudget := applyPGOBudget(pgoProf, opts.HotEdges, callerSym, callLine, calleeSym, lim.maxCost, lim.hotMaxCost, budget)
		isPGOHot := pgoBudget > budget
		budget = pgoBudget
		if isThinWrapperCall && !crossPkg && localCallCount[calleeSym] <= lim.thinWrapperMaxCallSites {
			wrapperBudget := min(lim.maxCost*lim.thinWrapperBudgetFactor, lim.thinWrapperMaxBudget)
			if wrapperBudget > budget {
				budget = wrapperBudget
			}
		}
		budget = singleUseLoopHelperBudget(callee, crossPkg, localCallCount[calleeSym], localAddrTaken[calleeSym], loopDepth, lim, budget, facts)
		return budget, isPGOHot
	}

	pkgSuppressLoopPreempt := pkg.Policy().SuppressLoopPreempt()

	canInlineSite := func(caller goir.Func, callVal goir.Value, argOffset int, callee goir.Func, cost int32, prof calleeProfile, loopDepth int, crossPkg, calleeSuppressLoopPreempt, isThinWrapperCall, isColdSite bool, nonLoopInCaller int) bool {
		if callee.Sym() == caller.Sym() {
			return false
		}
		// Never inline a non-wrapper callee into a recover-capable transparent
		// EH wrapper (would erase the user callee's frame boundary and allow an
		// indirect recover() to falsely match the outer panic), and never inline
		// a recover-capable transparent wrapper into a caller (would inject
		// ehEnterWrap into the caller's own frame).
		if wrapperMayRecover(caller) || wrapperMayRecover(callee) {
			return false
		}
		// Preserve //go:nowritebarrier* boundaries whenever callee has WB ops,
		// and preserve //go:norace under -race (never inline norace into instrumented).
		if caller.IsNoWriteBarrier() != callee.IsNoWriteBarrier() && funcHasWriteBarrierOp(callee) {
			return false
		}
		if opts.Race && !caller.IsNoRace() && (callee.IsNoRace() || (crossPkg && crossCache[callee.Sym()].noRace)) {
			return false
		}
		if pkg.PkgPath() == "runtime" && callee.IsNoSplit() && !caller.IsNoSplit() && funcHasOpAlloc(callee) {
			return false
		}
		// Never inline a loop-bearing callee that suppresses loop preemption
		// (//go:nosplit, //go:nowritebarrier*, //go:systemstack, internal/bytealg,
		// etc.) into a caller where downstream preempt would insert loop polls.
		if calleeSuppressLoopPreempt && callee.HasLoops() &&
			!(pkgSuppressLoopPreempt || caller.SuppressLoopPreempt() || caller.IsNoSplit()) {
			return false
		}
		callLine := int64(callVal.Loc().Line)
		budget, isPGOHot := budgetForSite(caller.Sym(), callLine, callee, loopDepth, crossPkg, isThinWrapperCall)
		initColdSite := isInitCaller(pkg.PkgPath(), caller.Sym()) && loopDepth == 0
		budget = siteInlineBudget(caller, callVal, argOffset, callee, prof, siteInlineContext{
			optimizeSize:    opts.OptimizeSize,
			minSize:         opts.MinSize,
			crossPkg:        crossPkg,
			addrTaken:       localAddrTaken[callee.Sym()],
			isThinWrapper:   isThinWrapperCall,
			isInitColdSite:  initColdSite,
			isColdSite:      isColdSite,
			isPGOHot:        isPGOHot,
			loopDepth:       loopDepth,
			localCalls:      localCallCount[callee.Sym()],
			nonLoopInCaller: nonLoopInCaller,
		}, budget, facts)
		if initColdSite {
			cost = prof.fullCost
		}
		if cost < 0 || cost > budget {
			return false
		}
		sig := callee.Sig()
		if sig.NumParams() != callVal.NumArgs()-argOffset {
			return false
		}
		for i := range sig.NumParams() {
			if !sig.Param(i).Identical(caller.Value(callVal.ArgID(i + argOffset)).Type()) {
				return false
			}
		}
		callResults := 0
		if callVal.Type().IsTuple() {
			callResults = callVal.Type().NumTupleElems() - 1
		}
		if sig.NumResults() != callResults {
			return false
		}
		for i := range callResults {
			if !sig.Result(i).Identical(callVal.Type().TupleElem(i)) {
				return false
			}
		}
		return true
	}

	type inlineTarget struct {
		callee        goir.Func
		crossPkg      bool
		runtimeHelper bool
		captures      []ssa.ValueID
		envPlan       *closureEnvPlan
	}

	// Main bottom-up inlining pass: expands intra-package callees, known-local
	// indirect closures, IPA-recorded cross-package InlineCandidates, and tiny
	// (<= 25 cost) audited runtime linkname wrappers.
	for _, fi := range order {
		inlinedTotal := 0
		for round := range 3 {
			caller := pkg.FuncAt(fi)
			if !caller.IsDefined() || !caller.HasFeature(goir.FeatHasDirectCall|goir.FeatHasIndirectCall) {
				break
			}

			dt := caller.DomTreeWithCache(opts.Cache)
			loopInfo := caller.LoopInfoWithCache(opts.Cache)
			liveBlks := goir.ConstReachableBlocks(caller)
			callerColdFunc := isColdStartupOrErrorFunc(pkg.PkgPath(), caller.Sym())
			callerColdBlks := classifyCallerColdBlocks(caller, liveBlks, loopInfo)
			wrapperCallID, isThinWrapper := ssa.NoValue, false
			if round == 0 {
				wrapperCallID, isThinWrapper = thinWrapperCallTarget(caller, liveBlks)
			}
			// Count repeated non-loop direct calls per callee inside caller so
			// panic-bearing error helpers called >= 3 times (e.g. switch error
			// arms in a validator) are not multiplied across the caller and do
			// not bloat the caller past DefaultMaxCost for its own callers.
			nonLoopCallCounts := countNonLoopDirectCalls(caller, dt, liveBlks, loopInfo)
			sites := make(map[ssa.ValueID]inlineTarget)
			estValues := caller.NumValues()
			callerHasDefer := caller.HasFeature(goir.FeatHasDefer)
			for _, bid := range dt.RPO() {
				if !liveBlks[bid] {
					continue
				}
				b := caller.Block(bid)
				depth := loopInfo.LoopDepth(bid)
				isColdSite := depth == 0 && (callerColdFunc || callerColdBlks[bid])
				for vi := range b.NumValues() {
					v := caller.Value(b.ValueID(vi))
					if inlinedTotal+len(sites) >= lim.maxTinyLeafInlines || estValues >= lim.maxTinyLeafCallerValues {
						break
					}
					overCap := inlinedTotal+len(sites) >= lim.maxInlinesPerCaller || estValues >= lim.maxCallerValueLimit
					overCapCostLimit := lim.tinyLeafMaxCost
					if depth > 0 {
						overCapCostLimit = lim.smallLoopHelperMaxCost
					}
					if v.Op() == goir.OpCallIndirect {
						sym, caps, matched := resolveIndirectClosureCall(caller, v)
						if !matched {
							continue
						}
						callee, cost, sinfo, crossPkg, calleeSuppress, isRuntimeHelper, calleeHasDefer, ok := resolveCallee(sym)
						if !ok || crossPkg || isRuntimeHelper {
							continue
						}
						if overCap && (cost > overCapCostLimit || callee.HasLoops() || calleeHasDefer) {
							continue
						}
						if calleeHasDefer && (callerHasDefer || caller.IsNoSplit() || depth > 0 || blockInCycle(caller, liveBlks, bid)) {
							continue
						}
						if !canInlineSite(caller, v, 1, callee, cost, sinfo, depth, false, calleeSuppress, false, isColdSite, nonLoopCallCounts[callee.Sym()]) {
							continue
						}
						capTypes := make([]goir.Type, len(caps))
						for ci, cid := range caps {
							capTypes[ci] = caller.Value(cid).Type()
						}
						envPlan, envOK := analyzeCalleeClosureEnv(callee, capTypes)
						if !envOK {
							continue
						}
						if calleeHasDefer {
							callerHasDefer = true
						}
						sites[v.ID()] = inlineTarget{callee: callee, captures: caps, envPlan: envPlan}
						estValues += callee.NumValues()
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: inlining local closure call to %s\n", caller.Sym(), callee.Sym())
						}
						continue
					}
					if v.Op() != goir.OpCall {
						continue
					}
					callee, cost, sinfo, crossPkg, calleeSuppress, isRuntimeHelper, calleeHasDefer, ok := resolveCallee(v.SymName())
					if !ok {
						continue
					}
					if calleeHasDefer && (callerHasDefer || caller.IsNoSplit() || depth > 0 || blockInCycle(caller, liveBlks, bid)) {
						continue
					}
					if overCap && (cost > overCapCostLimit || callee.HasLoops() || calleeHasDefer) {
						continue
					}
					if isRuntimeHelper && cost > lim.runtimeHelperMaxCost {
						continue
					}
					// Follow-up rounds expand only newly revealed thin cross-package wrappers
					// (e.g. sha256.New -> fips140/sha256.New, bufio.ReadString -> Builder.String).
					if round > 0 && (!crossPkg || cost > lim.followUpRoundMaxCost) {
						continue
					}
					isWrapperSite := isThinWrapper && v.ID() == wrapperCallID
					if canInlineSite(caller, v, 0, callee, cost, sinfo, depth, crossPkg, calleeSuppress, isWrapperSite, isColdSite, nonLoopCallCounts[callee.Sym()]) {
						if calleeHasDefer {
							callerHasDefer = true
						}
						sites[v.ID()] = inlineTarget{callee: callee, crossPkg: crossPkg, runtimeHelper: isRuntimeHelper}
						estValues += callee.NumValues()
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: inlining call to %s\n", caller.Sym(), callee.Sym())
						}
					}
				}
			}
			if len(sites) == 0 {
				break
			}
			inlinedTotal += len(sites)

			if err := inlineCallerCFG(pkg, typeIdx, caller, dt, func(callID ssa.ValueID) (goir.Func, bool, bool, []ssa.ValueID, *closureEnvPlan, bool) {
				t, ok := sites[callID]
				return t.callee, t.crossPkg, t.runtimeHelper, t.captures, t.envPlan, ok
			}); err != nil {
				return err
			}
			// Invalidate cached profile of caller since its body just expanded for upstream callers.
			delete(localProfileCache, caller.Sym())
			delete(localDeferCostCache, caller.Sym())
		}
	}

	// Final pass: expand remaining audited tiny hot runtime helpers (such as
	// runtime.rtSyncProcPin / runtime.rtSyncProcUnpin revealed via linkname
	// wrappers) after local callers have already inlined small wrappers like
	// sync.Pool.pin.
	if opts.ReadRuntimeBody != nil && pkg.PkgPath() != "runtime" {
		for _, fi := range order {
			for range 2 {
				caller := pkg.FuncAt(fi)
				if !caller.IsDefined() || !caller.HasFeature(goir.FeatHasDirectCall) {
					break
				}
				dt := caller.DomTreeWithCache(opts.Cache)
				liveBlks := goir.ConstReachableBlocks(caller)
				sites := make(map[ssa.ValueID]inlineTarget)
				estValues := caller.NumValues()
				for _, bid := range dt.RPO() {
					if !liveBlks[bid] {
						continue
					}
					b := caller.Block(bid)
					for vi := range b.NumValues() {
						v := caller.Value(b.ValueID(vi))
						if v.Op() != goir.OpCall || !rtcontract.IsCrossPkgInlineRuntimeSym(v.SymName()) {
							continue
						}
						if len(sites) >= lim.maxInlinesPerCaller || estValues >= lim.maxCallerValueLimit {
							break
						}
						callee, cost, sinfo, crossPkg, calleeSuppress, isRuntimeHelper, _, ok := resolveCallee(v.SymName())
						if !ok || !isRuntimeHelper {
							continue
						}
						if canInlineSite(caller, v, 0, callee, cost, sinfo, 0, crossPkg, calleeSuppress, false, false, 0) {
							sites[v.ID()] = inlineTarget{callee: callee, crossPkg: crossPkg, runtimeHelper: true}
							estValues += callee.NumValues()
							if opts.Debug > 0 && opts.DiagWriter != nil {
								fmt.Fprintf(opts.DiagWriter, "%s: inlining runtime helper %s\n", caller.Sym(), callee.Sym())
							}
						}
					}
				}
				if len(sites) == 0 {
					break
				}
				if err := inlineCallerCFG(pkg, typeIdx, caller, dt, func(callID ssa.ValueID) (goir.Func, bool, bool, []ssa.ValueID, *closureEnvPlan, bool) {
					t, ok := sites[callID]
					return t.callee, t.crossPkg, t.runtimeHelper, nil, nil, ok
				}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
