package escape

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const maxUnboxedDeferParams = 16

type deferUnboxCalleePlan struct {
	callee   goir.Func
	skipVals map[ssa.ValueID]bool // OpClosureEnv and OpFieldAddr instructions to omit
	loadCap  map[ssa.ValueID]int  // OpLoad(OpFieldAddr[i](OpClosureEnv)) -> capture index i
}

type deferUnboxSitePlan struct {
	calleeSym string
	cloID     ssa.ValueID
	cloValID  ssa.ValueID
	cloMemID  ssa.ValueID
	pushID    ssa.ValueID
	capArgs   []ssa.ValueID
	capTIDs   []goir.TypeID
	callee    *deferUnboxCalleePlan
}

// unboxDeferOnlyClosures eliminates OpMakeClosure allocations for package-
// private deferred function literals whose closure value is consumed solely as
// arg 0 of one OpDeferPush in the same function (and whose callee symbol has no
// other references in the package). Captures are prepended directly as explicit
// parameters on the deferred callee and passed through OpDeferPush, removing
// the closure allocation and enabling downstream defer-state embedding.
func unboxDeferOnlyClosures(pkg *goir.Package, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) {
	if pkg == nil || pkg.PkgPath() == "runtime" || pkg.NumFuncs() == 0 || pkg.NumSymbols() == 0 {
		return
	}

	nFuncs := pkg.NumFuncs()
	type symRefStats struct {
		makeCloCount int
		deferCount   int
		otherCount   int
		creatorIdx   int
		cloID        ssa.ValueID
		pushID       ssa.ValueID
	}
	stats := make(map[string]*symRefStats, nFuncs/4)
	getStat := func(sym string) *symRefStats {
		st := stats[sym]
		if st == nil {
			st = &symRefStats{creatorIdx: -1, cloID: ssa.NoValue, pushID: ssa.NoValue}
			stats[sym] = st
		}
		return st
	}

	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		for ri := range g.RelocsLen() {
			if sym := g.Reloc(ri).Sym; sym != "" {
				getStat(sym).otherCount++
			}
		}
	}

	for fi := range nFuncs {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case goir.OpMakeClosure, goir.OpDeferPush,
					goir.OpCall, goir.OpFuncAddr, goir.OpGoSpawn, goir.OpGlobalAddr,
					goir.OpForeignCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
				default:
					continue
				}
				if int(v.AuxSym()) >= pkg.NumSymbols() {
					continue
				}
				sym := v.SymName()
				if sym == "" {
					continue
				}
				st := getStat(sym)
				switch v.Op() {
				case goir.OpMakeClosure:
					st.makeCloCount++
					st.creatorIdx = fi
					st.cloID = v.ID()
				case goir.OpDeferPush:
					st.deferCount++
					if st.pushID == ssa.NoValue {
						st.pushID = v.ID()
					}
				default:
					st.otherCount++
				}
			}
		}
	}

	candsByCreator := make(map[int][]string)
	for sym, st := range stats {
		if st.makeCloCount != 1 || st.deferCount != 1 || st.otherCount != 0 || st.creatorIdx < 0 {
			continue
		}
		callee := pkg.Func(sym)
		if !callee.Valid() || !callee.IsDefined() {
			continue
		}
		if callee.IsExported() || callee.Policy()&(goir.PolicyLinkOnce|goir.PolicyWeak|goir.PolicyUintptrEscapes) != 0 {
			continue
		}
		if callee.WasmExportName() != "" || callee.WasmImportName() != "" {
			continue
		}
		sig := callee.Sig()
		if !sig.Valid() || sig.CallConv() != directive.CallConvGo || sig.IsVariadic() {
			continue
		}
		candsByCreator[st.creatorIdx] = append(candsByCreator[st.creatorIdx], sym)
	}
	if len(candsByCreator) == 0 {
		return
	}

	for fi := range nFuncs {
		syms := candsByCreator[fi]
		if len(syms) == 0 {
			continue
		}
		slices.Sort(syms)
		caller := pkg.FuncAt(fi)
		if !caller.IsDefined() || !caller.HasFeature(goir.FeatHasDefer) || !caller.HasFeature(goir.FeatHasAllocSite) {
			continue
		}
		if isCrossPkgInlineCandidate(pkg, facts, caller.Sym()) {
			continue
		}

		rpo := caller.DomTree().RPO()
		if len(rpo) == 0 {
			continue
		}
		nVals := caller.NumValues()
		users := make([][]ssa.ValueID, nVals)
		usedInCtrl := make([]bool, nVals)
		for _, bid := range rpo {
			b := caller.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				v := caller.Value(vid)
				for ai := range v.NumArgs() {
					if arg := v.ArgID(ai); arg != ssa.NoValue {
						users[arg] = append(users[arg], vid)
					}
				}
			}
			for ci := range b.NumControls() {
				if ctrl := b.Control(ci); ctrl != ssa.NoValue {
					usedInCtrl[ctrl] = true
				}
			}
		}

		var plans []deferUnboxSitePlan
		for _, sym := range syms {
			st := stats[sym]
			cloV := caller.Value(st.cloID)
			pushV := caller.Value(st.pushID)
			if !cloV.Valid() || !pushV.Valid() || cloV.Op() != goir.OpMakeClosure || pushV.Op() != goir.OpDeferPush {
				continue
			}
			if !cloV.Type().IsTuple() || goir.IsZeroAllocClosure(cloV) || usedInCtrl[st.cloID] {
				continue
			}
			nCaps := cloV.NumArgs()
			if nCaps == 0 {
				continue
			}
			callee := pkg.Func(sym)
			origParams := callee.Sig().NumParams()
			if nCaps+origParams > maxUnboxedDeferParams || pushV.NumArgs() != origParams+1 {
				continue
			}

			var cloValID, cloMemID ssa.ValueID
			cloBlk := caller.Block(cloV.BlockID())
			for vi := range cloBlk.NumValues() {
				sv := cloBlk.Value(vi)
				if sv.Op() == goir.OpSelectN && sv.NumArgs() == 1 && sv.ArgID(0) == st.cloID {
					if sv.IsMemory() {
						cloMemID = sv.ID()
					} else if sv.AuxInt() == 0 {
						cloValID = sv.ID()
					}
				}
			}
			if cloValID == ssa.NoValue || cloMemID == ssa.NoValue || usedInCtrl[cloValID] {
				continue
			}
			onlyProj := true
			for _, uid := range users[st.cloID] {
				if uid != cloValID && uid != cloMemID {
					onlyProj = false
					break
				}
			}
			if !onlyProj {
				continue
			}
			// cloValID must be consumed solely as arg 0 of pushV.
			if len(users[cloValID]) != 1 || users[cloValID][0] != st.pushID || pushV.ArgID(0) != cloValID {
				continue
			}
			extraUse := false
			for ai := 1; ai < pushV.NumArgs(); ai++ {
				if pushV.ArgID(ai) == cloValID {
					extraUse = true
					break
				}
			}
			if extraUse {
				continue
			}

			capArgs := make([]ssa.ValueID, nCaps)
			capTIDs := make([]goir.TypeID, nCaps)
			capTypes := make([]goir.Type, nCaps)
			capsOK := true
			for ci := range nCaps {
				aid := cloV.ArgID(ci)
				at := caller.Value(aid).Type()
				if !at.Valid() || isLargeAggregateType(at) {
					capsOK = false
					break
				}
				capArgs[ci] = aid
				capTIDs[ci] = at.ID()
				capTypes[ci] = at
			}
			if !capsOK {
				continue
			}

			cPlan, ok := analyzeDeferUnboxCalleeEnv(callee, capTypes)
			if !ok {
				continue
			}
			plans = append(plans, deferUnboxSitePlan{
				calleeSym: sym,
				cloID:     st.cloID,
				cloValID:  cloValID,
				cloMemID:  cloMemID,
				pushID:    st.pushID,
				capArgs:   capArgs,
				capTIDs:   capTIDs,
				callee:    cPlan,
			})
		}
		if len(plans) == 0 {
			continue
		}

		for i := range plans {
			p := &plans[i]
			rebuildUnboxedDeferCallee(pkg, p.callee, p.capTIDs)
			recordUnboxedDeferDerivedFacts(pkg, facts, specFacts, p.calleeSym, p.callee.callee.Sig(), len(p.capTIDs))
		}
		rebuildUnboxedDeferCaller(pkg, caller, plans)
	}
}

