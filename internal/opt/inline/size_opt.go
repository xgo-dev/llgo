package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DefaultSizeMaxCost is the GoIR inline cost budget for single-use private
// intra-package helpers under -Os/-Oz (where inlining eliminates the callee
// definition completely without duplicating machine code).
const DefaultSizeMaxCost int32 = 32

const (
	// sizeSharedMaxCost caps multi-use, exported, and cross-package inlining
	// under -Os/-Oz to tiny getters/leaf helpers whose body is comparable to
	// or smaller than a call sequence. Keeping sizeTinyLeafMaxCost aligned with
	// sizeSharedMaxCost prevents a caller (such as internal/runtime/maps
	// putSlotSmall / mapassign) from hitting the per-caller cap mid-function
	// and leaving one un-inlined pointer-receiver accessor that forces a local
	// struct onto the heap.
	sizeSharedMaxCost           = 14
	sizeMaxInlinesPerCaller     = 24
	sizeMaxCallerValueLimit     = 2048
	sizeTinyLeafMaxCost         = sizeSharedMaxCost
	sizeMaxTinyLeafInlines      = 64
	sizeMaxTinyLeafCallerValues = 4096
	sizeThinWrapperBudgetFactor = 2
	sizeThinWrapperMaxBudget    = 48
	sizeThinWrapperMaxCallSites = 1
	sizeFollowUpRoundMaxCost    = 12
	sizeRuntimeHelperMaxCost    = 15
)

type inlinePolicyLimits struct {
	maxCost                 int32
	hotMaxCost              int32
	maxInlinesPerCaller     int
	maxCallerValueLimit     int
	tinyLeafMaxCost         int32
	maxTinyLeafInlines      int
	maxTinyLeafCallerValues int
	loopDepthBonusStep      int32
	maxLoopDepthBonus       int32
	thinWrapperBudgetFactor int32
	thinWrapperMaxBudget    int32
	thinWrapperMaxCallSites int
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
		maxTinyLeafInlines:      maxTinyLeafInlines,
		maxTinyLeafCallerValues: maxTinyLeafCallerValues,
		loopDepthBonusStep:      loopDepthBonusStep,
		maxLoopDepthBonus:       maxLoopDepthBonus,
		thinWrapperBudgetFactor: thinWrapperBudgetFactor,
		thinWrapperMaxBudget:    thinWrapperMaxBudget,
		thinWrapperMaxCallSites: thinWrapperMaxCallSites,
		followUpRoundMaxCost:    25,
		runtimeHelperMaxCost:    25,
	}
}

type sizeCalleeInfo struct {
	cost           int32
	maySuspend     bool
	hasColdOrAlloc bool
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
//     heap/slice/map/chan/closure/iface allocations, or multiple calls so -Os
//     refuses to duplicate them across multiple call sites.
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
	if facts != nil && facts.Func(fn.Sym()).Reachable() && facts.Func(fn.Sym()).MaySuspend() {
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
			case goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake,
				goir.OpChanMake, goir.OpMakeClosure, goir.OpMakeIface:
				info.hasColdOrAlloc = true
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
				if !v.HasFlag(goir.FlagNonBlock) {
					info.maySuspend = true
				}
			case goir.OpGoSpawn:
				info.hasColdOrAlloc = true
			case goir.OpPreemptCheck:
				if !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock) {
					info.maySuspend = true
				}
			case goir.OpIfaceCall, goir.OpCallIndirect:
				callCount++
				if facts != nil {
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
					}
					if facts != nil && facts.Func(sym).Reachable() && facts.Func(sym).MaySuspend() {
						info.maySuspend = true
					}
				}
			}
			info.cost += c
		}
	}
	if !hasRet {
		return sizeCalleeInfo{cost: -1}
	}
	if callCount >= 2 {
		info.hasColdOrAlloc = true
	}
	if fn.HasLoops() {
		info.cost += 20
	}
	return info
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
	if info.maySuspend {
		// Under -Os/-Oz, never inline a suspending callee into a non-suspending
		// caller, across packages, into multiple call sites, into a loop, or at
		// a tail-return site (preserving zero-$resume tail-passthrough). Only a
		// single-use private intra-package helper inside an already-suspending
		// non-tail caller is eligible (eliminating the helper and its $resume).
		if !singleUsePrivate || loopDepth > 0 || !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
			return -1
		}
		return baseBudget
	}
	if info.hasColdOrAlloc {
		// Never duplicate cold panic, allocation, or multi-call formatting
		// helpers across multiple call sites or across package boundaries.
		if !singleUsePrivate {
			return -1
		}
		return baseBudget
	}
	if !singleUsePrivate {
		return min(baseBudget, sizeSharedMaxCost)
	}
	return baseBudget
}

// funcHasWriteBarrierOp reports whether fn contains any operation whose LIR
// lowering depends on the enclosing function's //go:nowritebarrier* policy.
func funcHasWriteBarrierOp(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op() {
			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(1).Type().HasPointers() {
					return true
				}
			case goir.OpSliceAppend, goir.OpSliceCopy:
				if v.NumArgs() >= 1 {
					if st := v.Arg(0).Type(); st.Kind() == goir.TypeSlice && st.Elem().HasPointers() {
						return true
					}
				}
			case goir.OpMemZero:
				if v.NumArgs() >= 1 {
					st := v.Arg(0).Type()
					if (st.Kind() == goir.TypeSlice || st.Kind() == goir.TypePointer) && st.Elem().HasPointers() {
						return true
					}
				}
			case goir.OpDeferPush, goir.OpMapAssign, goir.OpMakeClosure, goir.OpMakeIface:
				return true
			case goir.OpCall:
				switch v.SymName() {
				case "runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
					"runtime.rtMemclrHasPointers", "runtime.rtAtomicStorePtrWB", "runtime.rtAtomicStoreRelaxedPtrWB":
					return true
				}
			}
		}
	}
	return false
}

var _ = ssa.NoValue
