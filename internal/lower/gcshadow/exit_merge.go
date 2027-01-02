package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countLeadingPhis(preFn *lir.Func, ob *lir.Block) int {
	n := 0
	for n < ob.NumValues() && preFn.ValOp(ob.ValueID(n)) == lir.OpPhi {
		n++
	}
	return n
}

func blockStartsWithPhi(preFn *lir.Func, bid ssa.BlockID) bool {
	ob := preFn.Block(bid)
	return ob.NumValues() > 0 && preFn.ValOp(ob.ValueID(0)) == lir.OpPhi
}

type popCallKey struct {
	sym      string
	arg0     ssa.ValueID
	arg1     ssa.ValueID
	depthSub uint8 // 0: none, 1: native TLS m.ehCallDepth--, 2: global runtime.ehCallDepth--
}

type compactTrampKey struct {
	pop      popCallKey
	origSucc ssa.BlockID
}

type compactBlockMatch struct {
	isRet      bool
	popKey     popCallKey
	origSucc   ssa.BlockID // valid when !isRet
	popIdx     int         // index of stripped gcPop call
	depthStart int         // >=0 when trailing depth-- sequence is also hoisted
	depthEnd   int
}

func isPureConstOp(op lir.Op) bool {
	switch op {
	case lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero:
		return true
	}
	return false
}

func matchMergeableGCPopVal(fn *lir.Func, vid ssa.ValueID) (popCallKey, bool) {
	if fn.ValOp(vid) != lir.OpCall || !fn.ValHasFlag(vid, lir.FlagNoUnwind) {
		return popCallKey{}, false
	}
	sym := fn.ValAuxSym(vid)
	nargs := fn.NumValueArgs(vid)
	if sym == "__llgo.pm.gcPop" && nargs == 0 {
		return popCallKey{sym: sym, arg0: ssa.NoValue, arg1: ssa.NoValue}, true
	}
	if sym == "runtime.gcPop" && nargs == 2 {
		a0, a1 := fn.ValueArg(vid, 0), fn.ValueArg(vid, 1)
		if fn.ValueBlock(a0) == 0 && fn.ValueBlock(a1) == 0 {
			return popCallKey{sym: sym, arg0: a0, arg1: a1}, true
		}
	}
	return popCallKey{}, false
}

// matchTrailingDepthSub matches the exact emitDepthDelta(OpISub) sequence
// emitted by lowerReturnFlagEH right after gcPop before BlockRet:
//   - Native TLS (7 ops): SymAddr(gTLS) -> Load -> FieldPtr(m.ehCallDepth) -> Load -> ConstInt(1) -> ISub -> Store
//   - Global (5 ops):     SymAddr(runtime.ehCallDepth) -> Load -> ConstInt(1) -> ISub -> Store
func matchTrailingDepthSub(fn *lir.Func, b *lir.Block, start, end int) (uint8, bool) {
	n := end - start
	if n == 7 {
		v0, v1, v2, v3, v4, v5, v6 := b.ValueID(start), b.ValueID(start+1), b.ValueID(start+2),
			b.ValueID(start+3), b.ValueID(start+4), b.ValueID(start+5), b.ValueID(start+6)
		if fn.ValOp(v0) == lir.OpSymAddr && fn.ValAuxSym(v0) == "runtime.gTLS" &&
			fn.ValOp(v1) == lir.OpLoad && fn.NumValueArgs(v1) == 1 && fn.ValueArg(v1, 0) == v0 &&
			fn.ValOp(v2) == lir.OpFieldPtr && fn.ValAuxSym(v2) == "m.ehCallDepth" && fn.NumValueArgs(v2) == 1 && fn.ValueArg(v2, 0) == v1 &&
			fn.ValOp(v3) == lir.OpLoad && fn.NumValueArgs(v3) == 1 && fn.ValueArg(v3, 0) == v2 &&
			fn.ValOp(v4) == lir.OpConstInt && fn.ValAuxInt(v4) == 1 &&
			fn.ValOp(v5) == lir.OpISub && fn.NumValueArgs(v5) == 2 && fn.ValueArg(v5, 0) == v3 && fn.ValueArg(v5, 1) == v4 &&
			fn.ValOp(v6) == lir.OpStore && fn.NumValueArgs(v6) == 2 && fn.ValueArg(v6, 0) == v2 && fn.ValueArg(v6, 1) == v5 {
			return 1, true
		}
	} else if n == 5 {
		v0, v1, v2, v3, v4 := b.ValueID(start), b.ValueID(start+1), b.ValueID(start+2), b.ValueID(start+3), b.ValueID(start+4)
		if fn.ValOp(v0) == lir.OpSymAddr && fn.ValAuxSym(v0) == "runtime.ehCallDepth" &&
			fn.ValOp(v1) == lir.OpLoad && fn.NumValueArgs(v1) == 1 && fn.ValueArg(v1, 0) == v0 &&
			fn.ValOp(v2) == lir.OpConstInt && fn.ValAuxInt(v2) == 1 &&
			fn.ValOp(v3) == lir.OpISub && fn.NumValueArgs(v3) == 2 && fn.ValueArg(v3, 0) == v1 && fn.ValueArg(v3, 1) == v2 &&
			fn.ValOp(v4) == lir.OpStore && fn.NumValueArgs(v4) == 2 && fn.ValueArg(v4, 0) == v0 && fn.ValueArg(v4, 1) == v3 {
			return 2, true
		}
	}
	return 0, false
}

