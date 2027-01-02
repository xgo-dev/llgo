package inline

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isBoxingMakeIface(v goir.Value) bool {
	if v.NumArgs() == 0 {
		return false
	}
	dt, ok := v.AuxTypeHandle()
	if !ok || !dt.Valid() {
		dt = v.Arg(0).Type()
	}
	if !dt.Valid() || dt.Kind() == goir.TypeInterface || dt.Size() == 0 || goir.IsDirectIface(dt) {
		return false
	}
	return !goir.IsStaticBoxedConcreteMakeIface(v)
}

func isPureInitHelperSym(pkgPath, sym string) bool {
	if pkgPath == "" {
		return false
	}
	rest, ok := strings.CutPrefix(sym, pkgPath+".init$v")
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// isInitCaller reports whether sym is a non-runtime package initialization
// function (pkg.init, pkg.init#N, pkg.init.*, pkg.init$pN, pkg.init$vN).
// Cold init sites do not inline non-tiny callees even when singleUsePrivate is true.
func isInitCaller(pkgPath, sym string) bool {
	if pkgPath == "" || pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "runtime/internal/") {
		return false
	}
	if sym == pkgPath+".init" || isPureInitHelperSym(pkgPath, sym) {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.' || strings.HasPrefix(rest, "$p")
	}
	return false
}

func isColdStartupOrErrorFunc(pkgPath, sym string) bool {
	if pkgPath == "runtime" || sym == "" {
		return false
	}
	if isInitCaller(pkgPath, sym) || strings.Contains(sym, ".$mapinit.") || strings.Contains(sym, ".$mapfill.") {
		return true
	}
	return strings.HasSuffix(sym, ").Error")
}

func isErrorInterfaceType(t goir.Type) bool {
	return t.Valid() && t.Kind() == goir.TypeInterface &&
		t.NumMethods() == 1 && t.Method(0).Name == "Error"
}

func isKnownNonNilErrorCtorSym(sym string) bool {
	return sym == "errors.New" || sym == "fmt.Errorf"
}

// isProvenNonNilErrorVal reports whether v is positively proven to be a
// non-nil `error` interface value (concrete OpMakeIface, a known always-non-nil
// stdlib constructor such as errors.New / fmt.Errorf, or a Convert of one).
// Arbitrary calls (e.g. `return validate(arg)`), parameters, loads, and Phis
// return false.
func isProvenNonNilErrorVal(fn goir.Func, v goir.Value, depth int) bool {
	if !v.Valid() || depth > 4 {
		return false
	}
	switch v.Op() {
	case goir.OpMakeIface:
		if v.NumArgs() == 0 {
			return false
		}
		dt, ok := v.AuxTypeHandle()
		if !ok || !dt.Valid() {
			dt = v.Arg(0).Type()
		}
		return dt.Valid() && dt.Kind() != goir.TypeInterface
	case goir.OpConvert:
		return v.NumArgs() > 0 && isProvenNonNilErrorVal(fn, v.Arg(0), depth+1)
	case goir.OpSelectN:
		if v.AuxInt() != 0 || v.NumArgs() == 0 {
			return false
		}
		src := v.Arg(0)
		return src.Valid() && src.Op() == goir.OpCall && isKnownNonNilErrorCtorSym(src.SymName())
	case goir.OpCall:
		return isKnownNonNilErrorCtorSym(v.SymName())
	default:
		return false
	}
}

// isAlwaysNonNilErrorFunc reports whether fn returns a single `error`
// interface value and every live BlockRet is positively proven to construct a
// non-nil error (e.g. fmt.Errorf, errors.New, custom error constructors).
func isAlwaysNonNilErrorFunc(fn goir.Func, liveBlks []bool) bool {
	sig := fn.Sig()
	if !sig.Valid() || sig.NumResults() != 1 || !isErrorInterfaceType(sig.Result(0)) {
		return false
	}
	sawRet := false
	for bi := range fn.NumBlocks() {
		if !liveBlks[bi] {
			continue
		}
		b := fn.BlockAt(bi)
		if b.Kind() != goir.BlockRet || b.NumControls() == 0 {
			continue
		}
		sawRet = true
		ev := fn.Value(b.Control(0))
		if !isProvenNonNilErrorVal(fn, ev, 0) {
			return false
		}
	}
	return sawRet
}

