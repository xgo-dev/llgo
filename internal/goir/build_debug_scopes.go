package goir

import (
	"go/token"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type irScope struct {
	parent int32
	pos    token.Pos
}

type irSlotUpdate struct {
	slotID  int
	valID   int
	storeID int // Dead OpStore irVal ID (0 for OpPhi update)
	phiID   int // Live OpPhi irVal ID (0 for OpStore update)
	pos     token.Pos
	scope   int32
}

func (fl *funcLowerer) pushScope(pos token.Pos) int32 {
	prev := fl.curScope
	fl.scopes = append(fl.scopes, irScope{parent: prev, pos: pos})
	fl.curScope = int32(len(fl.scopes))
	return prev
}

func (fl *funcLowerer) popScope(prev int32) {
	fl.curScope = prev
}

func (fl *funcLowerer) recordMem2RegPhiUpdate(sid, phiID int) {
	s := fl.slots[sid]
	if s.name == "" || s.name == "_" {
		return
	}
	fl.slotUpdates = append(fl.slotUpdates, irSlotUpdate{
		slotID: sid,
		valID:  phiID,
		phiID:  phiID,
		pos:    token.NoPos, // Synthetic merge: line-0 avoids mapping joins/headers onto decl lines.
		scope:  s.scope,
	})
}

func (fl *funcLowerer) recordMem2RegStoreUpdate(sid, storeID, valID int, pos token.Pos, scope int32) {
	s := fl.slots[sid]
	if s.name == "" || s.name == "_" {
		return
	}
	if s.isParam && storeID == s.initStoreID {
		return
	}
	fl.slotUpdates = append(fl.slotUpdates, irSlotUpdate{
		slotID:  sid,
		valID:   valID,
		storeID: storeID,
		pos:     pos,
		scope:   scope,
	})
}

func (fl *funcLowerer) resolveMem2RegUpdates(resolve func(int) int) {
	if len(fl.slotUpdates) == 0 {
		return
	}
	dst := fl.slotUpdates[:0]
	for _, u := range fl.slotUpdates {
		if u.phiID != 0 {
			if fl.vals[u.phiID].dead {
				continue
			}
			u.valID = u.phiID
		} else {
			u.valID = resolve(u.valID)
			if u.valID == 0 || fl.vals[u.valID].dead {
				continue
			}
		}
		dst = append(dst, u)
	}
	fl.slotUpdates = dst
}

type resolvedStoreAnchor struct {
	anchorID   ssa.ValueID
	blockID    ssa.BlockID
	before     bool
	atBlockEnd bool
	inEntry    bool
	hasPrev    bool
}

func (fl *funcLowerer) isDebugAnchorVal(vid int, valMap []ssa.ValueID) bool {
	if vid <= 0 || vid >= len(fl.vals) {
		return false
	}
	v := fl.vals[vid]
	if v.dead || valMap[vid] == ssa.NoValue {
		return false
	}
	if v.op == OpInitMem || v.op == OpParam || v.op == OpPhi {
		return false
	}
	// OpSelectN of TypeMem projects only the GoIR memory token and lowers
	// to zero LIR instructions.
	if v.op == OpSelectN && fl.b.pkg.Type(v.typeID).IsMemory() {
		return false
	}
	return true
}

func (fl *funcLowerer) resolveStoreAnchors(valMap []ssa.ValueID) map[int]resolvedStoreAnchor {
	needStore := make(map[int]bool)
	for _, u := range fl.slotUpdates {
		if u.storeID != 0 {
			needStore[u.storeID] = true
		}
	}
	if len(needStore) == 0 {
		return nil
	}
	out := make(map[int]resolvedStoreAnchor, len(needStore))
	for bi, blk := range fl.blocks {
		n := len(blk.values)
		hasAny := false
		for _, vid := range blk.values {
			if needStore[vid] {
				hasAny = true
				break
			}
		}
		if !hasAny {
			continue
		}
		prevAnchor := make([]int, n)
		last := 0
		lastPhi := 0
		for i, vid := range blk.values {
			prevAnchor[i] = last
			if fl.isDebugAnchorVal(vid, valMap) {
				last = vid
			} else if !fl.vals[vid].dead && fl.vals[vid].op == OpPhi && !fl.b.pkg.Type(fl.vals[vid].typeID).IsMemory() && valMap[vid] != ssa.NoValue {
				lastPhi = vid
			}
		}
		nextAnchor := make([]int, n)
		next := 0
		for i := n - 1; i >= 0; i-- {
			nextAnchor[i] = next
			if fl.isDebugAnchorVal(blk.values[i], valMap) {
				next = blk.values[i]
			}
		}
		for i, vid := range blk.values {
			if !needStore[vid] {
				continue
			}
			if prevAnchor[i] != 0 {
				out[vid] = resolvedStoreAnchor{
					anchorID: valMap[prevAnchor[i]],
					before:   false,
					inEntry:  bi == 0,
					hasPrev:  true,
				}
			} else if nextAnchor[i] != 0 {
				out[vid] = resolvedStoreAnchor{
					anchorID: valMap[nextAnchor[i]],
					before:   true,
					inEntry:  bi == 0,
					hasPrev:  false,
				}
			} else if lastPhi != 0 {
				out[vid] = resolvedStoreAnchor{
					anchorID: valMap[lastPhi],
					before:   false,
					inEntry:  bi == 0,
					hasPrev:  false,
				}
			} else {
				out[vid] = resolvedStoreAnchor{
					anchorID:   ssa.NoValue,
					blockID:    ssa.BlockID(bi),
					atBlockEnd: true,
					inEntry:    bi == 0,
					hasPrev:    false,
				}
			}
		}
	}
	return out
}

func (fl *funcLowerer) buildSlotVarUpdates(
	sid int,
	initValID ssa.ValueID,
	isParam bool,
	bySlot map[int][]irSlotUpdate,
	anchors map[int]resolvedStoreAnchor,
	valMap []ssa.ValueID,
) []VarUpdate {
	raw := bySlot[sid]
	if len(raw) == 0 {
		return nil
	}
	type candUpdate struct {
		u      VarUpdate
		isPhi  bool
		inEnt0 bool
	}
	cands := make([]candUpdate, 0, len(raw))
	nPhi := 0
	nStore := 0
	for _, ev := range raw {
		if ev.valID <= 0 || ev.valID >= len(fl.vals) || fl.vals[ev.valID].dead {
			continue
		}
		mappedVal := valMap[ev.valID]
		if mappedVal == ssa.NoValue {
			continue
		}
		if ev.phiID != 0 {
			cands = append(cands, candUpdate{
				u: VarUpdate{
					ValueID:   mappedVal,
					AnchorID:  mappedVal,
					AnchorBlk: ssa.NoBlock,
					Before:    false,
					Loc:       fl.b.resolvePos(ev.pos),
					Scope:     ev.scope,
				},
				isPhi: true,
			})
			nPhi++
			continue
		}
		anc, ok := anchors[ev.storeID]
		if !ok || (!anc.atBlockEnd && anc.anchorID == ssa.NoValue) {
			continue
		}
		ancBlk := ssa.NoBlock
		if anc.atBlockEnd {
			ancBlk = anc.blockID
		}
		cands = append(cands, candUpdate{
			u: VarUpdate{
				ValueID:    mappedVal,
				AnchorID:   anc.anchorID,
				AnchorBlk:  ancBlk,
				Before:     anc.before,
				AtBlockEnd: anc.atBlockEnd,
				Loc:        fl.b.resolvePos(ev.pos),
				Scope:      ev.scope,
			},
			inEnt0: anc.inEntry && !anc.hasPrev,
		})
		nStore++
	}
	if len(cands) == 0 {
		return nil
	}
	if !isParam && nPhi == 0 && nStore == 1 && cands[0].u.ValueID == initValID {
		return nil
	}
	out := make([]VarUpdate, 0, len(cands))
	for i, c := range cands {
		if !isParam && i == 0 && !c.isPhi && c.inEnt0 && c.u.ValueID == initValID {
			continue
		}
		out = append(out, c.u)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (fl *funcLowerer) attachDebugVarsAndScopes(fb *FuncBuilder, valMap []ssa.ValueID) {
	var bySlot map[int][]irSlotUpdate
	var anchors map[int]resolvedStoreAnchor
	if len(fl.slotUpdates) > 0 {
		bySlot = make(map[int][]irSlotUpdate)
		for _, u := range fl.slotUpdates {
			bySlot[u.slotID] = append(bySlot[u.slotID], u)
		}
		anchors = fl.resolveStoreAnchors(valMap)
	}

	var dbgVars []VarDebug
	for _, pd := range fl.paramDecls {
		loc := fl.b.resolvePos(pd.pos)
		if pd.slotID >= 0 && pd.slotID < len(fl.slots) {
			s := fl.slots[pd.slotID]
			if !fl.vals[s.ptrVal].dead && valMap[s.ptrVal] != ssa.NoValue {
				dbgVars = append(dbgVars, VarDebug{
					Name:    pd.name,
					TypeID:  pd.tid,
					ArgIdx:  pd.argIdx,
					Loc:     loc,
					ValueID: valMap[s.ptrVal],
					IsAddr:  true,
				})
				continue
			}
		}
		if pd.paramVal > 0 && !fl.vals[pd.paramVal].dead && valMap[pd.paramVal] != ssa.NoValue {
			var updates []VarUpdate
			if pd.slotID >= 0 && pd.slotID < len(fl.slots) && bySlot != nil {
				updates = fl.buildSlotVarUpdates(pd.slotID, valMap[pd.paramVal], true, bySlot, anchors, valMap)
			}
			dbgVars = append(dbgVars, VarDebug{
				Name:    pd.name,
				TypeID:  pd.tid,
				ArgIdx:  pd.argIdx,
				Loc:     loc,
				ValueID: valMap[pd.paramVal],
				IsAddr:  false,
				Updates: updates,
			})
		}
	}
	for _, s := range fl.slots {
		if s.isParam || s.name == "" || s.name == "_" {
			continue
		}
		loc := fl.b.resolvePos(s.declPos)
		if !fl.vals[s.ptrVal].dead && valMap[s.ptrVal] != ssa.NoValue {
			dbgVars = append(dbgVars, VarDebug{
				Name:    s.name,
				TypeID:  s.elemType,
				ArgIdx:  0,
				Loc:     loc,
				Scope:   s.scope,
				ValueID: valMap[s.ptrVal],
				IsAddr:  true,
			})
			continue
		}
		initValID := ssa.NoValue
		if s.promotedVal > 0 && s.promotedVal < len(fl.vals) && !fl.vals[s.promotedVal].dead && valMap[s.promotedVal] != ssa.NoValue {
			initValID = valMap[s.promotedVal]
		} else if bySlot != nil {
			for _, ev := range bySlot[s.id] {
				if ev.valID > 0 && ev.valID < len(fl.vals) && !fl.vals[ev.valID].dead && valMap[ev.valID] != ssa.NoValue {
					initValID = valMap[ev.valID]
					break
				}
			}
		}
		if initValID == ssa.NoValue {
			continue
		}
		var updates []VarUpdate
		if bySlot != nil {
			updates = fl.buildSlotVarUpdates(s.id, initValID, false, bySlot, anchors, valMap)
		}
		dbgVars = append(dbgVars, VarDebug{
			Name:    s.name,
			TypeID:  s.elemType,
			ArgIdx:  0,
			Loc:     loc,
			Scope:   s.scope,
			ValueID: initValID,
			IsAddr:  false,
			Updates: updates,
		})
	}

	// Compact lexical scopes to only blocks owning at least one emitted VarDebug
	// (plus their ancestor chains up to scope 0). Scopes without variables
	// collapse cleanly to their nearest kept ancestor so functions with no
	// nested-block locals carry zero LexicalScope overhead.
	if len(fl.scopes) > 0 {
		keep := make([]bool, len(fl.scopes)+1)
		keep[0] = true
		for _, vd := range dbgVars {
			for sc := vd.Scope; sc > 0 && int(sc) <= len(fl.scopes) && !keep[sc]; sc = fl.scopes[sc-1].parent {
				keep[sc] = true
			}
		}
		scopeRemap := make([]int32, len(fl.scopes)+1)
		var keptScopes []LexicalScope
		for i := 1; i <= len(fl.scopes); i++ {
			parentMapped := scopeRemap[fl.scopes[i-1].parent]
			if keep[i] {
				keptScopes = append(keptScopes, LexicalScope{
					Parent: parentMapped,
					Loc:    fl.b.resolvePos(fl.scopes[i-1].pos),
				})
				scopeRemap[i] = int32(len(keptScopes))
			} else {
				scopeRemap[i] = parentMapped
			}
		}
		remapScope := func(sc int32) int32 {
			if sc <= 0 || int(sc) >= len(scopeRemap) {
				return 0
			}
			return scopeRemap[sc]
		}
		for i := 1; i < len(fb.rec.values); i++ {
			if sc := fb.rec.values[i].scope; sc != 0 {
				fb.rec.values[i].scope = remapScope(sc)
			}
		}
		for bi := range fb.rec.blocks {
			if sc := fb.rec.blocks[bi].termScope; sc != 0 {
				fb.rec.blocks[bi].termScope = remapScope(sc)
			}
		}
		for i := range dbgVars {
			dbgVars[i].Scope = remapScope(dbgVars[i].Scope)
			for j := range dbgVars[i].Updates {
				dbgVars[i].Updates[j].Scope = remapScope(dbgVars[i].Updates[j].Scope)
			}
		}
		if len(keptScopes) > 0 {
			fb.SetScopes(keptScopes)
		}
	}

	if len(dbgVars) > 0 {
		fb.SetVars(dbgVars)
	}
}
