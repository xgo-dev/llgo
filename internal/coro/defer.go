package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func lookupFuncMaySuspend(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) bool {
	if pkg != nil {
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return df.MaySuspend
		}
		if facts != nil && facts.IsPrunedInitHelperCall(pkg.PkgPath(), sym) {
			return false
		}
	}
	if facts == nil {
		return true
	}
	return facts.Func(sym).MaySuspend()
}

func lookupFuncEscape(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) ipa.EscapeSummary {
	if pkg != nil {
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return ipa.FuncFactsFromDerived(df).Escape()
		}
	}
	if facts == nil {
		return ipa.EscapeSummary{}
	}
	return facts.Func(sym).Escape()
}

type deferPushDesc struct {
	idx            int
	block          ssa.BlockID
	pos            int
	val            ssa.ValueID
	sym            goir.SymID
	symName        string
	argTypes       []goir.TypeID
	argZeroSized   []bool
	argFields      []int // struct field index inside $deferState (bitmask) or $deferNode$k (dynamic list); -1 if zero-sized or embedded local
	argEmbedFields []int // struct field index inside $deferState for embedded local (&st.loc_k); -1 otherwise
	isClosureCall  bool
	resTypes       []goir.TypeID
}

type deferStateLayout struct {
	useDynList  bool
	u64TID      goir.TypeID
	stateTID    goir.TypeID
	statePtrTID goir.TypeID
	stateNoScan bool
	nMaskWords  int
	hdrTID      goir.TypeID
	hdrPtrTID   goir.TypeID
	nodeTIDs    []goir.TypeID
	nodePtrTIDs []goir.TypeID
	pushes      []deferPushDesc
}

func isSelfUnwindSym(sym string) bool {
	return strings.HasSuffix(sym, DeferUnwindSymSuffix) || strings.HasSuffix(sym, ".$deferChain")
}

func isSelfUnwindFunc(fn goir.Func) bool {
	return fn.IsWrapper() && isSelfUnwindSym(fn.Sym())
}

func isAlreadyDesugaredUnwindPush(fn goir.Func, scan funcSuspendScan) bool {
	if len(scan.deferPushes) == 1 && !scan.hasDeferRun {
		sym := fn.Value(scan.deferPushes[0].val).SymName()
		if sym == fn.Sym()+DeferUnwindSymSuffix || (isSelfUnwindFunc(fn) && sym == fn.Sym()) {
			return true
		}
	}
	return false
}

// needsUnwindSuspendDesugar reports whether fn has no normal suspend sites yet
// still requires desugaring defers into a coroutine-splittable $deferUnwind
// helper because an unwind path (panic / runtime.Goexit) can invoke a
// suspending defer followed by another defer (multi-defer, loop-resident defer,
// or range-over-func .$deferChain).
func needsUnwindSuspendDesugar(fn goir.Func, scan funcSuspendScan) bool {
	if len(scan.deferPushes) == 0 || isAlreadyDesugaredUnwindPush(fn, scan) {
		return false
	}
	hasSusp := false
	hasChain := false
	for _, dp := range scan.deferPushes {
		if dp.maySuspend {
			hasSusp = true
		}
		if strings.HasSuffix(fn.Value(dp.val).SymName(), ".$deferChain") {
			hasChain = true
		}
	}
	if !hasSusp {
		return false
	}
	if len(scan.deferPushes) >= 2 || hasChain {
		return true
	}
	// Single defer push: needs desugaring iff it resides inside a CFG cycle (loop).
	start := scan.deferPushes[0].block
	nBlocks := fn.NumBlocks()
	seen := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, 8)
	b0 := fn.Block(start)
	for si := range b0.NumSuccs() {
		s := b0.Succ(si)
		if s == start {
			return true
		}
		if int(s) < nBlocks && !seen[s] {
			seen[s] = true
			queue = append(queue, s)
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := fn.Block(queue[head])
		for si := range cur.NumSuccs() {
			s := cur.Succ(si)
			if s == start {
				return true
			}
			if int(s) < nBlocks && !seen[s] {
				seen[s] = true
				queue = append(queue, s)
			}
		}
	}
	return false
}

func shouldDesugarCoroDefers(fn goir.Func, scan funcSuspendScan) bool {
	if len(scan.deferPushes) == 0 || isAlreadyDesugaredUnwindPush(fn, scan) {
		return false
	}
	return len(scan.sites) > 0 || needsUnwindSuspendDesugar(fn, scan)
}

