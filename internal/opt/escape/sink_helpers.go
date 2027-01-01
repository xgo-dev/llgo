package escape

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const largeAggregateThreshold int64 = 64

func isLargeAggregateType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeArray, goir.TypeStruct:
		return t.Size() > largeAggregateThreshold
	}
	return false
}

func isNillableTypeKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeSlice,
		goir.TypeMap, goir.TypeChan, goir.TypeInterface, goir.TypeFunc:
		return true
	}
	return false
}

func emitTypedZero(pkg *goir.Package, blk goir.Block, tid goir.TypeID) goir.Value {
	if isNillableTypeKind(pkg.Type(tid).Kind()) {
		return blk.AddConstNil(tid)
	}
	return blk.AddOp(goir.OpConstZero, tid, ssa.NoValue, 0, 0, 0)
}

// hasBeforeFork reports whether fn calls syscall.runtime_BeforeFork.
// Stdlib forkAndExecInChild pre-declares escaping locals at function entry
// specifically so all heap allocations complete strictly before BeforeFork
// acquires fork/heap locks and clones the process.
func hasBeforeFork(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == "syscall.runtime_BeforeFork" {
				return true
			}
		}
	}
	return false
}

// buildBlockLoops indexes every block's enclosing natural loops.
func buildBlockLoops(nBlocks int, loops []*ssa.Loop) [][]*ssa.Loop {
	blockLoops := make([][]*ssa.Loop, nBlocks)
	for _, L := range loops {
		for _, bid := range L.Blocks {
			blockLoops[bid] = append(blockLoops[bid], L)
		}
	}
	return blockLoops
}

// sameOrOuterLoops reports whether every loop containing targetBlk also
// contains srcBlk (ensuring sinking never moves an allocation into a deeper loop).
func sameOrOuterLoops(blockLoops [][]*ssa.Loop, srcBlk, targetBlk ssa.BlockID) bool {
	if len(blockLoops) == 0 {
		return true
	}
	tLoops := blockLoops[targetBlk]
	if len(tLoops) == 0 {
		return true
	}
	sLoops := blockLoops[srcBlk]
	if len(sLoops) < len(tLoops) {
		return false
	}
	for _, tl := range tLoops {
		found := false
		for _, sl := range sLoops {
			if sl == tl {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// funcDeferMayRecover reports whether fn has any reachable OpDeferPush and
// whether any deferred function could directly invoke recover(). Per the Go
// spec, recover() only intercepts a panic when called directly by the deferred
// function itself; indirect or external defer targets conservatively return true.
func isSamePkgDeferSym(pkgPath, sym string) bool {
	if pkgPath == "" || sym == "" {
		return false
	}
	return strings.HasPrefix(sym, pkgPath+".") ||
		strings.HasPrefix(sym, "("+pkgPath+".") ||
		strings.HasPrefix(sym, "(*"+pkgPath+".")
}

func funcDeferMayRecover(pkg *goir.Package, fn goir.Func, rpo []ssa.BlockID, facts *ipa.ProgramFacts) (hasDefer bool, mayRecover bool) {
	if !fn.HasFeature(goir.FeatHasDefer) {
		return false, false
	}
	pkgPath := pkg.PkgPath()
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpDeferPush {
				continue
			}
			hasDefer = true
			sym := v.SymName()
			if sym == "" && v.NumArgs() >= 1 {
				if cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
					sym = cSym
				}
			}
			if sym == "" {
				return true, true
			}
			// Check direct $deferUnwind/.$deferChain or nested defer (test6) targets.
			if strings.HasSuffix(sym, ".$deferChain") || strings.HasSuffix(sym, "$deferUnwind") {
				return true, true
			}
			callee := pkg.Func(sym)
			if !callee.Valid() || !callee.IsDefined() {
				if facts != nil && !isSamePkgDeferSym(pkgPath, sym) &&
					facts.Func(sym).Reachable() && !facts.Func(sym).MayRecover() {
					continue
				}
				return true, true
			}
			if funcContainsRecover(callee) || callee.HasFeature(goir.FeatHasDefer) {
				return true, true
			}
		}
	}
	return hasDefer, false
}

func funcContainsRecover(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpRecover {
				return true
			}
		}
	}
	return false
}