func analyzeDeferUnboxCalleeEnv(callee goir.Func, capTypes []goir.Type) (*deferUnboxCalleePlan, bool) {
	rpo := callee.DomTree().RPO()
	if len(rpo) == 0 {
		return nil, false
	}
	nVals := callee.NumValues()
	var envIDs []ssa.ValueID
	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := callee.Value(vid)
			if v.Op() == goir.OpClosureEnv {
				envIDs = append(envIDs, vid)
			}
			for ai := range v.NumArgs() {
				if arg := v.ArgID(ai); arg != ssa.NoValue {
					users[arg] = append(users[arg], vid)
				}
			}
		}
		for ci := range b.NumControls() {
			if ctrl := b.Control(ci); ctrl != ssa.NoValue {
				usedInCtrl[ctrl] = true
			}
		}
	}
	if len(envIDs) == 0 {
		return nil, false
	}

	plan := &deferUnboxCalleePlan{
		callee:   callee,
		skipVals: make(map[ssa.ValueID]bool, len(envIDs)*(1+len(capTypes))),
		loadCap:  make(map[ssa.ValueID]int, len(envIDs)*len(capTypes)),
	}
	for _, envID := range envIDs {
		if usedInCtrl[envID] {
			return nil, false
		}
		envT := callee.Value(envID).Type()
		if !envT.Valid() || envT.Kind() != goir.TypePointer || envT.Elem().Kind() != goir.TypeStruct {
			return nil, false
		}
		st := envT.Elem()
		if st.NumFields() != len(capTypes) {
			return nil, false
		}
		for fi := range st.NumFields() {
			if !st.FieldType(fi).Identical(capTypes[fi]) {
				return nil, false
			}
		}
		plan.skipVals[envID] = true
		for _, faID := range users[envID] {
			if usedInCtrl[faID] {
				return nil, false
			}
			fa := callee.Value(faID)
			if fa.Op() != goir.OpFieldAddr || fa.NumArgs() != 1 || fa.ArgID(0) != envID {
				return nil, false
			}
			fIdx := int(fa.AuxInt())
			if fIdx < 0 || fIdx >= len(capTypes) {
				return nil, false
			}
			plan.skipVals[faID] = true
			for _, ldID := range users[faID] {
				ld := callee.Value(ldID)
				if ld.Op() != goir.OpLoad || ld.NumArgs() != 1 || ld.ArgID(0) != faID || ld.Type().IsTuple() || ld.IsMemory() {
					return nil, false
				}
				if !ld.Type().Identical(capTypes[fIdx]) {
					return nil, false
				}
				plan.loadCap[ldID] = fIdx
			}
		}
	}
	return plan, true
}

