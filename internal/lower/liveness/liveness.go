// Package liveness computes safepoint pointer liveness, interior-pointer base
// deduplication, KeepAlive lifetime extension, shrink-wrapped shadow-stack slot
// coloring, and per-safepoint (Slot, Value) stack maps strictly on Layer-2 LIR
// (mirroring cmd/compile/internal/liveness with zero dependency on internal/goir).
package liveness

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// RootInput carries Go-semantic GC root provenance from Stage 6 lowering into
// liveness without coupling internal/liveness to internal/goir.
//
// Call-Boundary Root-Handoff ABI Contract (LLGo NewGen):
//
//	From the caller's last liveness guarantee to the callee's takeover, EVERY
//	GC-scannable point MUST have an enumerable root for every live Go heap object.
//
//	- Analyze samples live-across roots BEFORE processing the safepoint
//	  instruction's own operand uses, removes the value defined by the safepoint
//	  itself, and adds explicit KeepAlives[sp]. Therefore, a pointer passed ONLY
//	  as an argument to a safepoint call and dead afterward is NOT placed into
//	  the caller's shadow stack unless listed in KeepAlives[sp].
//	- Go -> Go calls: the caller may omit shadow slots for dead-after-call
//	  pointer arguments PROVIDED the callee (including entry stubs, method
//	  wrappers, and indirect-call thunks) roots every live pointer parameter
//	  before its first safepoint.
//	- External / C / runtime-C / //go:uintptrescapes calls: external callees have
//	  no Go shadow stack, so Stage 6 lowering MUST include the traceable original
//	  Go pointer (or a derived value resolvable via BaseOf -> GCRoots) in
//	  KeepAlives[sp]. Passing an untracked raw uintptr alone does NOT allow
//	  Analyze to infer heap provenance; //go:uintptrescapes heap-spilling and CGo
//	  pointer pinning remain separate Stage 4 / Stage 6 contracts.
type RootInput struct {
	// GCRoots marks LIR SSA values (typically PhysPtr) that hold traceable Go
	// heap pointers (distinguishing Go heap pointers from raw C/external PhysPtrs).
	GCRoots map[ssa.ValueID]bool

	// BaseOf maps a derived or interior pointer (e.g. OpFieldPtr, OpGEP, or
	// single-base OpPhi/OpSelect) to its traceable heap base root so aliases
	// collapse into a single shadow-stack slot.
	BaseOf map[ssa.ValueID]ssa.ValueID

	// Safepoints marks non-Phi LIR instructions (calls, invokes, alloc slow paths,
	// preemption polls) where GC may stop the world and scan the shadow stack.
	Safepoints map[ssa.ValueID]bool

	// KeepAlives maps a non-Phi LIR instruction point to traceable root SSA values
	// (or derived pointers resolving via BaseOf to a GCRoot) that MUST remain live
	// through that instruction (honoring runtime.KeepAlive, external C calls, and
	// //go:uintptrescapes). Anchoring on OpPhi is invalid and rejected by Analyze.
	KeepAlives map[ssa.ValueID][]ssa.ValueID
}

// SlotBinding maps one shadow-stack slot to the exact base GC root SSA value
// that Stage 6 lowering must keep stored in that slot across the safepoint.
type SlotBinding struct {
	Slot  int32
	Value ssa.ValueID
}

// StackMap records both the compact GC pointer bitmap AND the exact (Slot, Value)
// assignments active at one safepoint instruction.
type StackMap struct {
	LivePtrs bitvec.BitVec
	Bindings []SlotBinding // Sorted by Slot ascending
}

// Plan holds the shadow-stack slot count, base-root-to-slot coloring, and
// per-safepoint root maps for one LIR Func.
type Plan struct {
	ShadowSlots int32
	ValueSlot   map[ssa.ValueID]int32    // Base GC root ValueID -> assigned shadow slot [0, ShadowSlots)
	Maps        map[ssa.ValueID]StackMap // Safepoint ValueID -> exact live bitmap & (Slot, Value) bindings
}

