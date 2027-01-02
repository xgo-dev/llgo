package inline

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DefaultSizeMaxCost is the GoIR inline cost budget for single-use private
// intra-package helpers under -Os/-Oz (where inlining eliminates the callee
// definition completely without duplicating machine code).
const DefaultSizeMaxCost int32 = 64

const (
	// sizeSharedMaxCost caps multi-use, exported, and cross-package inlining
	// under -Os/-Oz to tiny getters/constructors/leaf helpers whose body is
	// comparable to or smaller than a call sequence. Keeping
	// sizeTinyLeafMaxCost aligned with sizeSharedMaxCost prevents a caller
	// (such as internal/runtime/maps putSlotSmall / mapassign) from hitting the
	// per-caller cap mid-function and leaving one un-inlined pointer-receiver
	// accessor that forces a local struct onto the heap.
	sizeSharedMaxCost            = 14
	sizeOptLeafMaxCost           = 10
	sizeOptPrivatePtrLeafMaxCost = 16
	sizeOptPrivatePtrCallMaxCost = 18
	sizeOptForwardWrapperMaxCost = 6
	minSizeDefaultMaxCost        = 32
	minSizeSharedMaxCost         = 6
	sizeFastPathGuardMaxCost     = 24
	sizeDevirtWrapperMaxCost     = 36
	sizeLocalClosureSuspMaxCost  = 100
	sizeMaxInlinesPerCaller      = 24
	sizeMaxCallerValueLimit      = 2048
	sizeTinyLeafMaxCost          = sizeOptLeafMaxCost
	sizeMaxTinyLeafInlines       = 64
	sizeMaxTinyLeafCallerValues  = 4096
	sizeThinWrapperBudgetFactor  = 2
	sizeThinWrapperMaxBudget     = 64
	sizeThinWrapperMaxCallSites  = 1
	sizeFollowUpRoundMaxCost     = sizeSharedMaxCost
	sizeRuntimeHelperMaxCost     = 15
	singleUseLoopHelperMaxCost   = 240
	// Hot/cold -O2 non-loop duplication limits (never applied inside loops,
	// PGO-hot sites, single-use private helpers, or thin forwarding wrappers).
	o2NonLoopSuspMaxFullCost  = 24
	o2NonLoopAllocMaxFullCost = 32
)

type inlinePolicyLimits struct {
	maxCost                 int32
	hotMaxCost              int32
	maxInlinesPerCaller     int
	maxCallerValueLimit     int
	tinyLeafMaxCost         int32
	smallLoopHelperMaxCost  int32
	maxTinyLeafInlines      int
	maxTinyLeafCallerValues int
	loopDepthBonusStep      int32
	maxLoopDepthBonus       int32
	thinWrapperBudgetFactor int32
	thinWrapperMaxBudget    int32
	thinWrapperMaxCallSites int
	singleUseLoopMaxCost    int32
	followUpRoundMaxCost    int32
	runtimeHelperMaxCost    int32
}