func rebuildUnboxedDeferCallee(pkg *goir.Package, plan *deferUnboxCalleePlan, capTIDs []goir.TypeID) {
	fn := plan.callee
	origSig := fn.Sig()
	nCaps := len(capTIDs)
	origParams := origSig.NumParams()
	newParams := make([]goir.TypeID, 0, nCaps+origParams)
	newParams = append(newParams, capTIDs...)
	for i := range origParams {
		newParams = append(newParams, origSig.ParamID(i))
	}
	origResults := make([]goir.TypeID, origSig.NumResults())
	for i := range origResults {
		origResults[i] = origSig.ResultID(i)
	}
	newSigTID := pkg.AddFuncType(newParams, origResults, origSig.CallConv(), false)

	rpo := fn.DomTree().RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

	fb := fn.CloneInto(pkg)
	fb.SetSigID(newSigTID)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	oldToNew := make([]goir.Block, nBlocks)
	for _, bid := range rpo {
		oldToNew[bid] = fb.NewBlock()
	}
	fb.InitMem()
	for pi := range len(newParams) {
		fb.Param(pi)
	}
	valMap := make(map[ssa.ValueID]goir.Value, fn.NumValues())
	type wiredEdge struct {
		oldPredIdx int
	}
	wiredPreds := make([][]wiredEdge, nBlocks)
	emittedPhis := make([][]goir.Value, nBlocks)
	oldPhis := make([][]goir.Value, nBlocks)

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := fn.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		curBlk := oldToNew[oldBid]

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)].ID()
			}
			newPhi := curBlk.AddPhi(v.TypeID(), phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[v.ID()] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], v)
		}

		resolveArg := func(arg ssa.ValueID) ssa.ValueID {
			return valMap[arg].ID()
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			if plan.skipVals[vid] {
				continue
			}
			if capIdx, ok := plan.loadCap[vid]; ok {
				valMap[vid] = fb.Value(fb.Param(capIdx))
				continue
			}
			if v.Op() == goir.OpParam {
				valMap[vid] = fb.Value(fb.Param(int(v.AuxInt()) + nCaps))
				continue
			}
			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveArg)
			valMap[vid] = nv
		}

		wireClonedBlockTerm(fn, ob, curBlk, oldToNew, valMap, findOldPredIdx, func(tgtOld ssa.BlockID, pi int) {
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: pi})
		}, emittedPhis, oldPhis)
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue {
			return ssa.NoValue
		}
		if nv, ok := valMap[id]; ok {
			return nv.ID()
		}
		if plan.skipVals[id] {
			return ssa.NoValue
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: unboxed defer callee missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}

