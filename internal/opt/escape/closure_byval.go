package escape

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type byValCalleeInfo struct {
	fn        goir.Func
	envTID    goir.TypeID
	roFields  map[int]goir.TypeID // env field index -> promoted value TypeID (unwrapped from *T)
	ptrLoads  map[int]map[ssa.ValueID]ssa.ValueID
	fieldAddr map[int]map[ssa.ValueID]bool
}

type byValCloUse struct {
	cloID  ssa.ValueID
	sym    string
	argIdx int
}

type byValCellPlan struct {
	allocID  ssa.ValueID
	allocBlk ssa.BlockID
	ptrID    ssa.ValueID
	memID    ssa.ValueID
	elemTID  goir.TypeID
	storeID  ssa.ValueID // ssa.NoValue if zero-initialized
	storeVal ssa.ValueID // ssa.NoValue if zero-initialized
	loads    []ssa.ValueID
	cloUses  []byValCloUse
	zeroInit bool
}

// promoteReadOnlyClosureCaptures eliminates heap capture cells for closure free
// variables that are initialized once (or zero-initialized) before closure
// creation and never reassigned or address-observed in either the creator or
// the closure body. Instead of passing a *T heap cell into OpMakeClosure and
// dereferencing it via OpClosureEnv, the value T is stored directly in the
// closure environment struct.
func promoteReadOnlyClosureCaptures(pkg *goir.Package, facts *ipa.ProgramFacts) {
	if pkg.PkgPath() == "runtime" {
		return
	}
	nFuncs := pkg.NumFuncs()
	if nFuncs == 0 {
		return
	}

	// Count all symbol references across the package to identify private
	// closure bodies created by exactly one OpMakeClosure site.
	type cloCreator struct {
		funcIdx int
		cloID   ssa.ValueID
	}
	if pkg.NumSymbols() == 0 {
		return
	}
	symRefCount := make(map[string]int, nFuncs)
	creators := make(map[string]cloCreator, nFuncs/4)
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
				case goir.OpCall, goir.OpFuncAddr, goir.OpMakeClosure,
					goir.OpDeferPush, goir.OpGoSpawn, goir.OpGlobalAddr,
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
				symRefCount[sym]++
				if v.Op() == goir.OpMakeClosure {
					creators[sym] = cloCreator{funcIdx: fi, cloID: v.ID()}
				}
			}
		}
	}

	// Collect candidate closure symbols by creator function index, then analyze
	// each callee fresh during rewriting so nested closures (A -> B -> C) never
	// overwrite an already-rewritten function with a stale snapshot.
	calleeSymsByCreator := make(map[int][]string)
	for sym, cr := range creators {
		if symRefCount[sym] != 1 {
			continue
		}
		callee := pkg.Func(sym)
		if !callee.Valid() || !callee.IsDefined() {
			continue
		}
		if callee.Policy()&goir.PolicyLinkOnce != 0 {
			continue
		}
		calleeSymsByCreator[cr.funcIdx] = append(calleeSymsByCreator[cr.funcIdx], sym)
	}
	if len(calleeSymsByCreator) == 0 {
		return
	}

	for fi := range nFuncs {
		syms := calleeSymsByCreator[fi]
		if len(syms) == 0 {
			continue
		}
		slices.Sort(syms)
		caller := pkg.FuncAt(fi)
		if !caller.IsDefined() || !caller.HasFeature(goir.FeatHasAllocSite) {
			continue
		}
		// Never change the OpClosureEnv layout of a closure whose creator may
		// be cross-package inlined from its pre-escape canonical body.
		if isCrossPkgInlineCandidate(pkg, facts, caller.Sym()) {
			continue
		}
		callees := make(map[string]*byValCalleeInfo, len(syms))
		for _, sym := range syms {
			callee := pkg.Func(sym)
			if !callee.Valid() || !callee.IsDefined() {
				continue
			}
			info, ok := analyzeReadOnlyClosureEnv(pkg, callee)
			if !ok || len(info.roFields) == 0 {
				continue
			}
			callees[sym] = info
		}
		if len(callees) == 0 {
			continue
		}
		plans, promoFieldsBySym := planCallerByValCells(pkg, caller, callees)
		if len(plans) == 0 {
			continue
		}

		// Verify struct layout offsets match lowerMakeClosure for every
		// affected closure callee before rewriting any function.
		promoSyms := make([]string, 0, len(promoFieldsBySym))
		for sym := range promoFieldsBySym {
			promoSyms = append(promoSyms, sym)
		}
		slices.Sort(promoSyms)
		newEnvPtrBySym := make(map[string]goir.TypeID, len(promoSyms))
		layoutOK := true
		for _, sym := range promoSyms {
			info := callees[sym]
			newPtrTID, ok := buildPromotedEnvType(pkg, info.envTID, promoFieldsBySym[sym])
			if !ok {
				layoutOK = false
				break
			}
			newEnvPtrBySym[sym] = newPtrTID
		}
		if !layoutOK {
			continue
		}

		for _, sym := range promoSyms {
			info := callees[sym]
			rebuildCalleeByVal(pkg, info, promoFieldsBySym[sym], newEnvPtrBySym[sym])
		}
		rebuildCallerByVal(pkg, caller, plans)
	}
}