func resolveInlineLimits(opts Options) inlinePolicyLimits {
	if opts.OptimizeSize || opts.MinSize {
		mc := opts.MaxCost
		if mc <= 0 {
			mc = DefaultSizeMaxCost
			if opts.MinSize {
				mc = minSizeDefaultMaxCost
			}
		}
		hmc := opts.HotMaxCost
		if hmc <= 0 {
			hmc = mc * 2
		}
		tinyLeaf, followUp := int32(sizeTinyLeafMaxCost), int32(sizeFollowUpRoundMaxCost)
		if opts.MinSize {
			tinyLeaf, followUp = minSizeSharedMaxCost, minSizeSharedMaxCost
		}
		return inlinePolicyLimits{
			maxCost:                 mc,
			hotMaxCost:              hmc,
			maxInlinesPerCaller:     sizeMaxInlinesPerCaller,
			maxCallerValueLimit:     sizeMaxCallerValueLimit,
			tinyLeafMaxCost:         tinyLeaf,
			smallLoopHelperMaxCost:  tinyLeaf,
			maxTinyLeafInlines:      sizeMaxTinyLeafInlines,
			maxTinyLeafCallerValues: sizeMaxTinyLeafCallerValues,
			loopDepthBonusStep:      0,
			maxLoopDepthBonus:       0,
			thinWrapperBudgetFactor: sizeThinWrapperBudgetFactor,
			thinWrapperMaxBudget:    sizeThinWrapperMaxBudget,
			thinWrapperMaxCallSites: sizeThinWrapperMaxCallSites,
			followUpRoundMaxCost:    followUp,
			runtimeHelperMaxCost:    sizeRuntimeHelperMaxCost,
		}
	}
	mc := opts.MaxCost
	if mc <= 0 {
		mc = DefaultMaxCost
	}
	hmc := opts.HotMaxCost
	if hmc <= 0 {
		hmc = mc * 4
	}
	return inlinePolicyLimits{
		maxCost:                 mc,
		hotMaxCost:              hmc,
		maxInlinesPerCaller:     maxInlinesPerCaller,
		maxCallerValueLimit:     maxCallerValueLimit,
		tinyLeafMaxCost:         tinyLeafMaxCost,
		smallLoopHelperMaxCost:  smallLoopHelperMaxCost,
		maxTinyLeafInlines:      maxSmallInlinesPerCaller,
		maxTinyLeafCallerValues: maxSmallCallerValueLimit,
		loopDepthBonusStep:      loopDepthBonusStep,
		maxLoopDepthBonus:       maxLoopDepthBonus,
		thinWrapperBudgetFactor: thinWrapperBudgetFactor,
		thinWrapperMaxBudget:    thinWrapperMaxBudget,
		thinWrapperMaxCallSites: thinWrapperMaxCallSites,
		singleUseLoopMaxCost:    singleUseLoopHelperMaxCost,
		followUpRoundMaxCost:    25,
		runtimeHelperMaxCost:    25,
	}
}

type calleeProfile struct {
	cost                 int32 // Effective inline cost (-O2 excludes cold panic blocks; -Os charges full CFG)
	fullCost             int32 // Full CFG cost including cold panic blocks
	callCount            int
	maySuspend           bool
	hasDirectSuspend     bool
	hasColdOrAlloc       bool
	hasPanicOrCold       bool
	hasContainerAlloc    bool
	hasWriteBarrier      bool
	hasHeapAlloc         bool
	hasSizeAlloc         bool
	hasTrapCheck         bool
	hasIfaceBox          bool
	hasIfaceCall         bool
	hasLocalIfaceSrc     bool
	guardedFuncParamMask uint64
}