// Analyze computes a precise GC root plan for f honoring caps and in.
// When !caps.NeedsShadowRoots (e.g. bdwgc, nogc, arena) or when no safepoints
// or GC roots exist, Analyze returns a zero-slot empty Plan.
func Analyze(f *lir.Func, in RootInput, caps gc.GCModeCaps) (*Plan, error) {
	if f == nil {
		return nil, fmt.Errorf("liveness: nil lir.Func")
	}
	empty := &Plan{
		ValueSlot: make(map[ssa.ValueID]int32),
		Maps:      make(map[ssa.ValueID]StackMap),
	}
	if !caps.NeedsShadowRoots || f.NumBlocks() == 0 || len(in.Safepoints) == 0 {
		return empty, nil
	}

	nValues := f.NumValues()
	validVal := func(v ssa.ValueID) bool {
		return v != ssa.NoValue && uint64(v) < uint64(nValues)
	}
	for v, isRoot := range in.GCRoots {
		if isRoot && !validVal(v) {
			return nil, fmt.Errorf("liveness: GCRoots contains invalid ValueID %s", v)
		}
	}
	for derived, base := range in.BaseOf {
		if !validVal(derived) || !validVal(base) {
			return nil, fmt.Errorf("liveness: BaseOf[%s]=%s contains invalid ValueID", derived, base)
		}
	}
	for sp, isSP := range in.Safepoints {
		if !isSP {
			continue
		}
		if !validVal(sp) {
			return nil, fmt.Errorf("liveness: Safepoints contains invalid ValueID %s", sp)
		}
		if f.Value(sp).Op == lir.OpPhi {
			return nil, fmt.Errorf("liveness: Safepoints anchor %s cannot be OpPhi", sp)
		}
	}
	for at, vals := range in.KeepAlives {
		if !validVal(at) {
			return nil, fmt.Errorf("liveness: KeepAlives anchor %s is invalid", at)
		}
		if f.Value(at).Op == lir.OpPhi {
			return nil, fmt.Errorf("liveness: KeepAlives anchor %s cannot be OpPhi; anchor on a non-Phi instruction", at)
		}
		for _, v := range vals {
			if !validVal(v) {
				return nil, fmt.Errorf("liveness: KeepAlives[%s] contains invalid ValueID %s", at, v)
			}
		}
	}

	// Resolve canonical base root for any value, rejecting BaseOf cycles.
	resolvedBase := make(map[ssa.ValueID]ssa.ValueID, len(in.BaseOf))
	resolveBase := func(v ssa.ValueID) (ssa.ValueID, error) {
		if b, ok := resolvedBase[v]; ok {
			return b, nil
		}
		cur := v
		limit := len(in.BaseOf) + 1
		for steps := 0; ; steps++ {
			next, hasBase := in.BaseOf[cur]
			if !hasBase || next == cur {
				resolvedBase[v] = cur
				return cur, nil
			}
			if steps >= limit {
				return ssa.NoValue, fmt.Errorf("liveness: cycle in BaseOf starting at %s", v)
			}
			cur = next
		}
	}

	// Collect unique canonical base GC roots in deterministic ascending ValueID order.
	baseRootSet := make(map[ssa.ValueID]bool)
	for v, isRoot := range in.GCRoots {
		if !isRoot {
			continue
		}
		base, err := resolveBase(v)
		if err != nil {
			return nil, err
		}
		baseRootSet[base] = true
	}
	for derived := range in.BaseOf {
		base, err := resolveBase(derived)
		if err != nil {
			return nil, err
		}
		if in.GCRoots[base] || in.GCRoots[derived] {
			baseRootSet[base] = true
		}
	}
	if len(baseRootSet) == 0 {
		return empty, nil
	}

	rootIDs := make([]ssa.ValueID, 0, len(baseRootSet))
	for id := range baseRootSet {
		rootIDs = append(rootIDs, id)
	}
	slices.Sort(rootIDs)
	rootIndex := make(map[ssa.ValueID]int32, len(rootIDs))
	for i, id := range rootIDs {
		rootIndex[id] = int32(i)
	}
	numRoots := int32(len(rootIDs))

	// Precompute flat ValueID -> canonical base root index table (-1 = untracked)
	// so neither the backward fixed-point loop nor the safepoint pass performs
	// map lookups or BaseOf chain traversals.
	valRootIdx := make([]int32, nValues)
	for i := range valRootIdx {
		valRootIdx[i] = -1
	}
	for r, id := range rootIDs {
		valRootIdx[id] = int32(r)
	}
	for derived := range in.BaseOf {
		base, err := resolveBase(derived)
		if err != nil {
			return nil, err
		}
		if r, ok := rootIndex[base]; ok {
			valRootIdx[derived] = r
		}
	}

	nBlocks := f.NumBlocks()
	hasKeepAlives := len(in.KeepAlives) > 0

	// Precompute per-predecessor Phi edge uses once outside the fixed-point loop
	// (O(total Phi operands) instead of O(P^2 * M) predecessor-list rescans),
	// plus per-block upward-exposed uses and base-root defs for O(B * words)
	// fixed-point iterations.
	phiOut := make([]bitvec.BitVec, nBlocks)
	blockUse := make([]bitvec.BitVec, nBlocks)
	blockDef := make([]bitvec.BitVec, nBlocks)
	setLazy := func(bv *bitvec.BitVec, r int32) {
		if len(bv.B) == 0 {
			*bv = bitvec.New(numRoots)
		}
		bv.Set(r)
	}
	unsetLazy := func(bv *bitvec.BitVec, r int32) {
		if len(bv.B) != 0 {
			bv.Unset(r)
		}
	}
	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		nPreds := b.NumPreds()
		for vi := range b.NumValues() {
			pv := f.Value(b.ValueID(vi))
			if pv.Op != lir.OpPhi {
				break
			}
			for k := range nPreds {
				if r := valRootIdx[pv.ArgID(k)]; r >= 0 {
					pred := b.Pred(k)
					setLazy(&phiOut[pred], r)
				}
			}
		}

		useBV := &blockUse[bi]
		defBV := &blockDef[bi]
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				setLazy(useBV, r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					unsetLazy(useBV, r)
					setLazy(defBV, r)
				}
				continue
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				unsetLazy(useBV, r)
				setLazy(defBV, r)
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					setLazy(useBV, r)
				}
			}
			if hasKeepAlives {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						setLazy(useBV, r)
					}
				}
			}
		}
	}

	// Exact backward SSA liveness over all blocks using precomputed bitvec transfer.
	liveIn := make([]bitvec.BitVec, nBlocks)
	liveOut := make([]bitvec.BitVec, nBlocks)
	for bi := range nBlocks {
		liveIn[bi] = bitvec.New(numRoots)
		liveOut[bi] = bitvec.New(numRoots)
	}
	bvEqual := func(a, b bitvec.BitVec) bool {
		return slices.Equal(a.B, b.B)
	}

	outTmp := bitvec.New(numRoots)
	curTmp := bitvec.New(numRoots)
	for changed := true; changed; {
		changed = false
		for bi := nBlocks - 1; bi >= 0; bi-- {
			b := f.Block(ssa.BlockID(bi))
			if len(phiOut[bi].B) > 0 {
				outTmp.Copy(phiOut[bi])
			} else {
				outTmp.Clear()
			}
			for si := range b.NumSuccs() {
				outTmp.Or(outTmp, liveIn[b.Succ(si)])
			}
			if len(blockDef[bi].B) > 0 {
				curTmp.AndNot(outTmp, blockDef[bi])
			} else {
				curTmp.Copy(outTmp)
			}
			if len(blockUse[bi].B) > 0 {
				curTmp.Or(curTmp, blockUse[bi])
			}

			if !bvEqual(outTmp, liveOut[bi]) {
				liveOut[bi].Copy(outTmp)
				changed = true
			}
			if !bvEqual(curTmp, liveIn[bi]) {
				liveIn[bi].Copy(curTmp)
				changed = true
			}
		}
	}

	// Collect exact live-across base roots at every safepoint.
	spLive := make(map[ssa.ValueID]bitvec.BitVec, len(in.Safepoints))
	spOrder := make([]ssa.ValueID, 0, len(in.Safepoints))
	needsSlot := make([]bool, numRoots)

	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		curTmp.Copy(liveOut[bi])
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				curTmp.Set(r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					curTmp.Unset(r)
				}
				continue
			}

			if in.Safepoints[vid] {
				atSP := bitvec.New(numRoots)
				atSP.Copy(curTmp)
				// Value defined by the safepoint itself is not live before the safepoint.
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					atSP.Unset(r)
				}
				// KeepAlives anchored directly at the safepoint (e.g. //go:uintptrescapes)
				// must stay rooted across the safepoint.
				if hasKeepAlives {
					for _, ka := range in.KeepAlives[vid] {
						if r := valRootIdx[ka]; r >= 0 {
							atSP.Set(r)
						}
					}
				}
				spLive[vid] = atSP
				spOrder = append(spOrder, vid)
				for r := atSP.Next(0); r >= 0; r = atSP.Next(r + 1) {
					needsSlot[r] = true
				}
			}

			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				curTmp.Unset(r)
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					curTmp.Set(r)
				}
			}
			if hasKeepAlives {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						curTmp.Set(r)
					}
				}
			}
		}
	}

	rootSlot, numSlots := assignSlots(needsSlot, spOrder, spLive)

	plan := &Plan{
		ShadowSlots: numSlots,
		ValueSlot:   make(map[ssa.ValueID]int32, numSlots),
		Maps:        make(map[ssa.ValueID]StackMap, len(spOrder)),
	}
	for r, id := range rootIDs {
		if s := rootSlot[r]; s >= 0 {
			plan.ValueSlot[id] = s
		}
	}
	for _, sp := range spOrder {
		live := spLive[sp]
		sm := StackMap{
			LivePtrs: bitvec.New(numSlots),
		}
		for r := live.Next(0); r >= 0; r = live.Next(r + 1) {
			s := rootSlot[r]
			sm.LivePtrs.Set(s)
			sm.Bindings = append(sm.Bindings, SlotBinding{Slot: s, Value: rootIDs[r]})
		}
		slices.SortFunc(sm.Bindings, func(a, b SlotBinding) int {
			return int(a.Slot - b.Slot)
		})
		plan.Maps[sp] = sm
	}
	return plan, nil
}

func assignSlots(needsSlot []bool, spOrder []ssa.ValueID, spLive map[ssa.ValueID]bitvec.BitVec) ([]int32, int32) {
	coLive := make([]bitvec.BitVec, len(spOrder))
	for i, sp := range spOrder {
		coLive[i] = spLive[sp]
	}
	rootSlot, numSlots, _ := ssa.ColorCoLive(len(needsSlot), needsSlot, coLive, 0)
	return rootSlot, numSlots
}