func isCrossPkgInlineCandidate(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) bool {
	if facts != nil {
		if _, ok := facts.InlineCandidate(sym); ok {
			return true
		}
	}
	if sum := pkg.Summary(); sum != nil {
		if fs, ok := sum.Func(sym); ok && fs.InlineCandidate {
			return true
		}
	}
	return false
}

// analyzeReadOnlyClosureEnv inspects all OpClosureEnv instructions in callee
// and returns the subset of *T environment fields that are strictly loaded
// without escaping, mutating, or observing the cell pointer identity.
func analyzeReadOnlyClosureEnv(pkg *goir.Package, callee goir.Func) (*byValCalleeInfo, bool) {
	rpo := callee.DomTree().RPO()
	if len(rpo) == 0 {
		return nil, false
	}
	nVals := callee.NumValues()
	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	var envIDs []ssa.ValueID
	var envTID goir.TypeID

	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := callee.Value(vid)
			if v.Op() == goir.OpClosureEnv {
				if envTID == 0 {
					envTID = v.TypeID()
				} else if v.TypeID() != envTID {
					return nil, false
				}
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
	envT := pkg.Type(envTID)
	if !envT.Valid() || envT.Kind() != goir.TypePointer || envT.Elem().Kind() != goir.TypeStruct {
		return nil, false
	}
	st := envT.Elem()
	nFields := st.NumFields()
	if nFields == 0 {
		return nil, false
	}

	// Every user of OpClosureEnv must be an OpFieldAddr so rewriting the env
	// struct type keeps all field projections type-consistent.
	fieldAddrs := make([]map[ssa.ValueID]bool, nFields)
	for _, eid := range envIDs {
		if usedInCtrl[eid] {
			return nil, false
		}
		for _, uid := range users[eid] {
			uv := callee.Value(uid)
			if uv.Op() != goir.OpFieldAddr || uv.NumArgs() != 1 || uv.ArgID(0) != eid || usedInCtrl[uid] {
				return nil, false
			}
			fi := int(uv.AuxInt())
			if fi < 0 || fi >= nFields {
				return nil, false
			}
			if fieldAddrs[fi] == nil {
				fieldAddrs[fi] = make(map[ssa.ValueID]bool)
			}
			fieldAddrs[fi][uid] = true
		}
	}

	// Recursive read-only check on dereferences of a loaded *T cell pointer.
	var isReadOnlyPtr func(pid ssa.ValueID, depth int) bool
	isReadOnlyPtr = func(pid ssa.ValueID, depth int) bool {
		if depth > 6 || usedInCtrl[pid] {
			return false
		}
		for _, uid := range users[pid] {
			uv := callee.Value(uid)
			switch uv.Op() {
			case goir.OpLoad:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid || uv.Type().IsTuple() {
					return false
				}
			case goir.OpNilCheck:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid {
					return false
				}
			case goir.OpFieldAddr:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid || !isReadOnlyPtr(uid, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}

	info := &byValCalleeInfo{
		fn:        callee,
		envTID:    envTID,
		roFields:  make(map[int]goir.TypeID),
		ptrLoads:  make(map[int]map[ssa.ValueID]ssa.ValueID),
		fieldAddr: make(map[int]map[ssa.ValueID]bool),
	}
	wordSize := pkg.WordSize()

	for fi := range nFields {
		ft := st.FieldType(fi)
		if !ft.Valid() || ft.Kind() != goir.TypePointer {
			continue
		}
		elemT := ft.Elem()
		if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > 64 || elemT.Align() > wordSize || isLargeAggregateType(elemT) {
			continue
		}
		ok := true
		loads := make(map[ssa.ValueID]ssa.ValueID)
		for faID := range fieldAddrs[fi] {
			for _, uid := range users[faID] {
				uv := callee.Value(uid)
				if uv.Op() != goir.OpLoad || uv.NumArgs() != 1 || uv.ArgID(0) != faID || uv.Type().IsTuple() {
					ok = false
					break
				}
				if !uv.Type().Identical(ft) || !isReadOnlyPtr(uid, 0) {
					ok = false
					break
				}
				loads[uid] = faID
			}
			if !ok {
				break
			}
		}
		if ok {
			info.roFields[fi] = elemT.ID()
			info.ptrLoads[fi] = loads
			info.fieldAddr[fi] = fieldAddrs[fi]
		}
	}
	return info, len(info.roFields) > 0
}

func planCallerByValCells(
	pkg *goir.Package,
	fn goir.Func,
	callees map[string]*byValCalleeInfo,
) ([]byValCellPlan, map[string]map[int]goir.TypeID) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil, nil
	}
	nVals := fn.NumValues()
	loops := fn.Loops()
	blockLoops := make([][]*ssa.Loop, fn.NumBlocks())
	for _, L := range loops {
		for _, bid := range L.Blocks {
			blockLoops[bid] = append(blockLoops[bid], L)
		}
	}

	excluded := make(map[ssa.ValueID]bool, fn.NumResultSlots()*2)
	for ri := range fn.NumResultSlots() {
		sid := fn.ResultSlot(ri)
		if sid == ssa.NoValue {
			continue
		}
		excluded[sid] = true
		if sv := fn.Value(sid); sv.Op() == goir.OpSelectN && sv.NumArgs() == 1 {
			excluded[sv.ArgID(0)] = true
		}
	}

	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	valPos := make([]int, nVals)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			valPos[vid] = vi
			v := fn.Value(vid)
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

	domPos := func(aBlk ssa.BlockID, aPos int, bBlk ssa.BlockID, bPos int) bool {
		if aBlk == bBlk {
			return aPos < bPos
		}
		return dt.Dominates(aBlk, bBlk)
	}

	wordSize := pkg.WordSize()
	var plans []byValCellPlan
	droppedLoads := make(map[ssa.ValueID]bool)
	promoBySym := make(map[string]map[int]goir.TypeID)

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if (v.Op() != goir.OpAlloc && v.Op() != goir.OpHeapAlloc) || !v.Type().IsTuple() || excluded[vid] || usedInCtrl[vid] {
				continue
			}
			elemT := allocElemType(pkg, v)
			if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > 64 || elemT.Align() > wordSize || isLargeAggregateType(elemT) {
				continue
			}
			ptrID, memID := ssa.NoValue, ssa.NoValue
			for j := vi + 1; j < b.NumValues(); j++ {
				sv := b.Value(j)
				if sv.Op() != goir.OpSelectN || sv.NumArgs() != 1 || sv.ArgID(0) != vid {
					break
				}
				if sv.IsMemory() {
					memID = sv.ID()
				} else if sv.AuxInt() == 0 {
					ptrID = sv.ID()
				}
			}
			if ptrID == ssa.NoValue || memID == ssa.NoValue || excluded[ptrID] || usedInCtrl[ptrID] {
				continue
			}

			var storeID, storeVal ssa.ValueID
			var storeBlk ssa.BlockID
			storePos := -1
			storeCount := 0
			var loads []ssa.ValueID
			var cloUses []byValCloUse
			valid := true

			for _, uid := range users[ptrID] {
				uv := fn.Value(uid)
				switch {
				case uv.Op() == goir.OpStore && isWholeStoreTo(uv, ptrID, elemT):
					storeCount++
					if storeCount > 1 {
						valid = false
						break
					}
					storeID = uid
					storeVal = uv.ArgID(1)
					storeBlk = uv.BlockID()
					storePos = valPos[uid]
				case isWholeLoadFrom(uv, ptrID, elemT) && !uv.Type().IsTuple():
					loads = append(loads, uid)
				case uv.Op() == goir.OpMakeClosure:
					info := callees[uv.SymName()]
					if info == nil {
						valid = false
						break
					}
					matchedAny := false
					for ai := range uv.NumArgs() {
						if uv.ArgID(ai) != ptrID {
							continue
						}
						matchedAny = true
						wantTID, ok := info.roFields[ai]
						if !ok || !pkg.Type(wantTID).Identical(elemT) {
							valid = false
							break
						}
						cloUses = append(cloUses, byValCloUse{cloID: uid, sym: uv.SymName(), argIdx: ai})
					}
					if !matchedAny {
						valid = false
					}
				default:
					valid = false
				}
				if !valid {
					break
				}
			}
			if !valid || len(cloUses) == 0 {
				continue
			}

			if storeCount == 1 {
				if storeVal == ssa.NoValue || storeVal == ptrID || droppedLoads[storeVal] {
					continue
				}
				// Ensure the single OpStore executes at most once per dynamic
				// instance of allocID and strictly dominates every closure
				// creation and load of the cell.
				if !dt.Dominates(bid, storeBlk) || !sameOrOuterLoops(blockLoops, bid, storeBlk) {
					continue
				}
				for _, cu := range cloUses {
					if !domPos(storeBlk, storePos, fn.ValueBlock(cu.cloID), valPos[cu.cloID]) {
						valid = false
						break
					}
				}
				if !valid {
					continue
				}
				for _, lid := range loads {
					if !domPos(storeBlk, storePos, fn.ValueBlock(lid), valPos[lid]) {
						valid = false
						break
					}
				}
				if !valid {
					continue
				}
			}

			plan := byValCellPlan{
				allocID:  vid,
				allocBlk: bid,
				ptrID:    ptrID,
				memID:    memID,
				elemTID:  elemT.ID(),
				storeID:  storeID,
				storeVal: storeVal,
				loads:    loads,
				cloUses:  cloUses,
				zeroInit: storeCount == 0,
			}
			plans = append(plans, plan)
			for _, lid := range loads {
				droppedLoads[lid] = true
			}
			for _, cu := range cloUses {
				if promoBySym[cu.sym] == nil {
					promoBySym[cu.sym] = make(map[int]goir.TypeID)
				}
				promoBySym[cu.sym][cu.argIdx] = elemT.ID()
			}
		}
	}

	// Ensure no promoted storeVal references a load dropped by a later plan.
	if len(plans) > 1 {
		filtered := plans[:0]
		promoBySym = make(map[string]map[int]goir.TypeID)
		for _, p := range plans {
			if !p.zeroInit && droppedLoads[p.storeVal] {
				continue
			}
			filtered = append(filtered, p)
			for _, cu := range p.cloUses {
				if promoBySym[cu.sym] == nil {
					promoBySym[cu.sym] = make(map[int]goir.TypeID)
				}
				promoBySym[cu.sym][cu.argIdx] = p.elemTID
			}
		}
		plans = filtered
	}
	return plans, promoBySym
}