// analyzeCalleeProfile evaluates hot cost, full code-size cost, and anti-bloat
// traits of fn in a single RPO pass shared by both -O2 and -Os/-Oz:
//   - cost mirrors goir.ComputeInlineCost at -O2 (excluding cold panic blocks
//     from hot-path budget) and charges full CFG cost under -Os/-Oz.
//   - fullCost always includes cold blocks so -O2 cold/repeated/non-loop
//     duplication rules can see true machine-code bloat.
//   - maySuspend, hasColdOrAlloc, hasContainerAlloc, and hasIfaceBox capture
//     coroutine splitting and convT/makeslice duplication traits.
func analyzeCalleeProfile(fn goir.Func, facts *ipa.ProgramFacts, optimizeSize bool) calleeProfile {
	if !fn.Valid() || !fn.IsDefined() {
		return calleeProfile{cost: -1, fullCost: -1}
	}
	rpo := fn.DomTree().RPO()
	liveBlks := goir.ConstReachableBlocks(fn)
	coldBlks := goir.ColdPanicBlocks(fn, liveBlks)
	if len(coldBlks) > 0 && coldBlks[0] {
		return calleeProfile{cost: -1, fullCost: -1}
	}

	isRuntimeNoSplit := fn.IsNoSplit() && fn.SkipCrossPkgInline()
	var info calleeProfile
	factsKnown := facts != nil && facts.Func(fn.Sym()).Reachable()
	if factsKnown && facts.Func(fn.Sym()).MaySuspend() {
		info.maySuspend = true
	}

	hasRet := false
	callCount := 0
	for idx, bid := range rpo {
		if !liveBlks[bid] {
			continue
		}
		b := fn.Block(bid)
		if b.Kind() == goir.BlockRet {
			hasRet = true
		}
		isCold := coldBlks[bid]
		if isCold {
			info.hasColdOrAlloc = true
			info.hasPanicOrCold = true
		}
		if idx > 0 {
			info.fullCost += 2
			if optimizeSize || !isCold {
				info.cost += 2
			}
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			op := v.Op()
			c := goir.OpInlineCost(op)
			if c < 0 {
				return calleeProfile{cost: -1, fullCost: -1}
			}
			switch op {
			case goir.OpNilCheck:
				if v.HasFlag(goir.FlagNonNil) || isRuntimeNoSplit {
					c = 0
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if v.HasFlag(goir.FlagInBounds) || isRuntimeNoSplit {
					c = 0
				} else {
					info.hasTrapCheck = true
				}
			case goir.OpTypeAssert:
				info.hasTrapCheck = true
			case goir.OpPanic:
				info.hasColdOrAlloc = true
				info.hasPanicOrCold = true
			case goir.OpMakeIface:
				info.hasLocalIfaceSrc = true
				if v.NumArgs() > 0 && isBoxingMakeIface(v) {
					info.hasIfaceBox = true
				}
			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(1).Type().HasPointers() {
					info.hasWriteBarrier = true
				}
			case goir.OpSliceCopy:
				if v.NumArgs() >= 1 {
					t := v.Arg(0).Type()
					if t.Kind() == goir.TypeSlice && t.Elem().HasPointers() {
						info.hasWriteBarrier = true
					}
				}
			case goir.OpHeapAlloc:
				info.hasHeapAlloc = true
			case goir.OpSliceAppend, goir.OpStringConcat, goir.OpMapDelete, goir.OpMapClear:
				info.hasSizeAlloc = true
			case goir.OpMapAssign:
				info.hasWriteBarrier = true
				info.hasSizeAlloc = true
			case goir.OpSliceMake, goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure:
				info.hasColdOrAlloc = true
				info.hasContainerAlloc = true
				info.hasSizeAlloc = true
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
				if !v.HasFlag(goir.FlagNonBlock) {
					info.maySuspend = true
					info.hasDirectSuspend = true
				}
			case goir.OpGoSpawn:
				info.hasColdOrAlloc = true
				info.hasPanicOrCold = true
			case goir.OpPreemptCheck:
				if !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock) {
					info.maySuspend = true
					info.hasDirectSuspend = true
				}
			case goir.OpIfaceCall, goir.OpCallIndirect:
				callCount++
				if op == goir.OpIfaceCall {
					info.hasIfaceCall = true
				}
				if facts != nil && !factsKnown {
					info.maySuspend = true
				}
			case goir.OpForeignCall:
				callCount++
			case goir.OpCall:
				sym := v.SymName()
				if sym == "internal/abi.NoEscape" {
					c = 0
				} else if rtcontract.HasHardwareIntrinsic(sym, nil) {
					c = 1
				} else {
					callCount++
					if goir.IsNoReturnTrapSym(sym) {
						info.hasColdOrAlloc = true
						info.hasPanicOrCold = true
					}
					if facts != nil && facts.Func(sym).Reachable() && facts.Func(sym).MaySuspend() {
						info.maySuspend = true
						info.hasDirectSuspend = true
					} else if callReturnsInterface(v) {
						info.hasLocalIfaceSrc = true
					}
				}
			}
			info.fullCost += c
			if optimizeSize || !isCold || op == goir.OpGoSpawn || op == goir.OpChanSelect {
				info.cost += c
			}
		}
	}
	if !hasRet {
		return calleeProfile{cost: -1, fullCost: -1}
	}
	info.callCount = callCount
	if callCount >= 2 {
		info.hasColdOrAlloc = true
	}
	if fn.HasLoops() {
		info.cost += 20
		info.fullCost += 20
	} else if !info.hasPanicOrCold && !info.hasContainerAlloc && info.callCount <= 2 && info.fullCost <= sizeFastPathGuardMaxCost {
		info.guardedFuncParamMask = computeGuardedFuncParamMask(fn, rpo, liveBlks, facts)
	}
	return info
}