// canUseStaticDeferEscape reports whether fn uses open-coded stack defers
// (<= 64 reachable OpDeferPush sites and none inside a CFG cycle, mirroring
// lower's useDynamicDefer check).
func canUseStaticDeferEscape(fn goir.Func, rpo []ssa.BlockID) bool {
	if !fn.HasFeature(goir.FeatHasDefer) {
		return false
	}
	nBlks := fn.NumBlocks()
	var deferBlks []ssa.BlockID
	count := 0
	for _, bid := range rpo {
		b := fn.Block(bid)
		hasPush := false
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpDeferPush {
				count++
				if count > 64 {
					return false
				}
				hasPush = true
			}
		}
		if hasPush {
			deferBlks = append(deferBlks, bid)
		}
	}
	if count == 0 {
		return false
	}
	visited := make([]bool, nBlks)
	queue := make([]ssa.BlockID, 0, 16)
	for _, start := range deferBlks {
		clear(visited)
		queue = queue[:0]
		sb := fn.Block(start)
		for si := range sb.NumSuccs() {
			succ := sb.Succ(si)
			if succ == start {
				return false
			}
			if int(succ) >= 0 && int(succ) < nBlks && !visited[succ] {
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
		for head := 0; head < len(queue); head++ {
			cur := fn.Block(queue[head])
			for si := range cur.NumSuccs() {
				succ := cur.Succ(si)
				if succ == start {
					return false
				}
				if int(succ) >= 0 && int(succ) < nBlks && !visited[succ] {
					visited[succ] = true
					queue = append(queue, succ)
				}
			}
		}
	}
	return true
}

// resolveStaticFuncVal unwraps a direct OpFuncAddr or OpSelectN[0](OpMakeClosure)
// (peeling same-ABI named/unnamed func conversions and trivial copies/phis) to
// its static callee symbol and optional OpMakeClosure ValueID.
func resolveStaticFuncVal(fn goir.Func, id ssa.ValueID) (sym string, cloID ssa.ValueID, ok bool) {
	if id == ssa.NoValue {
		return "", ssa.NoValue, false
	}
	v := fn.Value(id)
	for range 8 {
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeFunc && v.Arg(0).Type().Kind() == goir.TypeFunc &&
				v.Type().IsNativeFunc() == v.Arg(0).Type().IsNativeFunc() {
				v = fn.Value(v.ArgID(0))
				continue
			}
		case goir.OpPhi:
			if v.NumArgs() == 1 {
				v = fn.Value(v.ArgID(0))
				continue
			}
		}
		break
	}
	if v.Op() == goir.OpFuncAddr {
		if s := v.SymName(); s != "" {
			return s, ssa.NoValue, true
		}
		return "", ssa.NoValue, false
	}
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && v.AuxInt() == 0 {
		src := v.Arg(0)
		if src.Op() == goir.OpMakeClosure {
			if s := src.SymName(); s != "" {
				return s, src.ID(), true
			}
		}
	}
	return "", ssa.NoValue, false
}

func isWholeStoreTo(v goir.Value, ptrID ssa.ValueID, elemT goir.Type) bool {
	if v.Op() == goir.OpStore && v.NumArgs() == 2 && v.ArgID(0) == ptrID && v.ArgID(1) != ptrID {
		return v.Arg(1).Type().Identical(elemT)
	}
	return v.Op() == goir.OpMemZero && v.NumArgs() == 1 && v.ArgID(0) == ptrID
}

func isWholeLoadFrom(v goir.Value, ptrID ssa.ValueID, elemT goir.Type) bool {
	return v.Op() == goir.OpLoad && v.NumArgs() == 1 && v.ArgID(0) == ptrID && v.Type().Identical(elemT)
}