func recordUnboxedDeferDerivedFacts(
	pkg *goir.Package,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	calleeSym string,
	origSig goir.Type,
	nCaps int,
) {
	oldFF := lookupFuncFacts(pkg, facts, specFacts, calleeSym)
	oldEsc := oldFF.Escape()
	derived := goir.DerivedFuncFacts{
		MaySuspend:   oldFF.MaySuspend(),
		MaySafepoint: oldFF.MaySafepoint(),
		IsPureLeaf:   oldFF.IsPureLeaf(),
	}
	if oldEsc.Known() {
		var le goir.LocalEscape
		nRes := origSig.NumResults()
		var retSlots []uint64
		if nRes > 0 {
			retSlots = make([]uint64, nRes)
		}
		for ci := range min(nCaps, 64) {
			if !oldEsc.EnvFieldEscapes(ci) {
				le.NoEscapeParamMask |= 1 << uint(ci)
			} else if nRes > 0 {
				le.RetAliasParamMask |= 1 << uint(ci)
			}
		}
		origParams := origSig.NumParams()
		for pi := range origParams {
			dst := nCaps + pi
			if dst >= 64 {
				break
			}
			bit := uint64(1) << uint(dst)
			if !oldEsc.ParamEscapes(pi) {
				le.NoEscapeParamMask |= bit
			}
			if oldEsc.ParamReadOnly(pi) {
				le.ReadOnlyParamMask |= bit
			}
			if oldEsc.ParamAliasesReturn(pi) {
				le.RetAliasParamMask |= bit
				if oldEsc.HasExactReturnSlots(pi) {
					for rs := range nRes {
						if oldEsc.ParamAliasesReturnSlot(pi, rs) {
							retSlots[rs] |= bit
						}
					}
				}
			}
		}
		end := len(retSlots)
		for end > 0 && retSlots[end-1] == 0 {
			end--
		}
		if end > 0 {
			le.RetSlotParamMasks = retSlots[:end]
		}
		derived.HasEscape = true
		derived.Escape = le
	}
	pkg.SetDerivedFuncFacts(calleeSym, derived)
	if specFacts != nil {
		if _, exists := specFacts[calleeSym]; exists {
			specFacts[calleeSym] = ipa.FuncFactsFromDerived(derived)
		}
	}
}