// computeGuardedFuncParamMask returns a bitmask of TypeFunc parameter indices
// of fn for which there exists a non-suspending fast path from entry to a
// BlockRet that never references the parameter (e.g., sync.Once.Do's atomic
// fast-path guard around a slow-path call consuming closure f).
func computeGuardedFuncParamMask(fn goir.Func, rpo []ssa.BlockID, liveBlks []bool, facts *ipa.ProgramFacts) uint64 {
	sig := fn.Sig()
	if !sig.Valid() || fn.NumBlocks() < 2 {
		return 0
	}
	var funcParamMask uint64
	nParams := min(sig.NumParams(), 64)
	for i := range nParams {
		if sig.Param(i).Kind() == goir.TypeFunc {
			funcParamMask |= 1 << uint(i)
		}
	}
	if funcParamMask == 0 {
		return 0
	}
	nBlks := fn.NumBlocks()
	blkSusp := make([]bool, nBlks)
	blkParamUse := make([]uint64, nBlks)
	valParamMask := make([]uint64, fn.NumValues())
	for _, bid := range rpo {
		if !liveBlks[bid] {
			continue
		}
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpParam {
				if idx := v.AuxInt(); idx >= 0 && idx < int64(nParams) && (funcParamMask&(1<<uint(idx))) != 0 {
					valParamMask[v.ID()] = 1 << uint(idx)
				}
			}
		}
	}
	for _, bid := range rpo {
		if !liveBlks[bid] {
			continue
		}
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			op := v.Op()
			var useMask uint64
			for ai := range v.NumArgs() {
				if m := valParamMask[v.ArgID(ai)]; m != 0 {
					useMask |= m
				}
			}
			if useMask != 0 {
				blkParamUse[bid] |= useMask
				switch op {
				case goir.OpConvert, goir.OpPhi, goir.OpSelectN, goir.OpMakeTuple:
					if !v.IsMemory() {
						valParamMask[v.ID()] |= useMask
					}
				}
			}
			switch op {
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
				if !v.HasFlag(goir.FlagNonBlock) {
					blkSusp[bid] = true
				}
			case goir.OpPreemptCheck:
				if !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock) {
					blkSusp[bid] = true
				}
			case goir.OpIfaceCall, goir.OpCallIndirect:
				blkSusp[bid] = true
			case goir.OpCall:
				sym := v.SymName()
				if facts != nil && facts.Func(sym).Reachable() && facts.Func(sym).MaySuspend() {
					blkSusp[bid] = true
				}
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); int(cid) >= 0 && int(cid) < len(valParamMask) {
				blkParamUse[bid] |= valParamMask[cid]
			}
		}
	}
	if blkSusp[0] {
		return 0
	}
	var guarded uint64
	visited := make([]bool, nBlks)
	queue := make([]ssa.BlockID, 0, nBlks)
	for pi := range nParams {
		bit := uint64(1) << uint(pi)
		if funcParamMask&bit == 0 || blkParamUse[0]&bit != 0 {
			continue
		}
		clear(visited)
		visited[0] = true
		queue = append(queue[:0], 0)
		foundFastRet := false
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			b := fn.Block(cur)
			if b.Kind() == goir.BlockRet {
				foundFastRet = true
				break
			}
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if !liveBlks[succ] || visited[succ] || blkSusp[succ] || blkParamUse[succ]&bit != 0 {
					continue
				}
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
		if foundFastRet {
			guarded |= bit
		}
	}
	return guarded
}