func allSuccsHaveMemPhi(fn goir.Func, bid ssa.BlockID, reachable []bool) bool {
	b := fn.Block(bid)
	if b.NumSuccs() == 0 {
		return true
	}
	for si := range b.NumSuccs() {
		succ := b.Succ(si)
		if !reachable[succ] {
			continue
		}
		sb := fn.Block(succ)
		hasMemPhi := false
		for vi := range sb.NumValues() {
			v := sb.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() {
				hasMemPhi = true
				break
			}
		}
		if !hasMemPhi {
			return false
		}
	}
	return true
}

func canInsertMemBeforeOrSuccPhi(fn goir.Func, bid ssa.BlockID, pos int, reachable []bool) bool {
	b := fn.Block(bid)
	pendingTuple := false
	for vi := range pos {
		v := b.Value(vi)
		if goir.IsTupleWithTrailingMem(v.Type()) {
			pendingTuple = true
		} else if v.Op() == goir.OpSelectN && v.IsMemory() {
			pendingTuple = false
		}
	}
	if pendingTuple {
		return false
	}
	if b.NumSuccs() == 0 {
		return true
	}
	for vi := pos; vi < b.NumValues(); vi++ {
		v := b.Value(vi)
		if v.IsMemory() || goir.IsTupleWithTrailingMem(v.Type()) {
			return true
		}
	}
	if reachable == nil {
		return false
	}
	return allSuccsHaveMemPhi(fn, bid, reachable)
}

func pruneDominatedSites(dt *ssa.DomTree, raw []allocMatSite) []allocMatSite {
	var out []allocMatSite
	for i, a := range raw {
		dominated := false
		for j, b := range raw {
			if i == j {
				continue
			}
			if a.blk == b.blk {
				if b.pos < a.pos || (b.pos == a.pos && j < i) {
					dominated = true
					break
				}
			} else if dt.Dominates(b.blk, a.blk) {
				dominated = true
				break
			}
		}
		if !dominated {
			out = append(out, a)
		}
	}
	return out
}

// regionCanExitToSSA verifies the Escape.lean no-escape certificate for
// Subcase 5b: no address derived from ptrID inside region rIdx is ever stored
// into any memory cell, passed to an escaping/return-aliasing call or sink, or
// used outside region rIdx. Therefore zero aliases of the slot exist on exit.
func regionCanExitToSSA(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	opts Options,
	ptrID ssa.ValueID,
	rIdx int,
	rootBlk ssa.BlockID,
	rootPos int,
	inRegionEntry []int,
	valPos []int,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
	readOnlyCell bool,
) bool {
	inRegion := func(vid ssa.ValueID) bool {
		b := fn.ValueBlock(vid)
		if inRegionEntry[b] == rIdx {
			return true
		}
		return b == rootBlk && valPos[vid] >= rootPos
	}

	elemT := fn.Value(ptrID).Type().Elem()
	inT := make(map[ssa.ValueID]bool)
	var queue []ssa.ValueID
	push := func(id ssa.ValueID) bool {
		if !inRegion(id) {
			return false
		}
		if !inT[id] {
			inT[id] = true
			queue = append(queue, id)
		}
		return true
	}

	for _, uid := range users[ptrID] {
		if !inRegion(uid) {
			continue
		}
		uv := fn.Value(uid)
		if isWholeLoadFrom(uv, ptrID, elemT) || isWholeStoreTo(uv, ptrID, elemT) {
			continue
		}
		if !validateTaintedUse(pkg, fn, facts, opts, uv, ptrID, ptrID, readOnlyCell, inT, push) {
			return false
		}
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if usedInCtrl[cur] {
			return false
		}
		for _, uid := range users[cur] {
			if !inRegion(uid) {
				return false
			}
			uv := fn.Value(uid)
			if !validateTaintedUse(pkg, fn, facts, opts, uv, cur, ptrID, readOnlyCell, inT, push) {
				return false
			}
		}
	}

	// Final invariant check matching Escape.lean: no OpStore inside rIdx may
	// store any tainted address as its value operand (arg[1]).
	for tid := range inT {
		for _, uid := range users[tid] {
			uv := fn.Value(uid)
			if uv.Op() == goir.OpStore && uv.NumArgs() >= 2 && uv.ArgID(1) == tid {
				return false
			}
		}
	}
	for _, uid := range users[ptrID] {
		if !inRegion(uid) {
			continue
		}
		uv := fn.Value(uid)
		if uv.Op() == goir.OpStore && uv.NumArgs() >= 2 && inT[uv.ArgID(1)] {
			return false
		}
	}
	return true
}

