package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// closureEnvPlan maps OpClosureEnv field loads inside an intra-package closure
// callee directly onto caller capture ValueIDs when inlining a known-local
// OpCallIndirect.
type closureEnvPlan struct {
	skipVals map[ssa.ValueID]bool // OpClosureEnv and OpFieldAddr instructions to omit
	loadCap  map[ssa.ValueID]int  // OpLoad(OpFieldAddr[i](OpClosureEnv)) -> capture index i
}

// resolveIndirectClosureCall recognizes OpCallIndirect sites whose callee
// operand is a direct OpFuncAddr or OpSelectN[0](OpMakeClosure) in the same
// function, returning (sym, captureArgIDs, true).
func unwrapStaticFuncVal(caller goir.Func, id ssa.ValueID) goir.Value {
	for range 8 {
		v := caller.Value(id)
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeFunc && v.Arg(0).Type().Kind() == goir.TypeFunc &&
				v.Type().IsNativeFunc() == v.Arg(0).Type().IsNativeFunc() {
				id = v.ArgID(0)
				continue
			}
		case goir.OpPhi:
			if v.NumArgs() == 1 {
				id = v.ArgID(0)
				continue
			}
		}
		return v
	}
	return caller.Value(id)
}

func resolveIndirectClosureCall(caller goir.Func, callVal goir.Value) (string, []ssa.ValueID, bool) {
	if callVal.Op() != goir.OpCallIndirect || callVal.NumArgs() < 1 {
		return "", nil, false
	}
	fnVal := unwrapStaticFuncVal(caller, callVal.ArgID(0))
	if fnVal.Op() == goir.OpFuncAddr {
		if sym := fnVal.SymName(); sym != "" {
			return sym, nil, true
		}
		return "", nil, false
	}
	if fnVal.Op() == goir.OpSelectN && fnVal.NumArgs() == 1 && fnVal.AuxInt() == 0 {
		src := fnVal.Arg(0)
		if src.Op() == goir.OpMakeClosure {
			sym := src.SymName()
			if sym == "" {
				return "", nil, false
			}
			caps := make([]ssa.ValueID, src.NumArgs())
			for i := range src.NumArgs() {
				caps[i] = src.ArgID(i)
			}
			return sym, caps, true
		}
	}
	return "", nil, false
}

