package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// absVal identifies an abstract SSA value in the pre-emission Braun SSA plan
// for pkg.F$resume (0 = invalid). Values are concrete definitions placed in a
// node or abstract Phi nodes (for both tracked Go values and the unified memory
// token) subject to trivial-Phi collapse before any GoIR OpPhi is emitted.
type absVal uint32

type absPhi struct {
	id         absVal
	nid        int
	origVal    ssa.ValueID // ssa.NoValue for the unified memory token
	args       []absVal    // 1-to-1 with nodes[nid].preds
	replacedBy absVal      // non-zero when collapsed as trivial
}

type resumeSSAPlan struct {
	numVals          absVal
	curDef           []map[ssa.ValueID]absVal // per-node resolved absVal (seeded with local defs)
	memIn            []absVal                 // per-node incoming memory absVal
	memOut           []absVal                 // per-node locally produced outgoing memory absVal (0 if pure)
	memPhi           []*absPhi                // surviving non-trivial memory Phi per node (nil if none)
	phisByID         map[absVal]*absPhi
	activePhis       [][]*absPhi // surviving non-trivial data Phis per node, sorted by origVal
	globalIDs        map[ssa.ValueID]absVal
	globalOrig       map[absVal]ssa.ValueID
	valIdx           map[ssa.ValueID]int // origVal -> compact index in inFrame bitset
	resuspendInFrame [][]uint64          // per-node bitset of origVals guaranteed already in frame[valToSlot[v]]
	resuspendZero    [][]uint64          // per-node bitset of ptr slots guaranteed already nil in frame
	singleState      int32               // non-zero when len(Sites)==1 (every reachable rnSeg is already at this state)
	resuspendState   []int32             // per-node must-equal frame.State (>0), 0=unvisited, -1=unknown
	demandedAbs      []bool              // deref'd absVal -> true iff actually needed in $resume
}

func (p *resumeSSAPlan) alreadyAtState(nid int, stateID int32) bool {
	if p.singleState != 0 {
		return p.singleState == stateID
	}
	return nid >= 0 && nid < len(p.resuspendState) && p.resuspendState[nid] == stateID
}

func (p *resumeSSAPlan) alreadyInFrame(nid int, origVal ssa.ValueID) bool {
	if nid < 0 || nid >= len(p.resuspendInFrame) || len(p.resuspendInFrame[nid]) == 0 {
		return false
	}
	idx, ok := p.valIdx[origVal]
	if !ok {
		return false
	}
	return (p.resuspendInFrame[nid][idx>>6] & (1 << uint(idx&63))) != 0
}

func (p *resumeSSAPlan) alreadyZeroSlot(nid int, slotIdx int32) bool {
	if nid < 0 || nid >= len(p.resuspendZero) || slotIdx < 0 {
		return false
	}
	w := int(slotIdx >> 6)
	if w >= len(p.resuspendZero[nid]) {
		return false
	}
	return (p.resuspendZero[nid][w] & (1 << uint(slotIdx&63))) != 0
}

func (p *resumeSSAPlan) isValDemanded(nid int, origVal ssa.ValueID) bool {
	av, ok := p.curDef[nid][origVal]
	if !ok {
		return false
	}
	av = p.deref(av)
	return int(av) < len(p.demandedAbs) && p.demandedAbs[av]
}

func (p *funcPlan) isPreservedPtrSlot(slotIdx int) bool {
	if p == nil || p.layout == nil || slotIdx < 0 || slotIdx >= len(p.layout.Slots) {
		return false
	}
	if p.layout.isResultSlot(slotIdx) {
		return true
	}
	if p.deferStateVal != ssa.NoValue {
		if dsSlot, ok := p.valToSlot[p.deferStateVal]; ok && dsSlot == slotIdx {
			return true
		}
	}
	if p.dstackAnchorVal != ssa.NoValue {
		if dsSlot, ok := p.valToSlot[p.dstackAnchorVal]; ok && dsSlot == slotIdx {
			return true
		}
	}
	return false
}