// callPassesLocalClosure reports whether callVal passes a locally constructed
// OpMakeClosure value in any parameter slot selected by paramMask, skipping
// argOffset leading operands (e.g. 1 for OpCallIndirect's callee operand).
func callPassesLocalClosure(caller goir.Func, callVal goir.Value, argOffset int, paramMask uint64) bool {
	if paramMask == 0 || argOffset < 0 || argOffset >= callVal.NumArgs() {
		return false
	}
	nParams := min(callVal.NumArgs()-argOffset, 64)
	for pi := range nParams {
		if paramMask&(1<<uint(pi)) == 0 {
			continue
		}
		v := caller.Value(callVal.ArgID(pi + argOffset))
		for range 4 {
			if !v.Valid() {
				break
			}
			switch v.Op() {
			case goir.OpMakeClosure:
				return true
			case goir.OpSelectN, goir.OpConvert:
				if v.NumArgs() == 0 {
					v = goir.Value{}
					continue
				}
				v = caller.Value(v.ArgID(0))
			default:
				v = goir.Value{}
			}
		}
	}
	return false
}

func callReturnsInterface(v goir.Value) bool {
	t := v.Type()
	if !t.Valid() {
		return false
	}
	if t.Kind() == goir.TypeInterface {
		return true
	}
	if t.IsTuple() {
		for i := range t.NumTupleElems() {
			if e := t.TupleElem(i); e.Valid() && e.Kind() == goir.TypeInterface {
				return true
			}
		}
	}
	return false
}

func funcHasPointerParam(fn goir.Func) bool {
	sig := fn.Sig()
	if !sig.Valid() {
		return false
	}
	for i := range sig.NumParams() {
		if sig.Param(i).HasPointers() {
			return true
		}
	}
	return false
}

// funcMaySuspendQuick reports whether caller already suspends (via IPA facts or
// local blocking ops), so we never turn a non-suspending caller into a
// suspending coroutine under -Os/-Oz.
func funcMaySuspendQuick(fn goir.Func, facts *ipa.ProgramFacts) bool {
	if facts != nil && facts.Func(fn.Sym()).Reachable() {
		return facts.Func(fn.Sym()).MaySuspend()
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
				if !v.HasFlag(goir.FlagNonBlock) {
					return true
				}
			case goir.OpPreemptCheck:
				if !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock) {
					return true
				}
			}
		}
	}
	return false
}

// siteInlineContext bundles call-site hot/cold context for the unified -O2/-Os
// site inline policy.
type siteInlineContext struct {
	optimizeSize    bool
	minSize         bool
	crossPkg        bool
	addrTaken       bool
	isThinWrapper   bool
	isInitColdSite  bool
	isColdSite      bool
	isPGOHot        bool
	loopDepth       int
	localCalls      int
	nonLoopInCaller int
}

