package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// computeElidedNilChecks runs a sound dominator-tree non-nil analysis over
// fl.goFn (after inlining and coroutine lowering) and returns
// the set of OpNilCheck, OpCallIndirect, and OpIfaceCall ValueIDs whose target
// is guaranteed non-nil along all paths from entry.
//
// Proved sources:
//  1. Inherently non-nil ops (OpAlloc, OpHeapAlloc, OpGlobalAddr, OpFuncAddr,
//     OpMakeClosure, OpClosureEnv, OpMapMake, OpChanMake, OpMapIterInit,
//     OpCoroAllocFrame, 1/2-arg OpSliceMake, and concrete OpMakeIface).
//  2. Non-memory OpPhi whose reachable incoming operands are all base non-nil.
//  3. OpFieldAddr, OpIndexAddr, and pointer-to-pointer OpConvert of any
//     provably non-nil base pointer.
//  4. OpLoad from a non-escaping single-store OpAlloc whose dominating store
//     writes a provably non-nil value.
//  5. Dominating OpNilCheck / OpCallIndirect / OpIfaceCall (control only
//     continues past them when the checked pointer/interface is non-nil).
//  6. Single-predecessor conditional branch edges refining `p != nil`,
//     `!(p == nil)`, `iface != nil`, `OpIfaceType(iface) != nil`, and inverses.
func (fl *funcLowerer) computeElidedNilChecks(rpo []ssa.BlockID) (map[ssa.ValueID]bool, map[ssa.ValueID]bool) {
	fn := fl.goFn
	nBlks := fn.NumBlocks()
	nVals := fn.NumValues()
	if nBlks == 0 || nVals == 0 || len(rpo) == 0 {
		return nil, nil
	}

	hasCheck := false
	for _, bid := range rpo {
		gb := fn.Block(bid)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			if v.HasFlag(goir.FlagNonNil) {
				continue
			}
			switch v.Op() {
			case goir.OpNilCheck, goir.OpIfaceCall:
				hasCheck = true
			case goir.OpCallIndirect:
				if !v.HasFlag(goir.FlagDirectCall) {
					hasCheck = true
				}
			}
			if hasCheck {
				break
			}
		}
		if hasCheck {
			break
		}
	}
	if !hasCheck {
		return nil, nil
	}

	dt := fn.DomTree()
	inReach := make([]bool, nBlks)
	for _, bid := range rpo {
		inReach[bid] = true
	}
	domChildren := make([][]ssa.BlockID, nBlks)
	for _, bid := range rpo {
		if bid == 0 {
			continue
		}
		p := dt.IDom(bid)
		if p != ssa.NoBlock && int(p) < nBlks {
			domChildren[p] = append(domChildren[p], bid)
		}
	}

	isPtrLike := func(v goir.Value) bool {
		if !v.Valid() || v.IsMemory() || v.Type().IsTuple() {
			return false
		}
		switch v.Type().Kind() {
		case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
			return true
		case goir.TypeFunc:
			return !v.Type().IsNativeFunc()
		}
		return false
	}
	isIfaceVal := func(v goir.Value) bool {
		return v.Valid() && !v.IsMemory() && !v.Type().IsTuple() && v.Type().Kind() == goir.TypeInterface
	}
	isNilOrZero := func(v goir.Value) bool {
		if !v.Valid() {
			return false
		}
		return v.Op() == goir.OpConstNil || v.Op() == goir.OpConstZero || (v.Op() == goir.OpConstInt && v.AuxInt() == 0)
	}

	// Find non-escaping single-store OpAlloc slots (whose data projection is
	// OpSelectN(0) of OpAlloc) so dominating stores of non-nil values propagate
	// through loads.
	type singleStoreInfo struct {
		src   ssa.ValueID
		stBlk ssa.BlockID
		stPos int
	}
	allocPtrOf := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		gb := fn.Block(bid)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			if v.Op() == goir.OpSelectN && v.AuxInt() == 0 && v.NumArgs() > 0 && v.Arg(0).Op() == goir.OpAlloc {
				allocPtrOf[v.ID()] = true
			}
		}
	}
	var singleStore map[ssa.ValueID]singleStoreInfo
	if len(allocPtrOf) > 0 {
		storeCnt := make(map[ssa.ValueID]int)
		storeInfo := make(map[ssa.ValueID]singleStoreInfo)
		allocBad := make(map[ssa.ValueID]bool)
		for _, bid := range rpo {
			gb := fn.Block(bid)
			for ci := range gb.NumControls() {
				cid := gb.Control(ci)
				if allocPtrOf[cid] {
					allocBad[cid] = true
				}
			}
			for pos := range gb.NumValues() {
				v := gb.Value(pos)
				for ai := range v.NumArgs() {
					aid := v.ArgID(ai)
					if !allocPtrOf[aid] {
						continue
					}
					if v.Op() == goir.OpLoad && ai == 0 {
						continue
					}
					if v.Op() == goir.OpStore && ai == 0 && v.NumArgs() >= 2 {
						storeCnt[aid]++
						if storeCnt[aid] == 1 {
							storeInfo[aid] = singleStoreInfo{src: v.ArgID(1), stBlk: bid, stPos: pos}
						} else {
							allocBad[aid] = true
						}
						continue
					}
					allocBad[aid] = true
				}
			}
		}
		singleStore = make(map[ssa.ValueID]singleStoreInfo, len(storeInfo))
		for pid, info := range storeInfo {
			if storeCnt[pid] == 1 && !allocBad[pid] {
				singleStore[pid] = info
			}
		}
	}

	// Seed base non-nil facts valid anywhere the SSA value is defined.
	// Note: goir.FlagNonNil on OpLoad/OpStore/OpCallIndirect/OpIfaceCall/OpNilCheck
	// proves the instruction's input pointer operand Arg(0) is non-nil, NEVER that
	// its result value is non-nil.
	basePtr := make([]bool, nVals)
	baseIface := make([]bool, nVals)
	for _, bid := range rpo {
		gb := fn.Block(bid)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			vid := v.ID()
			switch v.Op() {
			case goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpClosureEnv:
				if isPtrLike(v) {
					basePtr[vid] = true
				}
			case goir.OpSelectN:
				if v.AuxInt() != 0 || v.NumArgs() == 0 {
					continue
				}
				src := v.Arg(0)
				switch src.Op() {
				case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMakeClosure,
					goir.OpMapMake, goir.OpChanMake, goir.OpMapIterInit, goir.OpCoroAllocFrame:
					if isPtrLike(v) {
						basePtr[vid] = true
					}
				case goir.OpMakeIface:
					if src.NumArgs() > 0 && isIfaceVal(v) {
						dt := fl.pl.pkg.Type(src.AuxType())
						if src.AuxType() == 0 {
							dt = src.Arg(0).Type()
						}
						if dt.Valid() && dt.Kind() != goir.TypeInterface {
							baseIface[vid] = true
						}
					}
				}
			case goir.OpMakeIface:
				if v.NumArgs() > 0 && isIfaceVal(v) {
					dt := fl.pl.pkg.Type(v.AuxType())
					if v.AuxType() == 0 {
						dt = v.Arg(0).Type()
					}
					if dt.Valid() && dt.Kind() != goir.TypeInterface {
						baseIface[vid] = true
					}
				}
			case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMakeClosure,
				goir.OpMapMake, goir.OpChanMake, goir.OpMapIterInit, goir.OpCoroAllocFrame:
				if isPtrLike(v) {
					basePtr[vid] = true
				}
			}
		}
	}

	// Propagate base non-nil through OpFieldAddr, OpIndexAddr, ptr OpConvert,
	// and all-non-nil OpPhi.
	for changed := true; changed; {
		changed = false
		for _, bid := range rpo {
			gb := fn.Block(bid)
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				vid := v.ID()
				if basePtr[vid] || baseIface[vid] {
					continue
				}
				switch v.Op() {
				case goir.OpFieldAddr:
					if v.NumArgs() >= 1 && basePtr[v.ArgID(0)] {
						basePtr[vid] = true
						changed = true
					}
				case goir.OpIndexAddr:
					if v.NumArgs() >= 1 {
						arg := v.Arg(0)
						if arg.Type().Kind() == goir.TypeSlice {
							// 1/2-arg OpSliceMake always sets a non-nil backing ptr.
							src := arg
							if src.Op() == goir.OpSelectN && src.AuxInt() == 0 && src.NumArgs() > 0 {
								src = src.Arg(0)
							}
							if src.Op() == goir.OpSliceMake && src.NumArgs() <= 2 {
								basePtr[vid] = true
								changed = true
							}
						} else if basePtr[v.ArgID(0)] {
							basePtr[vid] = true
							changed = true
						}
					}
				case goir.OpIfaceType:
					if v.NumArgs() >= 1 && baseIface[v.ArgID(0)] {
						basePtr[vid] = true
						changed = true
					}
				case goir.OpConvert:
					if v.NumArgs() >= 1 && isPtrLike(v) && isPtrLike(v.Arg(0)) && basePtr[v.ArgID(0)] {
						basePtr[vid] = true
						changed = true
					}
				case goir.OpPhi:
					if v.IsMemory() || v.NumArgs() == 0 {
						continue
					}
					if isPtrLike(v) {
						allNN, anyPred := true, false
						for pi := range gb.NumPreds() {
							pred := gb.PredEdge(pi).Block()
							if int(pred) >= nBlks || !inReach[pred] || pi >= v.NumArgs() {
								continue
							}
							anyPred = true
							if !basePtr[v.ArgID(pi)] {
								allNN = false
								break
							}
						}
						if anyPred && allNN {
							basePtr[vid] = true
							changed = true
						}
					} else if isIfaceVal(v) {
						allNN, anyPred := true, false
						for pi := range gb.NumPreds() {
							pred := gb.PredEdge(pi).Block()
							if int(pred) >= nBlks || !inReach[pred] || pi >= v.NumArgs() {
								continue
							}
							anyPred = true
							if !baseIface[v.ArgID(pi)] {
								allNN = false
								break
							}
						}
						if anyPred && allNN {
							baseIface[vid] = true
							changed = true
						}
					}
				}
			}
		}
	}

	domPtr := make([]bool, nVals)
	domIface := make([]bool, nVals)
	copy(domPtr, basePtr)
	copy(domIface, baseIface)

	var ptrTrail []ssa.ValueID
	var ifaceTrail []ssa.ValueID

	markPtr := func(vid ssa.ValueID) {
		for depth := 0; depth < 8 && int(vid) >= 0 && int(vid) < nVals; depth++ {
			if !domPtr[vid] {
				domPtr[vid] = true
				ptrTrail = append(ptrTrail, vid)
			}
			v := fn.Value(vid)
			if v.Op() == goir.OpConvert && v.NumArgs() >= 1 && isPtrLike(v) && isPtrLike(v.Arg(0)) {
				vid = v.ArgID(0)
				continue
			}
			if v.Op() == goir.OpIfaceType && v.NumArgs() >= 1 && isIfaceVal(v.Arg(0)) {
				iid := v.ArgID(0)
				if !domIface[iid] {
					domIface[iid] = true
					ifaceTrail = append(ifaceTrail, iid)
				}
			}
			break
		}
	}
	markIface := func(vid ssa.ValueID) {
		if int(vid) >= 0 && int(vid) < nVals && !domIface[vid] {
			domIface[vid] = true
			ifaceTrail = append(ifaceTrail, vid)
		}
	}

	isKnownNonNilIface := func(vid ssa.ValueID, curBlk ssa.BlockID, curPos int) bool {
		if int(vid) < 0 || int(vid) >= nVals {
			return false
		}
		if domIface[vid] {
			return true
		}
		v := fn.Value(vid)
		if v.Op() == goir.OpSelectN && v.AuxInt() == 0 && v.NumArgs() >= 1 && v.Arg(0).Op() == goir.OpLoad {
			ld := v.Arg(0)
			if ld.NumArgs() >= 1 && singleStore != nil {
				if info, ok := singleStore[ld.ArgID(0)]; ok {
					if (info.stBlk == curBlk && info.stPos < curPos) || (info.stBlk != curBlk && dt.Dominates(info.stBlk, curBlk)) {
						return int(info.src) < nVals && domIface[info.src]
					}
				}
			}
		}
		return false
	}

	var isKnownNonNilPtr func(vid ssa.ValueID, curBlk ssa.BlockID, curPos, depth int) bool
	isKnownNonNilPtr = func(vid ssa.ValueID, curBlk ssa.BlockID, curPos, depth int) bool {
		if depth > 8 || int(vid) < 0 || int(vid) >= nVals {
			return false
		}
		if domPtr[vid] {
			return true
		}
		v := fn.Value(vid)
		switch v.Op() {
		case goir.OpFieldAddr:
			if v.NumArgs() >= 1 {
				return isKnownNonNilPtr(v.ArgID(0), curBlk, curPos, depth+1)
			}
		case goir.OpIndexAddr:
			if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() != goir.TypeSlice {
				return isKnownNonNilPtr(v.ArgID(0), curBlk, curPos, depth+1)
			}
		case goir.OpIfaceType:
			if v.NumArgs() >= 1 && isIfaceVal(v.Arg(0)) {
				return isKnownNonNilIface(v.ArgID(0), curBlk, curPos)
			}
		case goir.OpConvert:
			if v.NumArgs() >= 1 && isPtrLike(v) && isPtrLike(v.Arg(0)) {
				return isKnownNonNilPtr(v.ArgID(0), curBlk, curPos, depth+1)
			}
		case goir.OpSelectN:
			if v.AuxInt() == 0 && v.NumArgs() >= 1 && v.Arg(0).Op() == goir.OpLoad {
				ld := v.Arg(0)
				if ld.NumArgs() >= 1 && singleStore != nil {
					if info, ok := singleStore[ld.ArgID(0)]; ok {
						if (info.stBlk == curBlk && info.stPos < curPos) || (info.stBlk != curBlk && dt.Dominates(info.stBlk, curBlk)) {
							return isKnownNonNilPtr(info.src, curBlk, curPos, depth+1)
						}
					}
				}
			}
		}
		return false
	}

	refineCond := func(cond ssa.ValueID, truth bool) {
		for depth := 0; depth < 6 && int(cond) >= 0 && int(cond) < nVals; depth++ {
			cv := fn.Value(cond)
			if cv.Op() == goir.OpNot && cv.NumArgs() >= 1 {
				cond = cv.ArgID(0)
				truth = !truth
				continue
			}
			wantNE := truth
			if (wantNE && cv.Op() == goir.OpCmpNE) || (!wantNE && cv.Op() == goir.OpCmpEQ) {
				if cv.NumArgs() >= 2 {
					var target ssa.ValueID = ssa.NoValue
					if isNilOrZero(cv.Arg(1)) {
						target = cv.ArgID(0)
					} else if isNilOrZero(cv.Arg(0)) {
						target = cv.ArgID(1)
					}
					if target != ssa.NoValue && int(target) < nVals {
						tv := fn.Value(target)
						if isPtrLike(tv) {
							markPtr(target)
						} else if isIfaceVal(tv) {
							markIface(target)
						}
					}
				}
			}
			break
		}
	}

	var elided map[ssa.ValueID]bool
	var implicitGuards map[ssa.ValueID]bool
	markElided := func(id ssa.ValueID) {
		if elided == nil {
			elided = make(map[ssa.ValueID]bool)
		}
		elided[id] = true
	}
	markImplicitGuard := func(id ssa.ValueID) {
		if implicitGuards == nil {
			implicitGuards = make(map[ssa.ValueID]bool)
		}
		implicitGuards[id] = true
	}

	canUseImplicitNil := supportsImplicitNilCheck(fl.pl.opts) &&
		!fl.pl.pkg.Policy().IsRuntimePkg() &&
		!fl.goFn.Sig().IsNativeFunc() &&
		!fl.pl.cCallbackTargets[fl.goFn.Sym()] &&
		((!fl.hasDefer && !fl.ownsDStackFrame) || fl.canUseFaultB1ImplicitNil(rpo))

	var inLoop []bool
	isInLoop := func(b ssa.BlockID) bool {
		if inLoop == nil {
			inLoop = make([]bool, nBlks)
			for _, lp := range dt.Loops(fn) {
				for _, lb := range lp.Blocks {
					if int(lb) < nBlks {
						inLoop[lb] = true
					}
				}
			}
		}
		return int(b) < len(inLoop) && inLoop[b]
	}

	var dfs func(bid ssa.BlockID)
	dfs = func(bid ssa.BlockID) {
		pMark := len(ptrTrail)
		iMark := len(ifaceTrail)

		gb := fn.Block(bid)
		if bid != 0 {
			predBlk := ssa.NoBlock
			predCount := 0
			for pi := range gb.NumPreds() {
				p := gb.PredEdge(pi).Block()
				if int(p) < nBlks && inReach[p] {
					predBlk = p
					predCount++
				}
			}
			if predCount == 1 && predBlk != ssa.NoBlock {
				pb := fn.Block(predBlk)
				if pb.Kind() == goir.BlockIf && pb.NumControls() > 0 && pb.NumSuccs() >= 2 && pb.Succ(0) != pb.Succ(1) {
					if pb.Succ(0) == bid {
						refineCond(pb.Control(0), true)
					} else if pb.Succ(1) == bid {
						refineCond(pb.Control(0), false)
					}
				}
			}
		}

		for pos := range gb.NumValues() {
			v := gb.Value(pos)
			vid := v.ID()
			switch v.Op() {
			case goir.OpFieldAddr:
				if v.NumArgs() >= 1 && isKnownNonNilPtr(v.ArgID(0), bid, pos, 0) {
					markPtr(vid)
				}
			case goir.OpIndexAddr:
				if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() != goir.TypeSlice && isKnownNonNilPtr(v.ArgID(0), bid, pos, 0) {
					markPtr(vid)
				}
			case goir.OpIfaceType:
				if v.NumArgs() >= 1 && isIfaceVal(v.Arg(0)) {
					argID := v.ArgID(0)
					argV := v.Arg(0)
					if isKnownNonNilIface(argID, bid, pos) {
						markPtr(vid)
					} else if canUseImplicitNil && !argV.Type().IsEmptyInterface() &&
						fl.tl.wordSize+fl.tl.addrSize <= implicitNilPageBytes {
						if nilCheckID, ok := fl.findGuaranteedFollowingNilCheck(bid, gb, pos, vid, elided, inReach); ok {
							markElided(nilCheckID)
							markImplicitGuard(vid)
							fl.meta.usedImplicitNilCheck = true
							markIface(argID)
							markPtr(vid)
						}
					}
				}
			case goir.OpMakeIface:
				if v.NumArgs() >= 1 && isIfaceVal(v) && isIfaceVal(v.Arg(0)) && isKnownNonNilIface(v.ArgID(0), bid, pos) {
					markIface(vid)
				}
			case goir.OpConvert:
				if v.NumArgs() >= 1 && isPtrLike(v) && isPtrLike(v.Arg(0)) && isKnownNonNilPtr(v.ArgID(0), bid, pos, 0) {
					markPtr(vid)
				}
			case goir.OpSelectN:
				if v.AuxInt() == 0 && v.NumArgs() >= 1 {
					src := v.Arg(0)
					if src.Op() == goir.OpLoad {
						if isPtrLike(v) && isKnownNonNilPtr(vid, bid, pos, 0) {
							markPtr(vid)
						} else if isIfaceVal(v) && isKnownNonNilIface(vid, bid, pos) {
							markIface(vid)
						}
					} else if src.Op() == goir.OpMakeIface && src.NumArgs() >= 1 && isIfaceVal(v) &&
						isIfaceVal(src.Arg(0)) && isKnownNonNilIface(src.ArgID(0), bid, pos) {
						markIface(vid)
					}
				}
			case goir.OpNilCheck:
				if v.NumArgs() == 0 {
					continue
				}
				argID := v.ArgID(0)
				argV := v.Arg(0)
				if isIfaceVal(argV) {
					if !v.HasFlag(goir.FlagNonNil) && isKnownNonNilIface(argID, bid, pos) {
						markElided(vid)
					} else if !v.HasFlag(goir.FlagNonNil) && canUseImplicitNil {
						if guardID, ok := fl.findGuaranteedZeroPageIfaceCall(bid, gb, pos, argID, elided, inReach); ok {
							markElided(vid)
							markImplicitGuard(guardID)
							fl.meta.usedImplicitNilCheck = true
						}
						markIface(argID)
					} else {
						markIface(argID)
					}
				} else if isPtrLike(argV) {
					if !v.HasFlag(goir.FlagNonNil) && isKnownNonNilPtr(argID, bid, pos, 0) {
						markElided(vid)
					} else if !v.HasFlag(goir.FlagNonNil) && canUseImplicitNil {
						if guardID, ok := fl.findGuaranteedZeroPageAccess(bid, gb, pos, v, argID, elided, inReach, isInLoop); ok {
							markElided(vid)
							markImplicitGuard(guardID)
							fl.meta.usedImplicitNilCheck = true
						}
						markPtr(argID)
					} else {
						markPtr(argID)
					}
				}
			case goir.OpCallIndirect:
				if v.HasFlag(goir.FlagDirectCall) || v.NumArgs() == 0 {
					continue
				}
				fvID := v.ArgID(0)
				fv := v.Arg(0)
				if isPtrLike(fv) {
					if !v.HasFlag(goir.FlagNonNil) && isKnownNonNilPtr(fvID, bid, pos, 0) {
						markElided(vid)
					} else if !v.HasFlag(goir.FlagNonNil) && canUseImplicitNil && !fv.Type().IsNativeFunc() {
						markElided(vid)
						markImplicitGuard(vid)
						fl.meta.usedImplicitNilCheck = true
						markPtr(fvID)
					} else {
						markPtr(fvID)
					}
				}
			case goir.OpIfaceCall:
				if v.NumArgs() == 0 {
					continue
				}
				iid := v.ArgID(0)
				if isIfaceVal(v.Arg(0)) {
					if !v.HasFlag(goir.FlagNonNil) && isKnownNonNilIface(iid, bid, pos) {
						markElided(vid)
					} else if !v.HasFlag(goir.FlagNonNil) && canUseImplicitNil {
						if funOff, _, _ := fl.ifaceCallFunOffset(v); funOff+fl.tl.wordSize <= implicitNilPageBytes {
							markElided(vid)
							markImplicitGuard(vid)
							fl.meta.usedImplicitNilCheck = true
						}
						markIface(iid)
					} else {
						markIface(iid)
					}
				}
			}
		}

		for _, child := range domChildren[bid] {
			dfs(child)
		}

		for len(ptrTrail) > pMark {
			last := ptrTrail[len(ptrTrail)-1]
			ptrTrail = ptrTrail[:len(ptrTrail)-1]
			domPtr[last] = false
		}
		for len(ifaceTrail) > iMark {
			last := ifaceTrail[len(ifaceTrail)-1]
			ifaceTrail = ifaceTrail[:len(ifaceTrail)-1]
			domIface[last] = false
		}
	}

	dfs(0)
	return elided, implicitGuards
}