func rebuildUnboxedDeferCaller(pkg *goir.Package, fn goir.Func, plans []deferUnboxSitePlan) {
	rpo := fn.DomTree().RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}
	origInMem := computeOrigBlockInMem(fn, rpo, reachable)

	dropVal := make(map[ssa.ValueID]bool, len(plans)*2)
	bypassMem := make(map[ssa.ValueID]ssa.ValueID, len(plans))
	pushPlan := make(map[ssa.ValueID]*deferUnboxSitePlan, len(plans))
	for i := range plans {
		p := &plans[i]
		dropVal[p.cloID] = true
		dropVal[p.cloValID] = true
		bypassMem[p.cloMemID] = fn.Value(p.cloID).MemoryArg()
		pushPlan[p.pushID] = p
	}

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	oldToNew := make([]goir.Block, nBlocks)
	for _, bid := range rpo {
		oldToNew[bid] = fb.NewBlock()
	}
	valMap := make(map[ssa.ValueID]goir.Value, fn.NumValues())
	type wiredEdge struct {
		oldPredIdx int
	}
	wiredPreds := make([][]wiredEdge, nBlocks)
	emittedPhis := make([][]goir.Value, nBlocks)
	oldPhis := make([][]goir.Value, nBlocks)

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := fn.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		curBlk := oldToNew[oldBid]

		var origLiveMem, curLiveMem ssa.ValueID
		if oldBid != 0 && origInMem[oldBid] != ssa.NoValue {
			origLiveMem = origInMem[oldBid]
			if mv, ok := valMap[origLiveMem]; ok {
				curLiveMem = mv.ID()
			}
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)].ID()
			}
			newPhi := curBlk.AddPhi(v.TypeID(), phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[v.ID()] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], v)
			if v.IsMemory() {
				origLiveMem = v.ID()
				curLiveMem = newPhi.ID()
			}
		}

		resolveArg := func(arg ssa.ValueID) ssa.ValueID {
			return valMap[arg].ID()
		}
		resolveMem := func(oldMem ssa.ValueID) ssa.ValueID {
			if oldMem == origLiveMem && curLiveMem != ssa.NoValue {
				return curLiveMem
			}
			return valMap[oldMem].ID()
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			if dropVal[vid] {
				continue
			}
			if origMemIn, ok := bypassMem[vid]; ok {
				memIn := curLiveMem
				if origMemIn != ssa.NoValue {
					memIn = resolveMem(origMemIn)
				}
				valMap[vid] = fb.Value(memIn)
				origLiveMem = vid
				curLiveMem = memIn
				continue
			}
			if p, ok := pushPlan[vid]; ok {
				args := make([]ssa.ValueID, 0, len(p.capArgs)+v.NumArgs()-1)
				for _, cid := range p.capArgs {
					args = append(args, resolveArg(cid))
				}
				for ai := 1; ai < v.NumArgs(); ai++ {
					args = append(args, resolveArg(v.ArgID(ai)))
				}
				memIn := resolveMem(v.MemoryArg())
				nv := curBlk.AddOp(goir.OpDeferPush, v.TypeID(), memIn, v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				valMap[vid] = nv
				if v.IsMemory() {
					origLiveMem = vid
					curLiveMem = nv.ID()
				}
				continue
			}

			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveMem)
			valMap[vid] = nv
			if v.IsMemory() {
				origLiveMem = vid
				curLiveMem = nv.ID()
			}
		}

		wireClonedBlockTerm(fn, ob, curBlk, oldToNew, valMap, findOldPredIdx, func(tgtOld ssa.BlockID, pi int) {
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: pi})
		}, emittedPhis, oldPhis)
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue {
			return ssa.NoValue
		}
		if nv, ok := valMap[id]; ok {
			return nv.ID()
		}
		if dropVal[id] {
			return ssa.NoValue
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: unboxed defer caller missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}
