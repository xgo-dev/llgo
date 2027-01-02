package goir

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// ExitBlock returns the destination block where oldBid's terminator was wired
// (tracking block splits inserted mid-block by passes such as inlining or
// bimorphic devirtualization).
func (r *CFGRewriter) ExitBlock(oldBid ssa.BlockID) ssa.BlockID {
	if int(oldBid) < 0 || int(oldBid) >= len(r.oldToExit) {
		return ssa.NoBlock
	}
	return r.oldToExit[oldBid]
}

// RemapValueStrict translates an original ValueID for result-slot and VarDebug
// remapping. Returning ssa.NoValue is permitted only for NoValue, unreachable
// blocks, or values accepted by allowMissing; missing live values panic.
func (r *CFGRewriter) RemapValueStrict(id ssa.ValueID, allowMissing func(ssa.ValueID) bool, panicPrefix string) ssa.ValueID {
	if id == ssa.NoValue {
		return ssa.NoValue
	}
	if mapped := r.Lookup(id); mapped != ssa.NoValue {
		return mapped
	}
	if allowMissing != nil && allowMissing(id) {
		return ssa.NoValue
	}
	if ov := r.srcFn.Value(id); ov.Valid() && !r.Reachable(ov.BlockID()) {
		return ssa.NoValue
	}
	panic(fmt.Sprintf("%s: missing value remap for live value v%d in %s", panicPrefix, id, r.srcFn.Sym()))
}

func (r *CFGRewriter) isSurvivingAnchorVal(id ssa.ValueID) bool {
	if id == ssa.NoValue {
		return false
	}
	v := r.fb.Value(id)
	if !v.Valid() {
		return false
	}
	op := v.Op()
	if op == OpInitMem || op == OpParam || op == OpPhi {
		return false
	}
	if op == OpSelectN && v.IsMemory() {
		return false
	}
	return true
}

func (r *CFGRewriter) lookupTupleAnchor(oldID ssa.ValueID, before bool) ssa.ValueID {
	if r.tupleMap == nil {
		return ssa.NoValue
	}
	elems, ok := r.tupleMap[oldID]
	if !ok || len(elems) == 0 {
		return ssa.NoValue
	}
	if before {
		for _, eid := range elems {
			if eid == ssa.NoValue {
				continue
			}
			ev := r.fb.Value(eid)
			if ev.Valid() && ev.Op() == OpSelectN && ev.NumArgs() == 1 {
				if parent := ev.ArgID(0); r.isSurvivingAnchorVal(parent) {
					return parent
				}
			}
		}
	}
	var fallback ssa.ValueID
	for _, eid := range elems {
		if eid == ssa.NoValue {
			continue
		}
		ev := r.fb.Value(eid)
		if !ev.Valid() {
			continue
		}
		if !ev.IsMemory() {
			return eid
		}
		if fallback == ssa.NoValue {
			fallback = eid
		}
	}
	return fallback
}

func (r *CFGRewriter) remapMappedAnchor(oldID ssa.ValueID, before bool) ssa.ValueID {
	if mapped := r.Lookup(oldID); mapped != ssa.NoValue {
		return mapped
	}
	return r.lookupTupleAnchor(oldID, before)
}

func (r *CFGRewriter) remapVarUpdate(u VarUpdate) (VarUpdate, bool) {
	mv := ssa.NoValue
	if u.ValueID != ssa.NoValue {
		mv = r.Lookup(u.ValueID)
	}
	if mv == ssa.NoValue {
		return VarUpdate{}, false
	}
	u.ValueID = mv

	if u.AtBlockEnd {
		if !r.Reachable(u.AnchorBlk) {
			return VarUpdate{}, false
		}
		exitBlk := r.ExitBlock(u.AnchorBlk)
		if exitBlk == ssa.NoBlock {
			return VarUpdate{}, false
		}
		u.AnchorID = ssa.NoValue
		u.AnchorBlk = exitBlk
		u.Before = false
		return u, true
	}

	if u.AnchorID == ssa.NoValue {
		return VarUpdate{}, false
	}
	if ma := r.remapMappedAnchor(u.AnchorID, u.Before); ma != ssa.NoValue {
		u.AnchorID = ma
		u.AnchorBlk = ssa.NoBlock
		return u, true
	}

	// If an optimization pass dropped the original anchor instruction (for
	// example dead nil-check/load elimination), relocate the update to the
	// nearest surviving neighbor in the same block or the block exit.
	ov := r.srcFn.Value(u.AnchorID)
	if !ov.Valid() || !r.Reachable(ov.BlockID()) {
		return VarUpdate{}, false
	}
	ob := r.srcFn.Block(ov.BlockID())
	pos := -1
	n := ob.NumValues()
	for i := range n {
		if ob.ValueID(i) == u.AnchorID {
			pos = i
			break
		}
	}
	if pos >= 0 {
		for i := pos - 1; i >= 0; i-- {
			if ma := r.remapMappedAnchor(ob.ValueID(i), false); r.isSurvivingAnchorVal(ma) {
				u.AnchorID = ma
				u.AnchorBlk = ssa.NoBlock
				u.Before = false
				return u, true
			}
		}
		for i := pos + 1; i < n; i++ {
			if ma := r.remapMappedAnchor(ob.ValueID(i), true); r.isSurvivingAnchorVal(ma) {
				u.AnchorID = ma
				u.AnchorBlk = ssa.NoBlock
				u.Before = true
				return u, true
			}
		}
	}
	exitBlk := r.ExitBlock(ov.BlockID())
	if exitBlk == ssa.NoBlock {
		return VarUpdate{}, false
	}
	u.AnchorID = ssa.NoValue
	u.AnchorBlk = exitBlk
	u.Before = false
	u.AtBlockEnd = true
	return u, true
}

// RemapMeta remaps ResultSlots and VarDebug entries from Src onto Builder.
// When panicPrefix is non-empty, missing live values panic via RemapValueStrict.
func (r *CFGRewriter) RemapMeta(allowMissing func(ssa.ValueID) bool, panicPrefix string) {
	var lookup func(ssa.ValueID) ssa.ValueID
	if panicPrefix != "" {
		lookup = func(id ssa.ValueID) ssa.ValueID {
			return r.RemapValueStrict(id, allowMissing, panicPrefix)
		}
	} else {
		lookup = r.Lookup
	}
	r.srcFn.RemapResultSlots(r.fb, lookup)
	r.srcFn.RemapVarsWith(r.fb, lookup, r.remapVarUpdate)
}

// Finish remaps ResultSlots and VarDebug entries and commits Builder into pkg.
func (r *CFGRewriter) Finish(pkg *Package, allowMissing func(ssa.ValueID) bool, panicPrefix string) {
	r.RemapMeta(allowMissing, panicPrefix)
	pkg.ReplaceFunc(r.fb)
}
