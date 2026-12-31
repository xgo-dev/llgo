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
	cost              int32
	callCount         int
	maySuspend        bool
	hasDirectSuspend  bool
	hasColdOrAlloc    bool
	hasPanicOrCold    bool
	hasContainerAlloc bool
	hasIfaceCall      bool
	hasLocalIfaceSrc  bool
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
	}
	return info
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

// isTailReturnCall reports whether callVal is immediately followed by BlockRet
// (with only SelectN plumbing between the call and return). Keeping suspending
// tail calls out-of-line preserves coro zero-$resume tail-passthrough.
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
	return seenCall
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

// sizeInlineSiteBudget returns the effective -Os/-Oz budget for a call site, or
// -1 if the site must not be inlined for size discipline.
func sizeInlineSiteBudget(
	caller goir.Func,
	callVal goir.Value,
	callee goir.Func,
	info sizeCalleeInfo,
	crossPkg bool,
	localCalls int,
	loopDepth int,
	baseBudget int32,
	facts *ipa.ProgramFacts,
) int32 {
	if info.cost < 0 {
		return -1
	}
	singleUsePrivate := !crossPkg && !callee.IsExported() && localCalls == 1
	// Compact straight-line interface wrappers (e.g. crypto/sha256.Sum256 /
	// Sum224) have no local blocking ops or direct suspending calls; IPA marks
	// them MaySuspend only conservatively through OpIfaceCall (e.g. hash.Hash).
	// Inlining them exposes concrete constructor types to devirtualization,
	// eliminating both caller heap allocations and spurious coroutine splitting.
	isDevirtWrapper := info.hasIfaceCall && info.hasLocalIfaceSrc && !info.hasDirectSuspend && !info.hasPanicOrCold &&
		!info.hasContainerAlloc && !callee.HasLoops() && info.callCount <= 3
	if info.maySuspend {
		if isDevirtWrapper {
			return min(baseBudget, sizeDevirtWrapperMaxCost)
		}
		// Under -Os/-Oz, never inline a suspending callee into a non-suspending
		// caller, across packages, into a loop, or at a tail-return site
		// (preserving zero-$resume tail-passthrough). Allow single-use private
		// helpers (eliminating the helper and its $resume) and compact 2-use
		// non-panicking local closures (avoiding an extra out-of-line cframe
		// allocation on warmup+measured helper closures inside an already-
		// suspending caller).
		if loopDepth > 0 || !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
			return -1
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