func matchCompactGCPopBlock(fn *lir.Func, bid ssa.BlockID) (compactBlockMatch, bool) {
	b := fn.Block(bid)
	n := b.NumValues()
	if n == 0 || blockStartsWithLandingPad(fn, b) || blockHasMustTail(fn, b) {
		return compactBlockMatch{}, false
	}
	switch b.Kind() {
	case lir.BlockRet:
		// Skip pure trailing constants (e.g. emitRetFlagZeroOrCoroRet in unwExit).
		end := n
		for end > 0 && isPureConstOp(fn.ValOp(b.ValueID(end-1))) {
			end--
		}
		if end == 0 {
			return compactBlockMatch{}, false
		}
		if key, ok := matchMergeableGCPopVal(fn, b.ValueID(end-1)); ok {
			return compactBlockMatch{
				isRet:      true,
				popKey:     key,
				popIdx:     end - 1,
				depthStart: -1,
				depthEnd:   -1,
			}, true
		}
		for _, seqLen := range []int{7, 5} {
			if end-seqLen-1 < 0 {
				continue
			}
			dsKind, ok := matchTrailingDepthSub(fn, b, end-seqLen, end)
			if !ok {
				continue
			}
			key, ok := matchMergeableGCPopVal(fn, b.ValueID(end-seqLen-1))
			if !ok {
				continue
			}
			// Ensure no return control references any value inside the stripped depth-- sequence.
			badCtrl := false
			for ci := range b.NumControls() {
				cid := b.Control(ci)
				for di := end - seqLen; di < end; di++ {
					if b.ValueID(di) == cid {
						badCtrl = true
						break
					}
				}
				if badCtrl {
					break
				}
			}
			if badCtrl {
				continue
			}
			key.depthSub = dsKind
			return compactBlockMatch{
				isRet:      true,
				popKey:     key,
				popIdx:     end - seqLen - 1,
				depthStart: end - seqLen,
				depthEnd:   end,
			}, true
		}
	case lir.BlockPlain:
		if b.NumSuccs() != 1 || b.Succ(0) == bid {
			return compactBlockMatch{}, false
		}
		if key, ok := matchMergeableGCPopVal(fn, b.ValueID(n-1)); ok {
			return compactBlockMatch{
				isRet:      false,
				popKey:     key,
				origSucc:   b.Succ(0),
				popIdx:     n - 1,
				depthStart: -1,
				depthEnd:   -1,
			}, true
		}
	}
	return compactBlockMatch{}, false
}