// computeFrameResident runs a forward must-dataflow intersection over g to find,
// at the end of every reachable rnSeg node:
//   - resuspendState[nid]: exact frame.State (>0) guaranteed already stored in
//     frame.State on every path from b0 (-1 when multiple states can merge);
//   - resuspendInFrame[nid]: original SSA values guaranteed to already reside
//     unchanged in their assigned frame[valToSlot[v]] slot on every path from b0;
//   - resuspendZero[nid]: pointer frame slots guaranteed to already be nil on
//     every path from b0.
//
// Because pkg.F$resume never mutates frame.State, non-pointer payload slots,
// or tracked named-result slots before returning CoroSuspended, re-storing an
// identical state, re-spilling those frame-resident values, or re-zeroing
// already-nil dead slots is redundant. Non-result pointer spill slots are
// cleared right after reload in emitChildDone so dead heap references are not
// pinned across post-resume calls (such as runtime.GC()).
func computeFrameResident(fn goir.Func, plan *funcPlan, g *resumeGraph, p *resumeSSAPlan) {
	fl := plan.layout
	if len(fl.Sites) == 1 {
		p.singleState = fl.Sites[0].StateID
	}

	nVals := len(plan.valToSlot)
	nSlots := len(fl.Slots)
	if nVals == 0 && nSlots == 0 {
		return
	}

	nNodes := len(g.nodes)
	trackState := len(fl.Sites) > 1
	var outState []int32
	if trackState {
		outState = make([]int32, nNodes)
	}

	valIdx := make(map[ssa.ValueID]int, nVals)
	vals := make([]ssa.ValueID, 0, nVals)
	for v := range plan.valToSlot {
		vals = append(vals, v)
	}
	slices.Sort(vals)
	for i, v := range vals {
		valIdx[v] = i
	}
	p.valIdx = valIdx

	valWords := (nVals + 63) / 64
	slotWords := (nSlots + 63) / 64
	outFrame := make([][]uint64, nNodes)
	outZero := make([][]uint64, nNodes)
	hasData := make([]bool, nNodes)

	// Precompute pointer-slot mask for all frame slots containing pointers.
	allPtrSlots := make([]uint64, slotWords)
	for si := range nSlots {
		if fl.Slots[si].hasPtr {
			allPtrSlots[si>>6] |= 1 << uint(si&63)
		}
	}

	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind != rnChildDone {
			continue
		}
		fBits := make([]uint64, valWords)
		zBits := make([]uint64, slotWords)
		copy(zBits, allPtrSlots)
		for _, lv := range fl.Sites[n.siteIdx].LiveAcross {
			slot, ok := plan.valToSlot[lv]
			if ok && slot >= 0 && slot < nSlots && fl.Slots[slot].hasPtr && !plan.isPreservedPtrSlot(slot) {
				// Non-result pointer slots are cleared right after reload in
				// emitChildDone so dead heap values are never pinned in an
				// active resume frame across non-suspending calls (such as
				// runtime.GC()). Tracked named-result and defer-state slots
				// remain frame-resident across resume and recover.
				continue
			}
			if idx, ok := valIdx[lv]; ok {
				fBits[idx>>6] |= 1 << uint(idx&63)
			}
			if ok && slot >= 0 && slot < nSlots {
				zBits[slot>>6] &^= 1 << uint(slot&63)
			}
		}
		outFrame[nid] = fBits
		outZero[nid] = zBits
		if trackState {
			outState[nid] = fl.Sites[n.siteIdx].StateID
		}
		hasData[nid] = true
	}

	// Precompute per-rnSeg kill masks for any tracked SSA value redefined in that
	// segment (including entry OpPhis when segIdx == 0).
	segKills := make([][]uint64, nNodes)
	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind != rnSeg {
			continue
		}
		ob := fn.Block(n.origB)
		var kill []uint64
		markKill := func(vid ssa.ValueID) {
			if idx, ok := valIdx[vid]; ok {
				if kill == nil {
					kill = make([]uint64, valWords)
				}
				kill[idx>>6] |= 1 << uint(idx&63)
			}
		}
		if n.segIdx == 0 {
			for vi := range ob.NumValues() {
				v := ob.Value(vi)
				if v.Op() != goir.OpPhi {
					break
				}
				markKill(v.ID())
			}
		}
		for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
			v := ob.Value(pos)
			if v.Op() != goir.OpInitMem && v.Op() != goir.OpParam && v.Op() != goir.OpPhi {
				markKill(v.ID())
			}
		}
		segKills[nid] = kill
	}

	tmpF := make([]uint64, valWords)
	tmpZ := make([]uint64, slotWords)
	for changed := true; changed; {
		changed = false
		for _, nid := range g.rpoNodes {
			n := g.nodes[nid]
			if n.kind != rnSeg {
				continue
			}
			first := true
			var mergedState int32
			for _, pe := range n.preds {
				if !hasData[pe.to] {
					continue
				}
				if first {
					copy(tmpF, outFrame[pe.to])
					copy(tmpZ, outZero[pe.to])
					if trackState {
						mergedState = outState[pe.to]
					}
					first = false
				} else {
					pf := outFrame[pe.to]
					for w := range valWords {
						tmpF[w] &= pf[w]
					}
					pz := outZero[pe.to]
					for w := range slotWords {
						tmpZ[w] &= pz[w]
					}
					if trackState && mergedState != outState[pe.to] {
						mergedState = -1
					}
				}
			}
			if first {
				continue
			}
			if kill := segKills[nid]; kill != nil {
				for w := range valWords {
					tmpF[w] &^= kill[w]
				}
			}
			if !hasData[nid] {
				outFrame[nid] = slices.Clone(tmpF)
				outZero[nid] = slices.Clone(tmpZ)
				if trackState {
					outState[nid] = mergedState
				}
				hasData[nid] = true
				changed = true
				continue
			}
			if trackState && outState[nid] != mergedState {
				outState[nid] = mergedState
				changed = true
			}
			curF := outFrame[nid]
			curZ := outZero[nid]
			for w := range valWords {
				if curF[w] != tmpF[w] {
					curF[w] = tmpF[w]
					changed = true
				}
			}
			for w := range slotWords {
				if curZ[w] != tmpZ[w] {
					curZ[w] = tmpZ[w]
					changed = true
				}
			}
		}
	}
	p.resuspendInFrame = outFrame
	p.resuspendZero = outZero
	p.resuspendState = outState
}

