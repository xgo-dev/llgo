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
	sizeSharedMaxCost           = 14
	sizePrivatePtrLeafMaxCost   = 24
	sizeFastPathGuardMaxCost    = 24
	sizeDevirtWrapperMaxCost    = 36
	sizeLocalClosureSuspMaxCost = 100
	sizeMaxInlinesPerCaller     = 24
	sizeMaxCallerValueLimit     = 2048
	sizeTinyLeafMaxCost         = sizeSharedMaxCost
	sizeMaxTinyLeafInlines      = 64
	sizeMaxTinyLeafCallerValues = 4096
	sizeThinWrapperBudgetFactor = 2
	sizeThinWrapperMaxBudget    = 64
	sizeThinWrapperMaxCallSites = 1
	sizeFollowUpRoundMaxCost    = sizeSharedMaxCost
	sizeRuntimeHelperMaxCost    = 15
	singleUseLoopHelperMaxCost  = 240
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
	if opts.OptimizeSize {
		mc := opts.MaxCost
		if mc <= 0 {
			mc = DefaultSizeMaxCost
		}
		hmc := opts.HotMaxCost
		if hmc <= 0 {
			hmc = mc * 2
		}
		return inlinePolicyLimits{
			maxCost:                 mc,
			hotMaxCost:              hmc,
			maxInlinesPerCaller:     sizeMaxInlinesPerCaller,
			maxCallerValueLimit:     sizeMaxCallerValueLimit,
			tinyLeafMaxCost:         sizeTinyLeafMaxCost,
			smallLoopHelperMaxCost:  sizeTinyLeafMaxCost,
			maxTinyLeafInlines:      sizeMaxTinyLeafInlines,
			maxTinyLeafCallerValues: sizeMaxTinyLeafCallerValues,
			loopDepthBonusStep:      0,
			maxLoopDepthBonus:       0,
			thinWrapperBudgetFactor: sizeThinWrapperBudgetFactor,
			thinWrapperMaxBudget:    sizeThinWrapperMaxBudget,
			thinWrapperMaxCallSites: sizeThinWrapperMaxCallSites,
			followUpRoundMaxCost:    sizeFollowUpRoundMaxCost,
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

type sizeCalleeInfo struct {
	cost                 int32
	callCount            int
	maySuspend           bool
	hasDirectSuspend     bool
	hasColdOrAlloc       bool
	hasPanicOrCold       bool
	hasContainerAlloc    bool
	hasIfaceCall         bool
	hasLocalIfaceSrc     bool
	guardedFuncParamMask uint64
}

// analyzeSizeCallee evaluates code-size cost and anti-bloat traits of fn under
// -Os/-Oz:
//   - Unlike -O2 ComputeCost, cold panic/error blocks are charged at full cost
//     because inlining duplicates their machine code at every call site.
//   - maySuspend marks callees that may suspend (either via IPA facts or local
//     blocking/preempt ops) so -Os does not expand suspending helpers into
//     non-suspending callers, break tail-passthrough elision, or duplicate
//     suspend sites across multiple callers.
//   - hasColdOrAlloc marks callees containing OpPanic, cold panic blocks,
//     container/closure allocations (slice/map/chan/closure/go), or multiple
//     calls so -Os refuses to duplicate them across multiple call sites.
//     Single-object OpHeapAlloc/OpMakeIface constructors (e.g. sha256.New) are
//     priced normally so tiny <= sizeSharedMaxCost constructors still inline
//     for escape-analysis stack promotion and devirtualization.
func analyzeSizeCallee(fn goir.Func, facts *ipa.ProgramFacts) sizeCalleeInfo {
	if !fn.Valid() || !fn.IsDefined() {
		return sizeCalleeInfo{cost: -1}
	}
	rpo := fn.DomTree().RPO()
	liveBlks := goir.ConstReachableBlocks(fn)
	coldBlks := goir.ColdPanicBlocks(fn, liveBlks)
	if len(coldBlks) > 0 && coldBlks[0] {
		return sizeCalleeInfo{cost: -1}
	}

	isRuntimeNoSplit := fn.IsNoSplit() && fn.SkipCrossPkgInline()
	var info sizeCalleeInfo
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
		if coldBlks[bid] {
			info.hasColdOrAlloc = true
			info.hasPanicOrCold = true
		}
		if idx > 0 {
			info.cost += 2
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			op := v.Op()
			c := goir.OpInlineCost(op)
			if c < 0 {
				return sizeCalleeInfo{cost: -1}
			}
			switch op {
			case goir.OpNilCheck:
				if v.HasFlag(goir.FlagNonNil) || isRuntimeNoSplit {
					c = 0
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if v.HasFlag(goir.FlagInBounds) || isRuntimeNoSplit {
					c = 0
				}
			case goir.OpPanic:
				info.hasColdOrAlloc = true
				info.hasPanicOrCold = true
			case goir.OpMakeIface:
				info.hasLocalIfaceSrc = true
			case goir.OpSliceMake, goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure:
				info.hasColdOrAlloc = true
				info.hasContainerAlloc = true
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
			info.cost += c
		}
	}
	if !hasRet {
		return sizeCalleeInfo{cost: -1}
	}
	info.callCount = callCount
	if callCount >= 2 {
		info.hasColdOrAlloc = true
	}
	if fn.HasLoops() {
		info.cost += 20
	} else if !info.hasPanicOrCold && !info.hasContainerAlloc && info.callCount <= 2 && info.cost <= sizeFastPathGuardMaxCost {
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

// isTailReturnCall reports whether callVal is a tail-return call whose results
// are returned verbatim by BlockRet (with only SelectN plumbing between the
// call and return). Keeping suspending tail calls out-of-line preserves coro
// zero-$resume tail-passthrough, while calls like `once.Do(f); return p` whose
// caller returns values unrelated to callVal are not tail-passthrough sites.
func isTailReturnCall(caller goir.Func, callVal goir.Value) bool {
	b := caller.Block(callVal.BlockID())
	if b.Kind() != goir.BlockRet {
		return false
	}
	seenCall := false
	for vi := range b.NumValues() {
		vid := b.ValueID(vi)
		if vid == callVal.ID() {
			seenCall = true
			continue
		}
		if !seenCall {
			continue
		}
		op := caller.Value(vid).Op()
		if op != goir.OpSelectN && op != goir.OpUndef {
			return false
		}
	}
	if !seenCall {
		return false
	}
	callT := callVal.Type()
	var nCallRes int
	isTuple := false
	if callT.Valid() && !callT.IsMemory() && callT.Kind() != goir.TypeVoid {
		if callT.IsTuple() {
			isTuple = true
			for i := range callT.NumTupleElems() {
				if et := callT.TupleElem(i); et.Valid() && !et.IsMemory() {
					nCallRes++
				}
			}
		} else {
			nCallRes = 1
		}
	}
	if b.NumControls() != nCallRes {
		return false
	}
	if nCallRes == 0 {
		return true
	}
	if !isTuple {
		return b.Control(0) == callVal.ID()
	}
	for ri := range nCallRes {
		cv := caller.Value(b.Control(ri))
		if !cv.Valid() || cv.Op() != goir.OpSelectN || cv.NumArgs() == 0 || cv.ArgID(0) != callVal.ID() || cv.AuxInt() != int64(ri) {
			return false
		}
	}
	return true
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

// isInitCaller reports whether sym is a non-runtime package initialization
// function (pkg.init, pkg.init#N, pkg.init.*). Cold init sites should not
// inline non-tiny callees even when singleUsePrivate is true.
func isInitCaller(pkgPath, sym string) bool {
	if pkgPath == "" || pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "runtime/internal/") {
		return false
	}
	if sym == pkgPath+".init" {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.'
	}
	return false
}

// sizeInlineSiteBudget returns the effective -Os/-Oz (or cold-init) budget for
// a call site, or -1 if the site must not be inlined for size discipline.
func sizeInlineSiteBudget(
	caller goir.Func,
	callVal goir.Value,
	argOffset int,
	callee goir.Func,
	info sizeCalleeInfo,
	crossPkg bool,
	localCalls int,
	loopDepth int,
	baseBudget int32,
	initColdSite bool,
	facts *ipa.ProgramFacts,
) int32 {
	if info.cost < 0 {
		return -1
	}
	if initColdSite {
		if info.maySuspend || info.hasColdOrAlloc || callee.HasLoops() {
			return -1
		}
		return min(baseBudget, sizeSharedMaxCost)
	}
	singleUsePrivate := !crossPkg && !callee.IsExported() && localCalls == 1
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
		info.callCount <= 2 && info.cost <= sizeFastPathGuardMaxCost &&
		callPassesLocalClosure(caller, callVal, argOffset, info.guardedFuncParamMask)
	if info.maySuspend {
		if isDevirtWrapper {
			return min(baseBudget, sizeDevirtWrapperMaxCost)
		}
		// Under -Os/-Oz, never inline a suspending callee into a non-suspending
		// caller, across packages, into a loop, or at a tail-return site
		// (preserving zero-$resume tail-passthrough). Allow compact fast-path
		// closure guards at local OpMakeClosure sites, single-use private
		// helpers (eliminating the helper and its $resume), and compact 2-use
		// non-panicking local closures (avoiding an extra out-of-line cframe
		// allocation on warmup+measured helper closures inside an already-
		// suspending caller).
		if loopDepth > 0 || !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
			return -1
		}
		if isFastPathClosureGuard {
			return min(baseBudget, sizeFastPathGuardMaxCost)
		}
		if singleUsePrivate {
			return baseBudget
		}
		isLocalClosure := !crossPkg && strings.Contains(callee.Sym(), "$func")
		if isLocalClosure && localCalls >= 1 && localCalls <= 2 && !info.hasPanicOrCold {
			return max(baseBudget, sizeLocalClosureSuspMaxCost)
		}
		return -1
	}
	if info.hasColdOrAlloc {
		if !singleUsePrivate && isDevirtWrapper {
			return min(baseBudget, sizeDevirtWrapperMaxCost)
		}
		if !singleUsePrivate && isFastPathClosureGuard {
			return min(baseBudget, sizeFastPathGuardMaxCost)
		}
		// Never duplicate cold panic, container/closure allocation, or
		// multi-call formatting helpers across multiple call sites or across
		// package boundaries.
		if !singleUsePrivate {
			return -1
		}
		return baseBudget
	}
	if !singleUsePrivate {
		if !crossPkg && !callee.IsExported() && info.callCount == 0 && !callee.HasLoops() && funcHasPointerParam(callee) {
			return min(baseBudget, sizePrivatePtrLeafMaxCost)
		}
		return min(baseBudget, sizeSharedMaxCost)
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