// splitPlanProfitable reports whether materializing an escaping allocation at
// sites is worthwhile: either at least one path from allocBlk bypasses all
// materialization sites (avoiding allocation on hot paths), or moving a
// non-escaping stack OpAlloc past an earlier suspend point leaves zero suspend
// sites in the materialized region that can reach any post-materialization use.
func splitPlanProfitable(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	allocID ssa.ValueID,
	allocBlk ssa.BlockID,
	ptrID ssa.ValueID,
	elemT goir.Type,
	sites []allocMatSite,
	siteBlkIdx map[ssa.BlockID]int,
	inRegionEntry []int,
	usesByBlk []bool,
	users [][]ssa.ValueID,
	facts *ipa.ProgramFacts,
	opts Options,
) bool {
	nBlocks := fn.NumBlocks()
	// 1. Check whether any execution path from allocBlk bypasses every site.blk.
	seen := make([]bool, nBlocks)
	queue := []ssa.BlockID{allocBlk}
	seen[allocBlk] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		b := fn.Block(cur)
		if b.NumSuccs() == 0 {
			return true
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reachable[succ] {
				continue
			}
			if !dt.Dominates(allocBlk, succ) {
				return true
			}
			if siteBlkIdx[succ] > 0 || seen[succ] {
				continue
			}
			seen[succ] = true
			queue = append(queue, succ)
		}
	}

	// Every path from allocBlk must pass through some materialization site.
	// Sinking an already-heap OpHeapAlloc (or an OpAlloc that still crosses a
	// suspend site inside its materialized live range) saves zero allocations
	// and only shifts allocation timing across runtime calls such as ReadMemStats.
	if fn.Value(allocID).Op() != goir.OpAlloc || facts == nil {
		return false
	}
	if !lookupFuncFacts(pkg, facts, opts.SpecFacts, fn.Sym()).MaySuspend() {
		return false
	}

	// If a single materialization block passes ptrID through internal/abi.NoEscape
	// and all uses in strictly dominated blocks are pure whole OpLoads of a small
	// type, trimNoEscapeAllocLoads will reload ptrID inside site.blk immediately
	// after the abi.NoEscape consumer, so only site.blk itself remains in the
	// slot's materialized live range.
	postLoadsTrimmable := false
	if len(sites) == 1 && !isLargeAggregateType(elemT) {
		sBlk := sites[0].blk
		sawNoEsc := false
		allOtherPureLoads := true
		for _, uid := range users[ptrID] {
			uv := fn.Value(uid)
			ub := uv.BlockID()
			if ub == sBlk {
				if uv.Op() == goir.OpCall && uv.SymName() == "internal/abi.NoEscape" {
					sawNoEsc = true
				} else if uv.Op() == goir.OpConvert {
					for _, cuid := range users[uid] {
						cv := fn.Value(cuid)
						if cv.BlockID() == sBlk && cv.Op() == goir.OpCall && cv.SymName() == "internal/abi.NoEscape" {
							sawNoEsc = true
						}
					}
				}
				continue
			}
			if inRegionEntry[ub] > 0 && !(isWholeLoadFrom(uv, ptrID, elemT) && !uv.Type().IsTuple()) {
				allOtherPureLoads = false
				break
			}
		}
		postLoadsTrimmable = sawNoEsc && allOtherPureLoads
	}

	// Backward-mark blocks that can reach any use of ptrID within the materialized regions.
	canReachUse := make([]bool, nBlocks)
	var bq []ssa.BlockID
	for _, bid := range rpo {
		if postLoadsTrimmable && bid != sites[0].blk {
			continue
		}
		if (siteBlkIdx[bid] > 0 || inRegionEntry[bid] > 0) && usesByBlk[bid] {
			canReachUse[bid] = true
			bq = append(bq, bid)
		}
	}
	for head := 0; head < len(bq); head++ {
		cur := bq[head]
		b := fn.Block(cur)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if !reachable[p] || canReachUse[p] {
				continue
			}
			if siteBlkIdx[p] > 0 || inRegionEntry[p] > 0 {
				canReachUse[p] = true
				bq = append(bq, p)
			}
		}
	}

	anyDeferMaySuspend := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpDeferPush {
				sym := v.SymName()
				if sym == "" || lookupFuncFacts(pkg, facts, opts.SpecFacts, sym).MaySuspend() {
					anyDeferMaySuspend = true
					break
				}
			}
		}
		if anyDeferMaySuspend {
			break
		}
	}

	for _, bid := range rpo {
		if !canReachUse[bid] {
			continue
		}
		startPos := 0
		if rIdx := siteBlkIdx[bid]; rIdx > 0 {
			startPos = sites[rIdx-1].pos
		}
		b := fn.Block(bid)
		for vi := startPos; vi < b.NumValues(); vi++ {
			if isSuspendSite(pkg, fn, b.Value(vi), facts, opts.SpecFacts, anyDeferMaySuspend) {
				return false
			}
		}
	}
	return true
}