func (p *resumeSSAPlan) deref(v absVal) absVal {
	if v == 0 {
		return 0
	}
	cur := v
	for phi := p.phisByID[cur]; phi != nil && phi.replacedBy != 0; phi = p.phisByID[cur] {
		cur = phi.replacedBy
	}
	for x := v; x != cur; {
		phi := p.phisByID[x]
		x, phi.replacedBy = phi.replacedBy, cur
	}
	return cur
}

func (p *resumeSSAPlan) setDef(nid int, origVal ssa.ValueID, v absVal) {
	if p.curDef[nid] == nil {
		p.curDef[nid] = make(map[ssa.ValueID]absVal)
	}
	p.curDef[nid][origVal] = v
}

// globalAbsVal maps an untracked constant/zero-sized original ValueID to a
// stable abstract ID so Phis merging a constant with a dynamic value preserve
// exact operand identity.
func (p *resumeSSAPlan) globalAbsVal(origID ssa.ValueID) absVal {
	if id, ok := p.globalIDs[origID]; ok {
		return id
	}
	p.numVals++
	id := p.numVals
	if p.globalIDs == nil {
		p.globalIDs = make(map[ssa.ValueID]absVal)
		p.globalOrig = make(map[absVal]ssa.ValueID)
	}
	p.globalIDs[origID] = id
	p.globalOrig[id] = origID
	return id
}

// planResumeSSA runs demand-driven Braun-style abstract SSA construction over
// the completed resumeGraph BEFORE GoIR emission:
//   - Only inserts abstract data & memory Phis at multi-pred rnSeg nodes when
//     actually demanded by reachable uses;
//   - Collapses all trivial Phis (Phi(x, x) -> x, Phi(x, phi) -> x, and
//     cascading nested/irreducible collapses) before any GoIR OpPhi is emitted;
//   - Eliminates dead original OpPhis automatically (never demanded).
func planResumeSSA(fn goir.Func, plan *funcPlan, g *resumeGraph) (*resumeSSAPlan, error) {
	return planResumeSSAImpl(fn, plan, g, false)
}