func buildPromotedEnvType(pkg *goir.Package, oldEnvPtrTID goir.TypeID, promoFields map[int]goir.TypeID) (goir.TypeID, bool) {
	oldSt := pkg.Type(oldEnvPtrTID).Elem()
	nFields := oldSt.NumFields()
	fields := make([]goir.FieldDesc, nFields)
	ws := pkg.WordSize()
	off := ws
	wantOffs := make([]int64, nFields)
	for fi := range nFields {
		oldF := oldSt.Field(fi)
		ftTID := oldF.TypeID
		if newTID, ok := promoFields[fi]; ok {
			ftTID = newTID
		}
		ft := pkg.Type(ftTID)
		if !ft.Valid() || ft.Align() > ws {
			return 0, false
		}
		al := max(ft.Align(), 1)
		off = (off + al - 1) &^ (al - 1)
		wantOffs[fi] = off - ws
		off += ft.Size()
		fields[fi] = goir.FieldDesc{
			Name:    oldF.Name,
			PkgPath: oldF.PkgPath,
			TypeID:  ftTID,
		}
	}
	newStTID := pkg.AddStructType("", fields)
	newSt := pkg.Type(newStTID)
	for fi := range nFields {
		if newSt.Field(fi).Offset != wantOffs[fi] {
			return 0, false
		}
	}
	return pkg.AddPointerType(newStTID), true
}