// siteInlineBudget returns the effective inline budget for a call site, or -1
// if the site must not be inlined under the unified -O2/-Os hot/cold policy.
func siteInlineBudget(
	caller goir.Func,
	callVal goir.Value,
	argOffset int,
	callee goir.Func,
	info calleeProfile,
	ctx siteInlineContext,
	baseBudget int32,
	facts *ipa.ProgramFacts,
) int32 {
	if info.cost < 0 {
		return -1
	}
	if ctx.isInitColdSite {
		if info.maySuspend || info.hasColdOrAlloc || callee.HasLoops() {
			return -1
		}
		return min(baseBudget, sizeSharedMaxCost)
	}
	singleUsePrivate := !ctx.crossPkg && !callee.IsExported() && ctx.localCalls == 1
	// Compact straight-line interface wrappers (e.g. crypto/sha256.Sum256 /
	// Sum224) have no local blocking ops or direct suspending calls; IPA marks
	// them MaySuspend only conservatively through OpIfaceCall (e.g. hash.Hash).
	// Inlining them exposes concrete constructor types to devirtualization,
	// eliminating both caller heap allocations and spurious coroutine splitting.
	isDevirtWrapper := info.hasIfaceCall && info.hasLocalIfaceSrc && !info.hasDirectSuspend && !info.hasPanicOrCold &&
		!info.hasContainerAlloc && !callee.HasLoops() && info.callCount <= 3
	// Compact fast-path closure guards (e.g. sync.Once.Do) bypass a slow-path
	// closure parameter on the non-suspending fast path. Inlining them at sites
	// passing a local OpMakeClosure lets escape analysis sink both the closure
	// and its read-only capture cells into the cold branch, eliminating fast-path
	// allocations as well as dstack/EH plumbing that would otherwise bloat -Os.
	isFastPathClosureGuard := info.guardedFuncParamMask != 0 &&
		!info.hasPanicOrCold && !info.hasContainerAlloc && !callee.HasLoops() &&
		info.callCount <= 2 && info.fullCost <= sizeFastPathGuardMaxCost &&
		callPassesLocalClosure(caller, callVal, argOffset, info.guardedFuncParamMask)

	if ctx.optimizeSize || ctx.minSize {
		sizeSingleUsePrivate := singleUsePrivate && !ctx.addrTaken
		if info.maySuspend {
			if isDevirtWrapper {
				return min(baseBudget, sizeDevirtWrapperMaxCost)
			}
			if ctx.loopDepth > 0 || !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
				return -1
			}
			if isFastPathClosureGuard {
				return min(baseBudget, sizeFastPathGuardMaxCost)
			}
			if sizeSingleUsePrivate {
				return baseBudget
			}
			isLocalClosure := !ctx.crossPkg && strings.Contains(callee.Sym(), "$func")
			if !ctx.minSize && isLocalClosure && ctx.localCalls <= 2 && !info.hasPanicOrCold {
				return max(baseBudget, sizeLocalClosureSuspMaxCost)
			}
			return -1
		}
		if sizeSingleUsePrivate {
			return baseBudget
		}
		if isDevirtWrapper {
			return min(baseBudget, sizeDevirtWrapperMaxCost)
		}
		if isFastPathClosureGuard {
			return min(baseBudget, sizeFastPathGuardMaxCost)
		}
		if info.hasColdOrAlloc || info.hasWriteBarrier || info.hasSizeAlloc || info.hasIfaceBox || callee.HasLoops() ||
			(ctx.minSize && info.hasHeapAlloc) {
			return -1
		}
		isPrivatePtrHelper := !ctx.crossPkg && !callee.IsExported() && funcHasPointerParam(callee)
		if info.callCount >= 1 {
			if info.callCount == 1 {
				if !ctx.minSize && !info.hasTrapCheck {
					if isPrivatePtrHelper {
						return min(baseBudget, sizeOptPrivatePtrCallMaxCost)
					}
					if callee.NumBlocks() == 1 && (info.hasHeapAlloc || info.hasLocalIfaceSrc) {
						return min(baseBudget, sizeSharedMaxCost)
					}
				}
				if callee.NumBlocks() == 1 && info.fullCost <= sizeOptForwardWrapperMaxCost {
					return min(baseBudget, sizeOptForwardWrapperMaxCost)
				}
			}
			return -1
		}
		if ctx.minSize {
			return min(baseBudget, minSizeSharedMaxCost)
		}
		if isPrivatePtrHelper && !info.hasTrapCheck {
			return min(baseBudget, sizeOptPrivatePtrLeafMaxCost)
		}
		return min(baseBudget, sizeOptLeafMaxCost)
	}

	// Unified -O2 hot/cold discipline:
	//   - Loops, PGO-hot sites, single-use private helpers, and thin forwarding
	//     wrappers keep 100% full -O2 budget.
	if ctx.loopDepth > 0 || ctx.isPGOHot || singleUsePrivate || ctx.isThinWrapper {
		return baseBudget
	}

	// Cold call sites (init(), Error(), ColdPanicBlocks, non-nil error-return
	// blocks): never duplicate multi-use allocating/formatting/suspending code.
	if ctx.isColdSite {
		if info.hasColdOrAlloc || info.hasContainerAlloc || info.hasIfaceBox || info.maySuspend || info.fullCost > sizeSharedMaxCost {
			return -1
		}
		return min(baseBudget, sizeSharedMaxCost)
	}

	// Repeated non-loop calls (>= 3 sites in the same caller): avoid multiplying
	// panic/alloc/boxing/multi-call/suspending helpers across switch arms.
	if ctx.nonLoopInCaller >= 3 {
		if info.hasPanicOrCold ||
			(info.fullCost > sizeSharedMaxCost && (info.hasContainerAlloc || info.hasIfaceBox || info.callCount >= 2 || (info.maySuspend && !isDevirtWrapper))) {
			return -1
		}
	}

	// Non-loop multi-use suspending callees: do not split a non-suspending
	// caller into a doubled $resume coroutine or break tail-passthrough when
	// the callee exceeds the tiny helper threshold.
	if info.maySuspend && !isDevirtWrapper && info.fullCost > o2NonLoopSuspMaxFullCost {
		if !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
			return -1
		}
	}

	// Non-loop multi-use container/boxing helpers (makeslice, convT+call):
	// cap full-CFG cost so formatting/builder helpers do not duplicate 2x-3x
	// across cold/non-loop paths while keeping hot-loop and pure new(T)
	// constructors completely unrestricted.
	if !isDevirtWrapper && (info.hasContainerAlloc || (info.hasIfaceBox && info.callCount >= 1)) {
		if info.fullCost > o2NonLoopAllocMaxFullCost {
			return -1
		}
		return min(baseBudget, o2NonLoopAllocMaxFullCost)
	}

	return baseBudget
}