// CompactGCPopExits merges duplicate trailing gcPop epilogues across each
// function in cgu under -Os/-Oz:
//   - >= 2 BlockRet exits (including normal returns and Tier-2 unwExit zero
//     returns) sharing the same trailing gcPop (and optional ehCallDepth--)
//     merge into one shared epilogue block with OpPhi for differing results.
//   - >= 2 BlockPlain exits targeting the same successor with the same
//     trailing gcPop merge into one shared pop trampoline (threading leading
//     OpPhis when the successor starts with OpPhi).
func CompactGCPopExits(cgu *lir.CGU, cache *ssa.Cache) {
	if cgu == nil {
		return
	}
	for fnIdx, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() < 2 || fn.Spec.Linkage == lir.LinkAvailableExternally {
			continue
		}
		if isLocalReplicableRuntimeHookSym(fn.Spec.Sym) ||
			fn.Spec.Sym == "__llgo.pm.gcPop" || fn.Spec.Sym == "runtime.gcPop" {
			continue
		}
		if postFn := compactFuncGCPopExits(cgu, fn, cache); postFn != nil {
			cgu.Funcs[fnIdx] = postFn
		}
	}
}

func compactFuncGCPopExits(cgu *lir.CGU, preFn *lir.Func, cache *ssa.Cache) *lir.Func {
	nBlocks := preFn.NumBlocks()
	if cache != nil {
		cache.Reset()
	}
	dt := ssa.BuildDomTreeWithCache(preFn, cache)
	rpo := dt.RPO()

	var matches map[ssa.BlockID]compactBlockMatch
	var retCounts map[popCallKey]int
	var retKeyOrder []popCallKey
	var trampCounts map[compactTrampKey]int
	var trampKeyOrder []compactTrampKey

	for _, bid := range rpo {
		m, ok := matchCompactGCPopBlock(preFn, bid)
		if !ok {
			continue
		}
		if matches == nil {
			matches = make(map[ssa.BlockID]compactBlockMatch, 8)
		}
		matches[bid] = m
		if m.isRet {
			if retCounts == nil {
				retCounts = make(map[popCallKey]int, 2)
			}
			if retCounts[m.popKey] == 0 {
				retKeyOrder = append(retKeyOrder, m.popKey)
			}
			retCounts[m.popKey]++
		} else {
			tk := compactTrampKey{pop: m.popKey, origSucc: m.origSucc}
			if trampCounts == nil {
				trampCounts = make(map[compactTrampKey]int, 4)
			}
			if trampCounts[tk] == 0 {
				trampKeyOrder = append(trampKeyOrder, tk)
			}
			trampCounts[tk]++
		}
	}

	anyMerged := false
	for _, k := range retKeyOrder {
		if retCounts[k] >= 2 {
			anyMerged = true
			break
		}
	}
	if !anyMerged {
		for _, k := range trampKeyOrder {
			if trampCounts[k] >= 2 {
				anyMerged = true
				break
			}
		}
	}
	if !anyMerged {
		return nil
	}

	// Ensure stripped depth-- values are never referenced by DebugMeta or other blocks.
	var unsafeDepthVal map[ssa.ValueID]bool
	if preFn.DebugMeta != nil {
		for _, vm := range preFn.DebugMeta.Vars {
			if vm.ValueID != ssa.NoValue {
				if unsafeDepthVal == nil {
					unsafeDepthVal = make(map[ssa.ValueID]bool, 8)
				}
				unsafeDepthVal[vm.ValueID] = true
			}
		}
	}
	for bid, m := range matches {
		if m.depthStart < 0 {
			continue
		}
		ob := preFn.Block(bid)
		bad := false
		for vi := m.depthStart; vi < m.depthEnd; vi++ {
			if unsafeDepthVal[ob.ValueID(vi)] {
				bad = true
				break
			}
		}
		if bad {
			delete(matches, bid)
			retCounts[m.popKey]--
		}
	}

	postFn := cgu.NewDetachedFunc(preFn.Spec)
	postFn.Reserve(nBlocks+len(retKeyOrder)+len(trampKeyOrder), preFn.NumValues()+16, preFn.NumValues()*2+16)

	newBlk := make([]ssa.BlockID, nBlocks)
	for bi := range nBlocks {
		newBlk[bi] = postFn.AddBlock()
	}

	type sharedRetGroup struct {
		key       popCallKey
		blk       ssa.BlockID
		sampleBid ssa.BlockID
		sampleMat compactBlockMatch
		incoming  [][]ssa.ValueID
	}
	type sharedTrampGroup struct {
		key           compactTrampKey
		blk           ssa.BlockID
		sampleBid     ssa.BlockID
		sampleMat     compactBlockMatch
		inPrePredIdxs []int
	}
	retGroups := make(map[popCallKey]*sharedRetGroup)
	var retGroupOrder []*sharedRetGroup
	for _, k := range retKeyOrder {
		if retCounts[k] >= 2 {
			g := &sharedRetGroup{key: k, blk: postFn.AddBlock(), sampleBid: ssa.NoBlock}
			retGroups[k] = g
			retGroupOrder = append(retGroupOrder, g)
		}
	}
	trampGroups := make(map[compactTrampKey]*sharedTrampGroup)
	var trampGroupOrder []*sharedTrampGroup
	for _, k := range trampKeyOrder {
		if trampCounts[k] >= 2 {
			g := &sharedTrampGroup{key: k, blk: postFn.AddBlock(), sampleBid: ssa.NoBlock}
			trampGroups[k] = g
			trampGroupOrder = append(trampGroupOrder, g)
		}
	}
	if len(retGroupOrder) == 0 && len(trampGroupOrder) == 0 {
		return nil
	}

	reachable := make([]bool, nBlocks)
	blockOrder := make([]ssa.BlockID, 0, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
		blockOrder = append(blockOrder, bid)
	}
	for bi := range nBlocks {
		if !reachable[bi] {
			blockOrder = append(blockOrder, ssa.BlockID(bi))
		}
	}

	type blockEdge struct{ from, to ssa.BlockID }
	type compactPhiPred struct {
		prePredIdx int
		directVals []ssa.ValueID
	}
	postPredSources := make([][]compactPhiPred, nBlocks)
	var usedEdgeCount map[blockEdge]int
	nextPrePredIdx := func(fromOrig, toOrig ssa.BlockID) int {
		tb := preFn.Block(toOrig)
		nPreds := tb.NumPreds()
		if nPreds <= 1 {
			return 0
		}
		firstIdx := -1
		dup := false
		for pi := range nPreds {
			if tb.Pred(pi) == fromOrig {
				if firstIdx < 0 {
					firstIdx = pi
				} else {
					dup = true
					break
				}
			}
		}
		if !dup {
			if firstIdx < 0 {
				return 0
			}
			return firstIdx
		}
		if usedEdgeCount == nil {
			usedEdgeCount = make(map[blockEdge]int)
		}
		key := blockEdge{from: fromOrig, to: toOrig}
		occ := usedEdgeCount[key]
		usedEdgeCount[key] = occ + 1
		seen := 0
		for pi := range nPreds {
			if tb.Pred(pi) == fromOrig {
				if seen == occ {
					return pi
				}
				seen++
			}
		}
		return 0
	}
	recordPred := func(fromOrig, toOrig ssa.BlockID) {
		if !blockStartsWithPhi(preFn, toOrig) {
			return
		}
		postPredSources[toOrig] = append(postPredSources[toOrig], compactPhiPred{
			prePredIdx: nextPrePredIdx(fromOrig, toOrig),
		})
	}

	valMap := make([]ssa.ValueID, preFn.NumValues())
	type pendingPhi struct {
		prePhi  ssa.ValueID
		postPhi ssa.ValueID
		origBlk ssa.BlockID
		phiIdx  int
	}
	var pendingPhis []pendingPhi
	type deferredVal struct {
		preID  ssa.ValueID
		postID ssa.ValueID
	}
	var deferred []deferredVal

	argBuf := make([]ssa.ValueID, 0, 8)
	ctrlBuf := make([]ssa.ValueID, 0, 4)
	caseBuf := make([]int64, 0, 4)
	succBuf := make([]ssa.BlockID, 0, 4)
	var pv lir.Value

	for _, origBID := range blockOrder {
		ob := preFn.Block(origBID)
		nb := newBlk[origBID]

		var activeRet *sharedRetGroup
		var activeTramp *sharedTrampGroup
		var mat compactBlockMatch
		if m, ok := matches[origBID]; ok {
			if m.isRet {
				if g := retGroups[m.popKey]; g != nil {
					activeRet = g
					mat = m
					if g.sampleBid == ssa.NoBlock {
						g.sampleBid = origBID
						g.sampleMat = m
					}
				}
			} else {
				if g := trampGroups[compactTrampKey{pop: m.popKey, origSucc: m.origSucc}]; g != nil {
					activeTramp = g
					mat = m
					if g.sampleBid == ssa.NoBlock {
						g.sampleBid = origBID
						g.sampleMat = m
					}
				}
			}
		}

		for vi := range ob.NumValues() {
			if activeRet != nil || activeTramp != nil {
				if vi == mat.popIdx || (mat.depthStart >= 0 && vi >= mat.depthStart && vi < mat.depthEnd) {
					continue
				}
			}
			preFn.FillValue(ob.ValueID(vi), &pv)
			if pv.Op == lir.OpPhi {
				nv := postFn.AddValue(nb, lir.OpPhi, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.SetValueFlags(nv, pv.Flags)
				copyValDebugID(postFn, nv, &pv)
				valMap[pv.ID] = nv
				pendingPhis = append(pendingPhis, pendingPhi{prePhi: pv.ID, postPhi: nv, origBlk: origBID, phiIdx: vi})
				continue
			}
			argBuf = argBuf[:0]
			needDefer := false
			for ai := range preFn.NumValueArgs(pv.ID) {
				mapped := valMap[preFn.ValueArg(pv.ID, ai)]
				if mapped == ssa.NoValue {
					needDefer = true
				}
				argBuf = append(argBuf, mapped)
			}
			var nv ssa.ValueID
			if needDefer {
				nv = postFn.AddValue(nb, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym)
				deferred = append(deferred, deferredVal{preID: pv.ID, postID: nv})
			} else {
				nv = postFn.AddValue(nb, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			}
			postFn.SetValueFlags(nv, pv.Flags)
			copyValDebugID(postFn, nv, &pv)
			if csig, hasSig := preFn.CallSig(pv.ID); hasSig {
				postFn.SetCallSig(nv, csig)
			}
			valMap[pv.ID] = nv
		}

		if activeRet != nil {
			var retArgs []ssa.ValueID
			if nC := ob.NumControls(); nC > 0 {
				retArgs = make([]ssa.ValueID, nC)
				for ci := range nC {
					retArgs[ci] = valMap[ob.Control(ci)]
				}
			}
			activeRet.incoming = append(activeRet.incoming, retArgs)
			postFn.SetBlock(nb, lir.BlockPlain, nil, []ssa.BlockID{activeRet.blk})
			copyBlockDebug(postFn.Block(nb), ob)
			continue
		}
		if activeTramp != nil {
			if blockStartsWithPhi(preFn, activeTramp.key.origSucc) {
				activeTramp.inPrePredIdxs = append(activeTramp.inPrePredIdxs, nextPrePredIdx(origBID, activeTramp.key.origSucc))
			}
			postFn.SetBlock(nb, lir.BlockPlain, nil, []ssa.BlockID{activeTramp.blk})
			copyBlockDebug(postFn.Block(nb), ob)
			continue
		}

		ctrlBuf = ctrlBuf[:0]
		for ci := range ob.NumControls() {
			ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
		}
		caseBuf = caseBuf[:0]
		for ci := range ob.NumSwitchCases() {
			caseBuf = append(caseBuf, ob.SwitchCase(ci))
		}
		succBuf = succBuf[:0]
		for si := range ob.NumSuccs() {
			origSucc := ob.Succ(si)
			succBuf = append(succBuf, newBlk[origSucc])
			recordPred(origBID, origSucc)
		}
		postFn.SetBlock(nb, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		copyBlockDebug(postFn.Block(nb), ob)
	}

	emitClonedPop := func(dstBlk ssa.BlockID, sampleBid ssa.BlockID, mat compactBlockMatch) {
		sb := preFn.Block(sampleBid)
		preFn.FillValue(sb.ValueID(mat.popIdx), &pv)
		argBuf = argBuf[:0]
		for ai := range preFn.NumValueArgs(pv.ID) {
			argBuf = append(argBuf, valMap[preFn.ValueArg(pv.ID, ai)])
		}
		nv := postFn.AddValue(dstBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
		postFn.SetValueFlags(nv, pv.Flags)
		if csig, hasSig := preFn.CallSig(pv.ID); hasSig {
			postFn.SetCallSig(nv, csig)
		}
		if mat.depthStart >= 0 {
			localMap := make(map[ssa.ValueID]ssa.ValueID, mat.depthEnd-mat.depthStart)
			for vi := mat.depthStart; vi < mat.depthEnd; vi++ {
				preFn.FillValue(sb.ValueID(vi), &pv)
				argBuf = argBuf[:0]
				for ai := range preFn.NumValueArgs(pv.ID) {
					origArg := preFn.ValueArg(pv.ID, ai)
					if lm, ok := localMap[origArg]; ok {
						argBuf = append(argBuf, lm)
					} else {
						argBuf = append(argBuf, valMap[origArg])
					}
				}
				dnv := postFn.AddValue(dstBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
				postFn.SetValueFlags(dnv, pv.Flags)
				localMap[pv.ID] = dnv
			}
		}
	}

	resTys := postFn.Spec.Sig.Results
	var phiArgs []ssa.ValueID
	for _, g := range retGroupOrder {
		var retVals []ssa.ValueID
		if len(resTys) > 0 && len(g.incoming) > 0 {
			retVals = make([]ssa.ValueID, len(resTys))
			for ri, rt := range resTys {
				first := g.incoming[0][ri]
				same := true
				for ei := 1; ei < len(g.incoming); ei++ {
					if g.incoming[ei][ri] != first {
						same = false
						break
					}
				}
				if same {
					retVals[ri] = first
					continue
				}
				phiArgs = phiArgs[:0]
				for ei := range g.incoming {
					phiArgs = append(phiArgs, g.incoming[ei][ri])
				}
				retVals[ri] = postFn.AddValue(g.blk, lir.OpPhi, rt, 0, "", phiArgs...)
			}
		}
		emitClonedPop(g.blk, g.sampleBid, g.sampleMat)
		postFn.SetBlock(g.blk, lir.BlockRet, retVals, nil)
	}

	for _, g := range trampGroupOrder {
		tb := preFn.Block(g.key.origSucc)
		nPhis := countLeadingPhis(preFn, tb)
		var directVals []ssa.ValueID
		if nPhis > 0 && len(g.inPrePredIdxs) > 0 {
			directVals = make([]ssa.ValueID, nPhis)
			for pi := range nPhis {
				origPhiID := tb.ValueID(pi)
				first := valMap[preFn.ValueArg(origPhiID, g.inPrePredIdxs[0])]
				same := true
				for ei := 1; ei < len(g.inPrePredIdxs); ei++ {
					if valMap[preFn.ValueArg(origPhiID, g.inPrePredIdxs[ei])] != first {
						same = false
						break
					}
				}
				if same {
					directVals[pi] = first
					continue
				}
				phiArgs = phiArgs[:0]
				for _, prePredIdx := range g.inPrePredIdxs {
					phiArgs = append(phiArgs, valMap[preFn.ValueArg(origPhiID, prePredIdx)])
				}
				directVals[pi] = postFn.AddValue(g.blk, lir.OpPhi, preFn.ValTypeID(origPhiID), 0, "", phiArgs...)
			}
		}
		emitClonedPop(g.blk, g.sampleBid, g.sampleMat)
		postFn.SetBlock(g.blk, lir.BlockPlain, nil, []ssa.BlockID{newBlk[g.key.origSucc]})
		if nPhis > 0 && len(directVals) > 0 {
			postPredSources[g.key.origSucc] = append(postPredSources[g.key.origSucc], compactPhiPred{
				prePredIdx: -1,
				directVals: directVals,
			})
		}
	}

	for _, dv := range deferred {
		argBuf = argBuf[:0]
		for ai := range preFn.NumValueArgs(dv.preID) {
			argBuf = append(argBuf, valMap[preFn.ValueArg(dv.preID, ai)])
		}
		postFn.SetValueArgs(dv.postID, argBuf...)
	}
	for _, pp := range pendingPhis {
		order := postPredSources[pp.origBlk]
		argBuf = argBuf[:0]
		for _, src := range order {
			if src.prePredIdx < 0 {
				argBuf = append(argBuf, src.directVals[pp.phiIdx])
			} else {
				argBuf = append(argBuf, valMap[preFn.ValueArg(pp.prePhi, src.prePredIdx)])
			}
		}
		postFn.SetValueArgs(pp.postPhi, argBuf...)
	}

	postFn.DebugMeta = remapFuncDebugMeta(preFn.DebugMeta, valMap, newBlk)
	return postFn
}