// analyzeCalleeClosureEnv verifies that every OpClosureEnv inside callee is
// strictly read via OpFieldAddr[i] -> OpLoad matching capTypes 1-to-1, and
// returns the substitution plan so spliceCallee eliminates the closure env.
func analyzeCalleeClosureEnv(callee goir.Func, capTypes []goir.Type) (*closureEnvPlan, bool) {
	rpo := callee.DomTree().RPO()
	nVals := callee.NumValues()
	var envIDs []ssa.ValueID
	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if callee.Value(vid).Op() == goir.OpClosureEnv {
				envIDs = append(envIDs, vid)
			}
		}
	}
	if len(envIDs) == 0 {
		return nil, true
	}
	if len(capTypes) == 0 {
		return nil, false
	}

	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := callee.Value(vid)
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

	plan := &closureEnvPlan{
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
				if ld.Op() != goir.OpLoad || ld.NumArgs() != 1 || ld.ArgID(0) != faID || ld.Type().IsTuple() {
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

// collectDeadInlinedClosures finds OpMakeClosure instructions whose ONLY uses
// of their SelectN[0] closure value (optionally wrapped in pure same-ABI func
// OpConvert casts such as named iter.Seq conversions) are OpCallIndirect sites
// being inlined in this pass, so inlineCallerCFG can elide the now-dead closure
// allocation and wrappers.
func collectDeadInlinedClosures(
	caller goir.Func,
	rpo []ssa.BlockID,
	lookupSite func(ssa.ValueID) (goir.Func, bool, bool, []ssa.ValueID, *closureEnvPlan, bool),
) (dropClo map[ssa.ValueID]bool, bypassCloMem map[ssa.ValueID]ssa.ValueID) {
	candClo := make(map[ssa.ValueID]ssa.ValueID)      // cloValID -> cloID
	wrapperToClo := make(map[ssa.ValueID]ssa.ValueID) // pure func OpConvert -> cloValID
	for _, bid := range rpo {
		b := caller.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := caller.Value(vid)
			if v.Op() != goir.OpCallIndirect || v.NumArgs() < 1 {
				continue
			}
			if _, _, _, _, _, ok := lookupSite(vid); !ok {
				continue
			}
			var convChain []ssa.ValueID
			cur := caller.Value(v.ArgID(0))
			for range 8 {
				if cur.Op() == goir.OpConvert && cur.NumArgs() == 1 && cur.IsPure() &&
					cur.Type().Kind() == goir.TypeFunc && cur.Arg(0).Type().Kind() == goir.TypeFunc &&
					cur.Type().IsNativeFunc() == cur.Arg(0).Type().IsNativeFunc() {
					convChain = append(convChain, cur.ID())
					cur = caller.Value(cur.ArgID(0))
					continue
				}
				break
			}
			if cur.Op() == goir.OpSelectN && cur.NumArgs() == 1 && cur.AuxInt() == 0 && cur.Arg(0).Op() == goir.OpMakeClosure {
				candClo[cur.ID()] = cur.ArgID(0)
				for _, cid := range convChain {
					wrapperToClo[cid] = cur.ID()
				}
			}
		}
	}
	if len(candClo) == 0 {
		return nil, nil
	}

	stillUsed := make(map[ssa.ValueID]bool, len(candClo))
	cloMemOf := make(map[ssa.ValueID]ssa.ValueID, len(candClo)) // cloID -> cloMemID
	cloOtherUse := make(map[ssa.ValueID]bool)
	ownerOf := func(id ssa.ValueID) (ssa.ValueID, bool) {
		if _, ok := candClo[id]; ok {
			return id, true
		}
		if owner, ok := wrapperToClo[id]; ok {
			return owner, true
		}
		return ssa.NoValue, false
	}
	for _, bid := range rpo {
		b := caller.Block(bid)
		for ci := range b.NumControls() {
			if owner, ok := ownerOf(b.Control(ci)); ok {
				stillUsed[owner] = true
			}
		}
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := caller.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 {
				src := v.ArgID(0)
				if v.IsMemory() {
					cloMemOf[src] = vid
				}
			}
			isInlinedCall := false
			if v.Op() == goir.OpCallIndirect {
				if _, _, _, _, _, ok := lookupSite(vid); ok {
					isInlinedCall = true
				}
			}
			wrapOwner, isWrapper := wrapperToClo[vid]
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if owner, ok := ownerOf(arg); ok {
					if (!isInlinedCall || ai != 0) && (!isWrapper || wrapOwner != owner) {
						stillUsed[owner] = true
					}
				}
				if v.Op() != goir.OpSelectN {
					cloOtherUse[arg] = true
				}
			}
		}
	}

	for cloValID, cloID := range candClo {
		if stillUsed[cloValID] || cloOtherUse[cloID] {
			continue
		}
		memID := cloMemOf[cloID]
		if memID == ssa.NoValue {
			continue
		}
		if dropClo == nil {
			dropClo = make(map[ssa.ValueID]bool, len(candClo)*2+len(wrapperToClo))
			bypassCloMem = make(map[ssa.ValueID]ssa.ValueID, len(candClo))
		}
		dropClo[cloID] = true
		dropClo[cloValID] = true
		bypassCloMem[memID] = caller.Value(cloID).MemoryArg()
		for convID, owner := range wrapperToClo {
			if owner == cloValID {
				dropClo[convID] = true
			}
		}
	}
	return dropClo, bypassCloMem
}