// singleUseLoopHelperBudget raises the speed-mode site budget for a
// non-suspending, non-deferring, non-address-taken unexported helper whose sole
// intra-package call site lies inside a loop, exposing caller stack objects to
// prove, escape analysis, and LLVM SROA without duplicating machine code.
func singleUseLoopHelperBudget(
	callee goir.Func,
	crossPkg bool,
	localCalls int,
	addrTaken bool,
	loopDepth int,
	lim inlinePolicyLimits,
	budget int32,
	facts *ipa.ProgramFacts,
) int32 {
	if lim.singleUseLoopMaxCost <= 0 || crossPkg || loopDepth <= 0 || localCalls != 1 || addrTaken || callee.IsExported() {
		return budget
	}
	if callee.HasFeature(goir.FeatHasDefer) || funcMaySuspendQuick(callee, facts) {
		return budget
	}
	if facts != nil {
		if ff := facts.Func(callee.Sym()); ff.Reachable() && !ff.PkgInternal() {
			return budget
		}
	}
	return max(budget, min(lim.maxCost*3, lim.singleUseLoopMaxCost))
}

func callForwardsParam(fn goir.Func, callVal goir.Value) bool {
	if callVal.NumArgs() == 0 {
		return false
	}
	visited := make([]bool, fn.NumValues())
	stack := make([]ssa.ValueID, 0, callVal.NumArgs()+thinWrapperMaxOps)
	for i := range callVal.NumArgs() {
		aid := callVal.ArgID(i)
		if int(aid) >= 0 && int(aid) < len(visited) && !visited[aid] {
			visited[aid] = true
			stack = append(stack, aid)
		}
	}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		v := fn.Value(id)
		if v.Op() == goir.OpParam {
			return true
		}
		for i := range v.NumArgs() {
			aid := v.ArgID(i)
			if int(aid) >= 0 && int(aid) < len(visited) && !visited[aid] {
				visited[aid] = true
				stack = append(stack, aid)
			}
		}
	}
	return false
}

var _ = ssa.NoValue