// classifyCallerColdBlocks marks non-loop blocks in caller that strictly lead
// to either a panic/trap (ColdPanicBlocks) or a non-nil `error` interface
// return when caller also has a normal nil-error return (including merged
// defer/exit BlockRet Phis).
func classifyCallerColdBlocks(fn goir.Func, liveBlks []bool, loopInfo goir.LoopInfo) []bool {
	n := fn.NumBlocks()
	cold := goir.ColdPanicBlocks(fn, liveBlks)
	sig := fn.Sig()
	if n == 0 || !sig.Valid() || sig.NumResults() == 0 {
		return cold
	}
	errIdx := sig.NumResults() - 1
	if !isErrorInterfaceType(sig.Result(errIdx)) {
		return cold
	}

	hasNilErrRet := false
	errCold := make([]bool, n)
	var queue []ssa.BlockID
	for bi := range n {
		if !liveBlks[bi] || loopInfo.IsInLoop(ssa.BlockID(bi)) {
			continue
		}
		b := fn.BlockAt(bi)
		if b.Kind() != goir.BlockRet || b.NumControls() <= errIdx {
			continue
		}
		ev := fn.Value(b.Control(errIdx))
		if ev.Op() == goir.OpConstNil || ev.Op() == goir.OpConstZero {
			hasNilErrRet = true
			continue
		}
		if ev.Op() == goir.OpPhi {
			if ev.BlockID() == b.BlockID() && ev.NumArgs() == b.NumPreds() {
				for pi := range b.NumPreds() {
					pred := b.Pred(pi)
					if int(pred) < 0 || int(pred) >= n || !liveBlks[pred] {
						continue
					}
					av := fn.Value(ev.ArgID(pi))
					if av.Op() == goir.OpConstNil || av.Op() == goir.OpConstZero {
						hasNilErrRet = true
						continue
					}
					if av.Op() == goir.OpPhi || loopInfo.IsInLoop(pred) || errCold[pred] {
						continue
					}
					pb := fn.Block(pred)
					onlyToRet := true
					for si := range pb.NumSuccs() {
						s := pb.Succ(si)
						if int(s) >= 0 && int(s) < n && liveBlks[s] && s != b.BlockID() {
							onlyToRet = false
							break
						}
					}
					if onlyToRet {
						errCold[pred] = true
						queue = append(queue, pred)
					}
				}
			} else {
				for ai := range ev.NumArgs() {
					av := fn.Value(ev.ArgID(ai))
					if av.Op() == goir.OpConstNil || av.Op() == goir.OpConstZero {
						hasNilErrRet = true
						break
					}
				}
			}
			continue
		}
		errCold[bi] = true
		queue = append(queue, ssa.BlockID(bi))
	}
	if !hasNilErrRet || len(queue) == 0 {
		return cold
	}
	for head := 0; head < len(queue); head++ {
		cb := fn.Block(queue[head])
		for pi := range cb.NumPreds() {
			p := cb.Pred(pi)
			if int(p) < 0 || int(p) >= n || !liveBlks[p] || loopInfo.IsInLoop(p) || errCold[p] {
				continue
			}
			pb := fn.Block(p)
			if pb.Kind() == goir.BlockRet {
				continue
			}
			allCold := false
			for si := range pb.NumSuccs() {
				s := pb.Succ(si)
				if int(s) < 0 || int(s) >= n || !liveBlks[s] {
					continue
				}
				if !errCold[s] && !cold[s] {
					allCold = false
					break
				}
				allCold = true
			}
			if allCold {
				errCold[p] = true
				queue = append(queue, p)
			}
		}
	}
	for bi := range n {
		if errCold[bi] {
			cold[bi] = true
		}
	}
	return cold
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

const (
	o2NonLoopLoopCalleeMaxFullCost    = 52
	o2NonLoopSuspInSuspMaxFullCost    = 48
	o2NonLoopMultiCallMaxFullCost     = 48
	o2NonLoopColdPanicMaxFullCost     = 96
	o2NonLoopRepeat3SingleCallMaxCost = 24
	o2NonLoopRepeat2MaxFullCost       = 40
	o2NonLoopSizeAllocMaxFullCost     = 36
)

func isRuntimeCallerFunc(fn goir.Func) bool {
	pkg := fn.PkgPath()
	return pkg == "runtime" || strings.HasPrefix(pkg, "internal/runtime/") || strings.HasPrefix(pkg, "runtime/internal/")
}

// o2NonLoopInlineBudget applies size-aware cold-site and non-loop duplication
// discipline at -O2 without restricting hot loops, PGO-hot sites, or
// zero-duplication single-use private helpers.
func o2NonLoopInlineBudget(
	caller goir.Func,
	callVal goir.Value,
	callee goir.Func,
	info calleeProfile,
	ctx siteInlineContext,
	baseBudget int32,
	singleUsePrivate, isDevirtWrapper, isFastPathClosureGuard, passesLocalClosure bool,
	facts *ipa.ProgramFacts,
) int32 {
	// Keep local single-use closures ($func) eligible even though OpMakeClosure
	// marks them address-taken; only drop the exemption for address-taken
	// non-closure functions whose out-of-line definition must remain anyway.
	trueSingleUsePrivate := singleUsePrivate && (!ctx.addrTaken || strings.Contains(callee.Sym(), "$func"))
	if ctx.loopDepth > 0 || ctx.isPGOHot || trueSingleUsePrivate {
		return baseBudget
	}

	// Preserve existing carefully tuned runtime inlining (//go:nosplit,
	// //go:norace signal handlers, scheduler hot paths) with baseline rules only.
	isRuntime := isRuntimeCallerFunc(caller)
	if isRuntime {
		if ctx.isThinWrapper {
			return baseBudget
		}
		if ctx.isColdSite {
			if info.hasColdOrAlloc || info.hasContainerAlloc || info.hasIfaceBox || info.maySuspend || info.fullCost > sizeSharedMaxCost {
				return -1
			}
			return min(baseBudget, sizeSharedMaxCost)
		}
		if ctx.nonLoopInCaller >= 3 {
			if info.hasPanicOrCold ||
				(info.fullCost > sizeSharedMaxCost && (info.hasContainerAlloc || info.hasIfaceBox || info.callCount >= 2 || (info.maySuspend && !isDevirtWrapper))) {
				return -1
			}
		}
		if info.maySuspend && !isDevirtWrapper && info.fullCost > o2NonLoopSuspMaxFullCost {
			if !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
				return -1
			}
		}
		if !isDevirtWrapper && (info.hasContainerAlloc || (info.hasIfaceBox && info.callCount >= 1)) {
			if info.fullCost > o2NonLoopAllocMaxFullCost {
				return -1
			}
			return min(baseBudget, o2NonLoopAllocMaxFullCost)
		}
		return baseBudget
	}

	if ctx.isThinWrapper {
		// Preserve zero-$resume coroutine tail-passthrough and prevent huge
		// suspending or duplicated multi-call callees from exploding wrappers.
		if info.maySuspend && !isDevirtWrapper && info.fullCost > o2NonLoopSuspMaxFullCost {
			if isTailReturnCall(caller, callVal) || info.fullCost > DefaultMaxCost {
				return -1
			}
		}
		if (ctx.addrTaken || callee.IsExported() || ctx.localCalls > 1) &&
			(info.callCount >= 2 || info.hasContainerAlloc || info.fullCost > DefaultMaxCost*2) {
			return min(baseBudget, DefaultMaxCost)
		}
		return baseBudget
	}

	// Always-non-nil error constructors (fmt.Errorf, errors.New, custom error
	// builders) are inherently cold error-construction paths: never duplicate
	// allocating/calling/boxing error builders at non-loop sites.
	if info.alwaysNonNilError && (info.callCount >= 1 || info.hasHeapAlloc || info.hasIfaceBox || info.hasContainerAlloc || info.fullCost > sizeSharedMaxCost) {
		return -1
	}

	// Cold call sites (init(), Error(), ColdPanicBlocks, non-nil error-return
	// blocks including merged defer Phis): never duplicate multi-use
	// allocating, formatting, or suspending code.
	if ctx.isColdSite {
		if info.hasColdOrAlloc || info.hasHeapAlloc || info.hasContainerAlloc || info.hasIfaceBox || info.maySuspend || info.fullCost > sizeSharedMaxCost {
			return -1
		}
		return min(baseBudget, sizeSharedMaxCost)
	}

	// Non-loop multi-use suspending callees: never split a non-suspending caller
	// or break tail-passthrough above o2NonLoopSuspMaxFullCost; inside an
	// already-suspending caller, allow compact fast-path guards (e.g.
	// (*sync.Pool).pin) and closure wrappers receiving a local closure (e.g.
	// os.ignoringEINTR) while keeping larger/loop/allocating suspending callees
	// out-of-line to prevent $resume state explosions.
	if info.maySuspend && !isDevirtWrapper && !isFastPathClosureGuard && info.fullCost > o2NonLoopSuspMaxFullCost {
		if !funcMaySuspendQuick(caller, facts) || isTailReturnCall(caller, callVal) {
			return -1
		}
		if !passesLocalClosure && (info.fullCost > o2NonLoopSuspInSuspMaxFullCost || callee.HasLoops() || info.hasContainerAlloc) {
			return -1
		}
	}

	// Compact higher-order helpers receiving a local closure (e.g. ignoringEINTR):
	// once the suspending/tail-passthrough checks above pass, keep them eligible
	// so closure devirtualization and stack-capture promotion fire.
	if passesLocalClosure {
		return baseBudget
	}

	// Non-loop multi-use loop-bearing callees (e.g. slices.Sort, filepath.Join):
	// a single call outside a loop amortizes completely over the callee's loop,
	// so duplicating the loop body across straight-line code adds pure bloat.
	// Keep higher-order wrappers receiving a local closure (e.g. ignoringEINTR)
	// eligible so closure devirtualization and stack-capture promotion fire.
	if callee.HasLoops() && !isDevirtWrapper && !isFastPathClosureGuard && info.fullCost > o2NonLoopLoopCalleeMaxFullCost {
		return -1
	}

	// Repeated non-loop calls (>= 3 sites in the same caller): avoid multiplying
	// panic/alloc/boxing/call/trap helpers across switch arms or config builders,
	// while still letting compact single-call unboxing wrappers (e.g.
	// reflect.ValueOf) inline up to o2NonLoopRepeat3SingleCallMaxCost.
	if ctx.nonLoopInCaller >= 3 {
		if info.hasPanicOrCold ||
			(info.fullCost > sizeSharedMaxCost && (info.callCount >= 2 || info.hasContainerAlloc || info.hasSizeAlloc || info.hasHeapAlloc || info.hasWriteBarrier || info.hasTrapCheck || info.hasIfaceBox || (info.maySuspend && !isDevirtWrapper))) ||
			(info.callCount >= 1 && info.fullCost > o2NonLoopRepeat3SingleCallMaxCost) {
			return -1
		}
	}

	// Repeated non-loop calls (>= 2 sites) of larger multi-call/alloc/panic helpers.
	if ctx.nonLoopInCaller >= 2 && info.fullCost > o2NonLoopRepeat2MaxFullCost &&
		(info.hasPanicOrCold || info.callCount >= 2 || info.hasSizeAlloc || info.hasIfaceBox || (info.maySuspend && !isDevirtWrapper)) {
		return -1
	}

	// Large multi-call non-leaf helpers at non-loop sites do not eliminate call
	// overhead and bloat caller + PCLN inline trees.
	if !isDevirtWrapper && info.hotCallCount >= 2 && info.fullCost > o2NonLoopMultiCallMaxFullCost {
		return -1
	}

	// Non-loop multi-use container/boxing/size-alloc helpers.
	if !isDevirtWrapper && (info.hasContainerAlloc || (info.hasIfaceBox && info.callCount >= 1)) {
		if info.fullCost > o2NonLoopAllocMaxFullCost {
			return -1
		}
		return min(baseBudget, o2NonLoopAllocMaxFullCost)
	}
	if !isDevirtWrapper && (info.hasSizeAlloc || info.hasWriteBarrier) && info.hotCallCount >= 1 && info.fullCost > o2NonLoopSizeAllocMaxFullCost {
		return -1
	}

	// Guard against duplicating huge cold-panic CFG regions hidden from hot cost.
	if info.hasPanicOrCold && info.hotCallCount >= 1 && info.fullCost > o2NonLoopColdPanicMaxFullCost {
		return -1
	}

	return baseBudget
}