func validateTaintedUse(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	opts Options,
	uv goir.Value,
	taintedArg ssa.ValueID,
	rootPtrID ssa.ValueID,
	readOnlyCell bool,
	inT map[ssa.ValueID]bool,
	push func(ssa.ValueID) bool,
) bool {
	switch uv.Op() {
	case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd, goir.OpPhi, goir.OpSelectN:
		return push(uv.ID())
	case goir.OpConvert:
		dstT := resultDataType(uv)
		if dstT.Valid() && dstT.Kind() == goir.TypeUintptr {
			return false
		}
		return push(uv.ID())
	case goir.OpLoad, goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
		goir.OpKeepAlive:
		return true
	case goir.OpStore:
		return uv.NumArgs() >= 2 && uv.ArgID(0) == taintedArg && uv.ArgID(1) != taintedArg && !inT[uv.ArgID(1)]
	case goir.OpMemZero:
		return uv.NumArgs() >= 1 && uv.ArgID(0) == taintedArg
	case goir.OpMakeClosure:
		// A read-only cell (never written in or after the region) captured by
		// a closure whose body strictly reads through that env cell (including
		// forwarding it to read-only nested closures, e.g. sync.Once.Do with
		// sort.Slice) stays immutable forever, so exiting back to SSA is sound.
		if !readOnlyCell || taintedArg != rootPtrID {
			return false
		}
		callee := pkg.Func(uv.SymName())
		if !callee.Valid() || !callee.IsDefined() {
			return false
		}
		matched := false
		for ai := range uv.NumArgs() {
			if uv.ArgID(ai) != taintedArg {
				continue
			}
			matched = true
			if !isReadOnlyClosureCellField(pkg, callee, ai, 0) {
				return false
			}
		}
		return matched
	case goir.OpCall:
		calleeSym := uv.SymName()
		if calleeSym == "internal/abi.NoEscape" {
			return false
		}
		callee := pkg.Func(calleeSym)
		if callee.Valid() && callee.HasUintptrEscapes() {
			return false
		}
		if isNoEscapeCall(callee, uv) {
			return true
		}
		es := lookupFuncFacts(pkg, facts, opts.SpecFacts, calleeSym).Escape()
		for ai := range uv.NumArgs() {
			// A non-readonly callee can store taintedArg (via abi.NoEscape) or
			// uintptr(taintedArg) into *taintedArg (e.g. strings.Builder.copyCheck,
			// sync.copyChecker.check) while still reporting !ParamEscapes. Reloading
			// the struct into SSA on region exit and re-materializing it at a new
			// address would invalidate that self-address.
			if uv.ArgID(ai) == taintedArg && (es.ParamEscapes(ai) || es.ParamAliasesReturn(ai) || !es.ParamReadOnly(ai)) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