func deferPushMaySuspend(work *goir.Package, facts *ipa.ProgramFacts, localMaySusp map[string]bool, d deferPushDesc) bool {
	if d.symName != "" && !d.isClosureCall {
		return lookupLocalOrFactMaySuspend(work, facts, localMaySusp, d.symName)
	}
	return true
}

// desugarCoroDefers lowers OpDeferPush and OpDeferRun inside a suspending
// function into heap-backed defer state ($deferState) + pop-before-call LIFO
// drain control flow BEFORE stackless splitting, while registering a package-
// private $deferUnwind helper via OpDeferPush in b0 so Stage 6 retains
// fl.hasDefer = true unwind landingpads on both pkg.F and pkg.F$resume:
//   - Acyclic defers use a compact bitmask + arg fields inside $deferState.
//   - Loop-resident defers (any push block reachable from itself) use a dynamic
//     LIFO linked list of heap-allocated per-site nodes so N loop iterations
//     execute all N deferred calls in exact LIFO order.
//   - Normal returns drain inline (splitting cleanly if any defer suspends);
//     suspensions return via BlockRet without triggering $deferUnwind, leaving
//     $deferState spilled in the coroutine frame; panics unwind through Stage 6
//     to $deferUnwind / $resumeUnwind and drain all remaining unpopped defers.
func desugarCoroDefers(work *goir.Package, fn goir.Func, h *coroHelpers, facts *ipa.ProgramFacts, localMaySusp map[string]bool) (goir.Func, bool, bool, error) {
	if !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasDefer) {
		return fn, false, false, nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return fn, false, false, nil
	}

	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

	// 1. Collect reachable OpDeferPush and OpDeferRun instructions in RPO order.
	var pushes []deferPushDesc
	pushByVal := make(map[ssa.ValueID]int)
	runVals := make(map[ssa.ValueID]bool)
	hasDeferRun := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpDeferPush:
				symName := v.SymName()
				var symID goir.SymID
				if symName != "" {
					symID = h.internSym(symName)
				}
				nArgs := v.NumArgs()
				argTypes := make([]goir.TypeID, nArgs)
				argZero := make([]bool, nArgs)
				for ai := range nArgs {
					at := v.Arg(ai).Type()
					argTypes[ai] = at.ID()
					argZero[ai] = !at.Valid() || at.Size() == 0
				}
				var resTypes []goir.TypeID
				isClosureCall := false
				if symName == "" {
					if nArgs >= 1 {
						if ft := work.Type(argTypes[0]); ft.Kind() == goir.TypeFunc {
							resTypes = make([]goir.TypeID, ft.NumResults())
							for ri := range resTypes {
								resTypes[ri] = ft.ResultID(ri)
							}
						}
					}
				} else if callee := work.Func(symName); callee.Valid() {
					sig := callee.Sig()
					resTypes = make([]goir.TypeID, sig.NumResults())
					for ri := range resTypes {
						resTypes[ri] = sig.ResultID(ri)
					}
					if nArgs >= 1 && work.Type(argTypes[0]).Kind() == goir.TypeFunc && sig.NumParams() == nArgs-1 {
						isClosureCall = true
					}
				} else if v.AuxType() != 0 {
					if ft := work.Type(v.AuxType()); ft.Kind() == goir.TypeFunc && ft.NumResults() > 0 {
						resTypes = make([]goir.TypeID, ft.NumResults())
						for ri := range resTypes {
							resTypes[ri] = ft.ResultID(ri)
						}
					}
				}
				idx := len(pushes)
				embedFields := make([]int, nArgs)
				for j := range embedFields {
					embedFields[j] = -1
				}
				pushes = append(pushes, deferPushDesc{
					idx:            idx,
					block:          bid,
					pos:            pos,
					val:            vid,
					sym:            symID,
					symName:        symName,
					argTypes:       argTypes,
					argZeroSized:   argZero,
					argFields:      make([]int, nArgs),
					argEmbedFields: embedFields,
					isClosureCall:  isClosureCall,
					resTypes:       resTypes,
				})
				pushByVal[vid] = idx
			case goir.OpDeferRun:
				hasDeferRun = true
				runVals[vid] = true
			}
		}
	}
	if len(pushes) == 0 {
		return fn, false, false, nil
	}
	unwindSym := fn.Sym() + DeferUnwindSymSuffix
	if len(pushes) == 1 && !hasDeferRun && (pushes[0].symName == unwindSym || (isSelfUnwindFunc(fn) && pushes[0].symName == fn.Sym())) {
		return fn, false, false, nil
	}

	// 2. Build reachable succ table and forward reachability from push blocks.
	succAdj := make([][]ssa.BlockID, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if reachable[s] {
				succAdj[bid] = append(succAdj[bid], s)
			}
		}
	}

	reachFromSucc := make(map[ssa.BlockID][]bool, len(pushes))
	for _, d := range pushes {
		if _, ok := reachFromSucc[d.block]; ok {
			continue
		}
		seen := make([]bool, nBlocks)
		var q []ssa.BlockID
		for _, s := range succAdj[d.block] {
			if !seen[s] {
				seen[s] = true
				q = append(q, s)
			}
		}
		for head := 0; head < len(q); head++ {
			cur := q[head]
			for _, nxt := range succAdj[cur] {
				if !seen[nxt] {
					seen[nxt] = true
					q = append(q, nxt)
				}
			}
		}
		reachFromSucc[d.block] = seen
	}
	deferCanReach := func(d deferPushDesc, runBlk ssa.BlockID, runPos int) bool {
		if d.block == runBlk && d.pos < runPos {
			return true
		}
		return reachFromSucc[d.block][runBlk]
	}

	// 3. Detect loop-resident pushes (push block reachable from itself) and build
	//    either compact bitmask state or dynamic LIFO linked-list state.
	useDynList := false
	for _, d := range pushes {
		if reachFromSucc[d.block][d.block] {
			useDynList = true
			break
		}
	}
	var embeddedLocals []deferEmbeddedLocal
	if !useDynList {
		embeddedLocals = collectDeferEmbeddedLocals(work, fn, rpo, pushes, pushByVal, facts, localMaySusp)
	}
	dl := buildDeferStateLayout(work, fn, h, pushes, useDynList, embeddedLocals)
	embedDrop := make(map[ssa.ValueID]bool, len(embeddedLocals)*2)
	embedBypassMem := make(map[ssa.ValueID]bool, len(embeddedLocals))
	embedByPtr := make(map[ssa.ValueID]*deferEmbeddedLocal, len(embeddedLocals))
	for i := range embeddedLocals {
		el := &embeddedLocals[i]
		embedDrop[el.allocID] = true
		embedDrop[el.ptrID] = true
		embedBypassMem[el.memID] = true
		embedByPtr[el.ptrID] = el
	}

	// 4. Synthesize package-private fn$deferUnwind(st *F$deferState) and check
	//    whether $deferUnwind itself must be coroutine-split (whenever a
	//    suspending defer may be followed by another defer on unwind).
	symUnwind := buildDeferUnwindFunc(work, fn, h, dl, unwindSym)
	unwindNeedsSplit := false
	if dl.useDynList {
		for _, d := range dl.pushes {
			if deferPushMaySuspend(work, facts, localMaySusp, d) {
				unwindNeedsSplit = true
				break
			}
		}
	} else if len(dl.pushes) > 1 {
		for i := 1; i < len(dl.pushes); i++ {
			if deferPushMaySuspend(work, facts, localMaySusp, dl.pushes[i]) {
				unwindNeedsSplit = true
				break
			}
		}
	}

	// 4.5. Identify mergeable tail OpDeferRun + BlockRet blocks sharing the
	//      exact same reachable defer subset (e.g. multiple early returns after
	//      `mu.Lock(); defer mu.Unlock()`) so all matching returns share ONE
	//      inline defer drain (and ONE suspend site) instead of duplicating K!
	type deferRetGroup struct {
		key      string
		canReach []bool
		bMerge   ssa.BlockID
		inMem    []ssa.ValueID
		inVals   [][]ssa.ValueID
		loc      goir.SrcLoc
		inlSite  int32
	}
	sig := fn.Sig()
	nRes := sig.NumResults()
	canMergeDeferRet := true
	for ri := range nRes {
		if isLargeAggregateSlot(sig.Result(ri)) {
			canMergeDeferRet = false
			break
		}
	}
	blockDeferRetKey := make(map[ssa.BlockID]string)
	blockDeferRetPos := make(map[ssa.BlockID]int)
	keyCount := make(map[string]int)
	keyReach := make(map[string][]bool)
	keyLoc := make(map[string]goir.SrcLoc)
	keyInl := make(map[string]int32)
	if canMergeDeferRet {
		for _, bid := range rpo {
			ob := fn.Block(bid)
			if ob.Kind() != goir.BlockRet {
				continue
			}
			runPos := -1
			for pos := ob.NumValues() - 1; pos >= 0; pos-- {
				v := fn.Value(ob.ValueID(pos))
				if v.Op() == goir.OpDeferRun {
					runPos = pos
					break
				}
				if v.Op() == goir.OpSelectN {
					continue
				}
				break
			}
			if runPos < 0 {
				continue
			}
			runVID := ob.ValueID(runPos)
			allSelectOfRun := true
			for pos := runPos + 1; pos < ob.NumValues(); pos++ {
				pv := fn.Value(ob.ValueID(pos))
				if pv.Op() != goir.OpSelectN || pv.ArgID(0) != runVID {
					allSelectOfRun = false
					break
				}
			}
			if !allSelectOfRun {
				continue
			}
			buf := make([]byte, len(dl.pushes))
			reach := make([]bool, len(dl.pushes))
			anyReach := false
			for i, d := range dl.pushes {
				if deferCanReach(d, bid, runPos) {
					buf[i] = '1'
					reach[i] = true
					anyReach = true
				} else {
					buf[i] = '0'
				}
			}
			if !anyReach {
				continue
			}
			k := string(buf)
			blockDeferRetKey[bid] = k
			blockDeferRetPos[bid] = runPos
			keyCount[k]++
			if _, ok := keyReach[k]; !ok {
				keyReach[k] = reach
				rv := fn.Value(runVID)
				keyLoc[k] = rv.Loc()
				keyInl[k] = rv.InlSite()
			}
		}
	}

	// 5. Rebuild fn in RPO order with OpDeferPush/OpDeferRun lowered against st
	//    and OpDeferPush @fn$deferUnwind(st) installed in b0.
	rw := newCoroCFGRewriter(work, fn, rpo)
	fb := rw.fb()

	var mergeGroupOrder []string
	mergeGroups := make(map[string]*deferRetGroup)
	for _, bid := range rpo {
		k, ok := blockDeferRetKey[bid]
		if !ok || keyCount[k] < 2 {
			continue
		}
		if _, exists := mergeGroups[k]; !exists {
			mergeGroupOrder = append(mergeGroupOrder, k)
			mergeGroups[k] = &deferRetGroup{
				key:      k,
				canReach: keyReach[k],
				bMerge:   fb.AddBlock(),
				inVals:   make([][]ssa.ValueID, nRes),
				loc:      keyLoc[k],
				inlSite:  keyInl[k],
			}
		}
	}

	var stVal ssa.ValueID

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk, curMem, err := rw.beginBlock(origB, nil)
		if err != nil {
			return goir.Func{}, false, false, err
		}
		if origB == 0 {
			// Allocate $deferState on the native stack on the non-suspending fast path;
			// emitInitialColdSuspend lazily promotes a heap copy only if fn actually suspends.
			stRes, mAlloc := fb.Block(curBlk).AddMemOp(goir.OpAlloc, curMem, 0, 0, dl.stateTID, []goir.TypeID{dl.statePtrTID})
			stRes[0].Arg(0).AddFlags(goir.FlagDStack)
			stVal = stRes[0].ID()
			_, mZero := fb.Block(curBlk).AddMemOp(goir.OpMemZero, mAlloc.ID(), 0, 0, 0, nil, stVal)
			_, mPush := fb.Block(curBlk).AddMemOp(goir.OpDeferPush, mZero.ID(), 0, symUnwind, 0, nil, stVal)
			curMem = mPush.ID()
		}

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}
			if embedDrop[vid] {
				continue
			}
			if embedBypassMem[vid] {
				rw.mapVal(vid, curMem)
				continue
			}

			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 {
				src := v.ArgID(0)
				if _, isPush := pushByVal[src]; isPush || runVals[src] {
					if v.IsMemory() {
						rw.mapVal(vid, curMem)
					} else {
						rw.mapVal(vid, emitTypedZero(work, fb, curBlk, v.TypeID()))
					}
					continue
				}
			}

			if v.Op() == goir.OpDeferPush {
				d := dl.pushes[pushByVal[vid]]
				argIDs := make([]ssa.ValueID, len(d.argTypes))
				for j := range d.argTypes {
					if d.argFields[j] < 0 {
						continue
					}
					argID, err := rw.lookup(v.ArgID(j))
					if err != nil {
						return goir.Func{}, false, false, err
					}
					argIDs[j] = argID
				}
				curMem = emitDeferPushToState(fb, h, dl, curBlk, curMem, stVal, d, argIDs)
				if v.IsMemory() {
					rw.mapVal(vid, curMem)
				} else if !v.Type().IsTuple() {
					rw.mapVal(vid, emitTypedZero(work, fb, curBlk, v.TypeID()))
				}
				continue
			}

			if v.Op() == goir.OpIntrinsic && v.SymName() == "__llgo.eh.disarmDefer" && !dl.useDynList {
				curMem = emitDeferDisarmInState(fb, h, dl, curBlk, curMem, stVal, v.AuxInt())
				rw.mapVal(vid, curMem)
				continue
			}

			if v.Op() == goir.OpDeferRun {
				if mk, ok := blockDeferRetKey[origB]; ok && pos == blockDeferRetPos[origB] && mergeGroups[mk] != nil {
					if v.IsMemory() {
						rw.mapVal(vid, curMem)
					} else if !v.Type().IsTuple() {
						rw.mapVal(vid, emitTypedZero(work, fb, curBlk, v.TypeID()))
					}
					continue
				}
				curBlk, curMem = emitDeferDrainFromState(work, fb, h, dl, curBlk, curMem, stVal, v.Loc(), v.InlSite(), func(d deferPushDesc) bool {
					return deferCanReach(d, origB, pos)
				})
				if v.IsMemory() {
					rw.mapVal(vid, curMem)
				} else if !v.Type().IsTuple() {
					rw.mapVal(vid, emitTypedZero(work, fb, curBlk, v.TypeID()))
				}
				continue
			}

			if _, curMem, err = rw.clone(curBlk, v, curMem, false, func(old ssa.ValueID) (ssa.ValueID, error) {
				if el, ok := embedByPtr[old]; ok {
					return fb.Block(curBlk).AddOp(goir.OpFieldAddr, el.ptrTID, ssa.NoValue, int64(el.fieldIdx), 0, 0, stVal).ID(), nil
				}
				return rw.lookup(old)
			}); err != nil {
				return goir.Func{}, false, false, err
			}
		}

		if mk, ok := blockDeferRetKey[origB]; ok {
			if grp := mergeGroups[mk]; grp != nil {
				grp.inMem = append(grp.inMem, curMem)
				for ri := range nRes {
					mv, err := rw.lookup(ob.Control(ri))
					if err != nil {
						return goir.Func{}, false, false, err
					}
					grp.inVals[ri] = append(grp.inVals[ri], mv)
				}
				fb.SetBlock(curBlk, goir.Plain(grp.bMerge))
				fb.SetBlockLoc(curBlk, ob.TermLoc(), ob.TermInlSite())
				continue
			}
		}

		if err := rw.finishBlock(origB, curBlk, curMem); err != nil {
			return goir.Func{}, false, false, err
		}
	}

	for _, k := range mergeGroupOrder {
		grp := mergeGroups[k]
		if len(grp.inMem) == 0 {
			fb.SetBlock(grp.bMerge, goir.Unreachable())
			continue
		}
		mMerge := phiOrSingle(fb, grp.bMerge, h.memTID, grp.inMem)
		rets := make([]ssa.ValueID, nRes)
		for ri := range nRes {
			rets[ri] = phiOrSingle(fb, grp.bMerge, sig.ResultID(ri), grp.inVals[ri])
		}
		endBlk, _ := emitDeferDrainFromState(work, fb, h, dl, grp.bMerge, mMerge, stVal, grp.loc, grp.inlSite, func(d deferPushDesc) bool {
			return d.idx < len(grp.canReach) && grp.canReach[d.idx]
		})
		fb.SetBlock(endBlk, goir.Ret(rets...))
		fb.SetBlockLoc(endBlk, grp.loc, grp.inlSite)
	}

	rw.finish(nil)
	return work.Func(fn.Sym()), true, unwindNeedsSplit, nil
}