func planResumeSSAImpl(fn goir.Func, plan *funcPlan, g *resumeGraph, singleBody bool) (*resumeSSAPlan, error) {
	fl := plan.layout
	nodes := g.nodes
	nNodes := len(nodes)
	p := &resumeSSAPlan{
		curDef:     make([]map[ssa.ValueID]absVal, nNodes),
		memIn:      make([]absVal, nNodes),
		memOut:     make([]absVal, nNodes),
		memPhi:     make([]*absPhi, nNodes),
		phisByID:   make(map[absVal]*absPhi),
		activePhis: make([][]*absPhi, nNodes),
	}
	var allPhis []*absPhi

	useSaveBuf := singleBody && plan.useSaveBuf
	isTracked := func(vid ssa.ValueID) bool {
		if useSaveBuf && plan.isSaveBufVal(vid) {
			return false
		}
		return isSpillTrackedValue(fn, vid, plan.uncondRemat)
	}
	seedDef := func(nid int, origVal ssa.ValueID) {
		if isTracked(origVal) {
			p.numVals++
			p.setDef(nid, origVal, p.numVals)
		}
	}
	seedMem := func(nid int) {
		p.numVals++
		p.memOut[nid] = p.numVals
	}

	// 1. Seed concrete data & memory definitions in reachable nodes.
	for _, nid := range g.rpoNodes {
		n := nodes[nid]
		switch n.kind {
		case rnEntry:
			seedMem(nid)
			ob0 := fn.Block(0)
			for pos := range ob0.NumValues() {
				vid := ob0.ValueID(pos)
				if fn.Value(vid).Op() == goir.OpParam {
					seedDef(nid, vid)
				}
			}
		case rnDispatch:
			seedMem(nid)
		case rnChildDone:
			seedMem(nid)
			s := &plan.sites[n.siteIdx]
			if s.resultsUsed {
				for _, rp := range s.resultProjs {
					seedDef(nid, rp)
				}
			}
			for _, lv := range fl.Sites[n.siteIdx].LiveAcross {
				seedDef(nid, lv)
			}
			for _, rv := range s.rematValues {
				seedDef(nid, rv)
			}
		case rnSeg:
			ob := fn.Block(n.origB)
			modMem := n.endSiteIdx >= 0 || (useSaveBuf && nid == g.entrySegID)
			if useSaveBuf && n.segIdx == 0 {
				if len(plan.saveBufDead.entryKills(n.origB)) > 0 {
					modMem = true
				}
				for pos := range ob.NumValues() {
					vid := ob.ValueID(pos)
					if fn.Value(vid).Op() != goir.OpPhi {
						break
					}
					if !isSaveBufOrigPhi(fn, plan, vid) {
						continue
					}
					if plan.isSaveBufVal(vid) {
						modMem = true
					} else {
						seedDef(nid, vid)
					}
				}
			}
			for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if op := v.Op(); op != goir.OpInitMem && op != goir.OpParam && op != goir.OpPhi {
					if v.IsMemory() {
						modMem = true
					}
					if useSaveBuf {
						if plan.isSaveBufVal(vid) {
							modMem = true
						} else {
							for ai := range v.NumArgs() {
								if plan.isSaveBufVal(v.ArgID(ai)) {
									modMem = true
									break
								}
							}
						}
					}
					seedDef(nid, vid)
				}
			}
			if useSaveBuf && n.endSiteIdx < 0 {
				if len(plan.saveBufDead.beforeTermKills(n.origB)) > 0 || plan.saveBufDead.hasEdgeKillFrom(n.origB) {
					modMem = true
				}
				for ci := range ob.NumControls() {
					if plan.isSaveBufVal(ob.Control(ci)) {
						modMem = true
						break
					}
				}
				if !modMem {
					_ = visitSaveBufSuccPhiArgs(fn, plan, nodes, n, func(arg ssa.ValueID) error {
						if plan.isSaveBufVal(arg) {
							modMem = true
						}
						return nil
					})
				}
			}
			if modMem {
				seedMem(nid)
			}
		}
	}

	// 2. Demand-driven resolvers for data values and the unified memory token.
	var resolveMemIn func(nid int) absVal
	resolveMemOut := func(nid int) absVal {
		if p.memOut[nid] != 0 {
			return p.deref(p.memOut[nid])
		}
		return resolveMemIn(nid)
	}
	resolveMemIn = func(nid int) absVal {
		if p.memIn[nid] != 0 {
			return p.deref(p.memIn[nid])
		}
		n := nodes[nid]
		if len(n.preds) == 1 {
			v := resolveMemOut(n.preds[0].to)
			p.memIn[nid] = v
			return v
		}
		p.numVals++
		phi := &absPhi{id: p.numVals, nid: nid, origVal: ssa.NoValue, args: make([]absVal, len(n.preds))}
		p.phisByID[phi.id] = phi
		allPhis = append(allPhis, phi)
		p.memIn[nid] = phi.id
		for k, pe := range n.preds {
			phi.args[k] = resolveMemOut(pe.to)
		}
		return p.deref(phi.id)
	}

	var resolve func(origVal ssa.ValueID, nid int) (absVal, error)
	resolve = func(origVal ssa.ValueID, nid int) (absVal, error) {
		if !isTracked(origVal) {
			return 0, nil
		}
		if cur, ok := p.curDef[nid][origVal]; ok {
			return p.deref(cur), nil
		}
		n := nodes[nid]
		if len(n.preds) == 0 {
			return 0, fmt.Errorf("coro: %s$resume missing SSA binding for %s", fn.Sym(), origVal)
		}

		origV := fn.Value(origVal)
		isOrigPhi := n.kind == rnSeg && n.segIdx == 0 && origV.Op() == goir.OpPhi && origV.BlockID() == n.origB
		resolveEdge := func(pe resumeEdge) (absVal, error) {
			src := origVal
			if isOrigPhi {
				src = origV.ArgID(pe.origPredIdx)
				if !isTracked(src) {
					return p.globalAbsVal(src), nil
				}
			}
			return resolve(src, pe.to)
		}

		// Single-predecessor pass-through: inherit directly without creating a Phi.
		if len(n.preds) == 1 {
			v, err := resolveEdge(n.preds[0])
			if err != nil {
				return 0, err
			}
			p.setDef(nid, origVal, v)
			return v, nil
		}

		// Multi-predecessor join/header: record placeholder Phi before recursing
		// to break loop and irreducible cycles cleanly.
		p.numVals++
		phi := &absPhi{id: p.numVals, nid: nid, origVal: origVal, args: make([]absVal, len(n.preds))}
		p.phisByID[phi.id] = phi
		allPhis = append(allPhis, phi)
		p.setDef(nid, origVal, phi.id)

		for k, pe := range n.preds {
			v, err := resolveEdge(pe)
			if err != nil {
				return 0, err
			}
			phi.args[k] = v
		}
		return p.deref(phi.id), nil
	}

	// 2.5. Compute exact frame-resident values and already-nil pointer slots
	// across the post-suspend CFG so Step 3 avoids demanding or creating Phis
	// solely for redundant re-spills at re-suspend sites. Single-body functions
	// can also reach suspend sites on initial entry (frame == nil), so they
	// skip frame-resident spill elision.
	if !singleBody {
		computeFrameResident(fn, plan, g, p)
	}

	// 3. Demand every value actually used by reachable nodes in RPO order.
	var rootDemanded []absVal
	demandVal := func(origVal ssa.ValueID, nid int) error {
		av, err := resolve(origVal, nid)
		if err != nil {
			return err
		}
		if av != 0 {
			rootDemanded = append(rootDemanded, av)
		}
		return nil
	}
	demandArgs := func(v goir.Value, nid int) error {
		for ai := range v.NumArgs() {
			if err := demandVal(v.ArgID(ai), nid); err != nil {
				return err
			}
		}
		return nil
	}
	for _, nid := range g.rpoNodes {
		n := nodes[nid]
		if n.kind != rnSeg {
			continue
		}
		resolveMemIn(nid)
		ob := fn.Block(n.origB)
		for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
			v := fn.Value(ob.ValueID(pos))
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}
			if err := demandArgs(v, nid); err != nil {
				return nil, err
			}
		}
		if n.endSiteIdx >= 0 {
			for _, lv := range fl.Sites[n.endSiteIdx].LiveAcross {
				if !singleBody && ((plan.deferStateInline && lv == plan.deferStateVal) || p.alreadyInFrame(nid, lv)) {
					continue
				}
				if err := demandVal(lv, nid); err != nil {
					return nil, err
				}
			}
		} else {
			for ci := range ob.NumControls() {
				if err := demandVal(ob.Control(ci), nid); err != nil {
					return nil, err
				}
			}
			if useSaveBuf {
				if err := visitSaveBufSuccPhiArgs(fn, plan, nodes, n, func(arg ssa.ValueID) error {
					return demandVal(arg, nid)
				}); err != nil {
					return nil, err
				}
			}
		}
	}

	// 4. Fixed-point trivial-Phi elimination before emitting any GoIR OpPhi.
	for changed := true; changed; {
		changed = false
		for _, phi := range allPhis {
			if phi.replacedBy != 0 {
				continue
			}
			if phi.origVal == ssa.NoValue && useSaveBuf && nodes[phi.nid].segIdx == 0 && plan.saveBufDead.hasIncomingEdgeKillAt(nodes[phi.nid].origB) {
				continue
			}
			var same absVal
			trivial := true
			for _, arg := range phi.args {
				a := p.deref(arg)
				if a == phi.id || a == same {
					continue
				}
				if same != 0 {
					trivial = false
					break
				}
				same = a
			}
			if trivial && same != 0 {
				phi.replacedBy = same
				changed = true
			}
		}
	}

	// 5. Collect surviving non-trivial Phis per node in deterministic order.
	for _, phi := range allPhis {
		if phi.replacedBy != 0 {
			continue
		}
		for k := range phi.args {
			phi.args[k] = p.deref(phi.args[k])
		}
		if phi.origVal == ssa.NoValue {
			p.memPhi[phi.nid] = phi
		} else {
			p.activePhis[phi.nid] = append(p.activePhis[phi.nid], phi)
		}
	}
	for nid := range p.activePhis {
		if len(p.activePhis[nid]) > 1 {
			slices.SortFunc(p.activePhis[nid], func(a, b *absPhi) int {
				return int(a.origVal) - int(b.origVal)
			})
		}
	}

	// 6. Compute exact demanded abstract values (propagating backward through
	// surviving Phis and rnChildDone rematValues) so emitChildDone skips loading
	// frame slots that are never consumed before returning or re-suspending.
	demanded := make([]bool, p.numVals+1)
	var work []absVal
	markDemanded := func(av absVal) {
		av = p.deref(av)
		if av != 0 && !demanded[av] {
			demanded[av] = true
			work = append(work, av)
		}
	}
	for _, av := range rootDemanded {
		markDemanded(av)
	}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		if phi := p.phisByID[cur]; phi != nil && phi.replacedBy == 0 {
			for _, arg := range phi.args {
				markDemanded(arg)
			}
		}
	}
	for _, nid := range g.rpoNodes {
		n := nodes[nid]
		if n.kind != rnChildDone {
			continue
		}
		remats := plan.sites[n.siteIdx].rematValues
		for i := len(remats) - 1; i >= 0; i-- {
			rv := remats[i]
			need := useSaveBuf && plan.isSaveBufVal(rv)
			if !need {
				av, ok := p.curDef[nid][rv]
				need = ok && demanded[p.deref(av)]
			}
			if !need {
				continue
			}
			v := fn.Value(rv)
			for ai := range v.NumArgs() {
				if argAv, ok := p.curDef[nid][v.ArgID(ai)]; ok {
					demanded[p.deref(argAv)] = true
				}
			}
		}
	}
	p.demandedAbs = demanded
	return p, nil
}
