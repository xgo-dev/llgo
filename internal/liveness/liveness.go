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

	trackUse := func(bv bitvec.BitVec, v ssa.ValueID) error {
		base, err := resolveBase(v)
		if err != nil {
			return err
		}
		if idx, ok := rootIndex[base]; ok {
			bv.Set(idx)
		}
		return nil
	}

	// Exact backward SSA liveness over all blocks using bitvec.BitVec.
	nBlocks := f.NumBlocks()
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
			outTmp.Clear()

			for si := range b.NumSuccs() {
				sID := b.Succ(si)
				sb := f.Block(sID)
				outTmp.Or(outTmp, liveIn[sID])
				// Phi operands are used along incoming predecessor edges.
				for vi := range sb.NumValues() {
					pid := sb.ValueID(vi)
					pv := f.Value(pid)
					if pv.Op != lir.OpPhi {
						break
					}
					for k := range sb.NumPreds() {
						if sb.Pred(k) == b.BlockID() {
							if err := trackUse(outTmp, pv.ArgID(k)); err != nil {
								return nil, err
							}
						}
					}
				}
			}

			curTmp.Copy(outTmp)
			for ci := range b.NumControls() {
				if err := trackUse(curTmp, b.Control(ci)); err != nil {
					return nil, err
				}
			}
			for pos := b.NumValues() - 1; pos >= 0; pos-- {
				vid := b.ValueID(pos)
				v := f.Value(vid)
				if v.Op == lir.OpPhi {
					if idx, ok := rootIndex[vid]; ok {
						curTmp.Unset(idx)
					}
					continue
				}
				if idx, ok := rootIndex[vid]; ok {
					curTmp.Unset(idx)
				}
				for ai := range v.NumArgs() {
					if err := trackUse(curTmp, v.ArgID(ai)); err != nil {
						return nil, err
					}
				}
				for _, ka := range in.KeepAlives[vid] {
					if err := trackUse(curTmp, ka); err != nil {
						return nil, err
					}
				}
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
	spLive := make(map[ssa.ValueID]bitvec.BitVec)
	spOrder := make([]ssa.ValueID, 0, len(in.Safepoints))
	needsSlot := make([]bool, numRoots)

	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		curTmp.Copy(liveOut[bi])
		for ci := range b.NumControls() {
			if err := trackUse(curTmp, b.Control(ci)); err != nil {
				return nil, err
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if idx, ok := rootIndex[vid]; ok {
					curTmp.Unset(idx)
				}
				continue
			}

			if in.Safepoints[vid] {
				atSP := bitvec.New(numRoots)
				atSP.Copy(curTmp)
				// Value defined by the safepoint itself is not live before the safepoint.
				if idx, ok := rootIndex[vid]; ok {
					atSP.Unset(idx)
				}
				// KeepAlives anchored directly at the safepoint (e.g. //go:uintptrescapes)
				// must stay rooted across the safepoint.
				for _, ka := range in.KeepAlives[vid] {
					if err := trackUse(atSP, ka); err != nil {
						return nil, err
					}
				}
				spLive[vid] = atSP
				spOrder = append(spOrder, vid)
				for r := atSP.Next(0); r >= 0; r = atSP.Next(r + 1) {
					needsSlot[r] = true
				}
			}

			if idx, ok := rootIndex[vid]; ok {
				curTmp.Unset(idx)
			}
			for ai := range v.NumArgs() {
				if err := trackUse(curTmp, v.ArgID(ai)); err != nil {
					return nil, err
				}
			}
			for _, ka := range in.KeepAlives[vid] {
				if err := trackUse(curTmp, ka); err != nil {
					return nil, err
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

// Bound the dense interference matrix to 2 MiB per function. Above this
// limit, assigning distinct slots costs O(R) space and preserves exact maps.
// Block liveness and the output maps have their own storage costs.
const maxColorRoots = 4096

func assignSlots(needsSlot []bool, spOrder []ssa.ValueID, spLive map[ssa.ValueID]bitvec.BitVec) ([]int32, int32) {
	numRoots := int32(len(needsSlot))
	rootSlot := make([]int32, numRoots)
	for i := range rootSlot {
		rootSlot[i] = -1
	}
	var numSlots int32
	if numRoots > maxColorRoots {
		for r, live := range needsSlot {
			if live {
				rootSlot[r] = numSlots
				numSlots++
			}
		}
		return rootSlot, numSlots
	}
	// Reuse slots for noninterfering roots.
	adj := make([]bitvec.BitVec, numRoots)
	for r := range numRoots {
		adj[r] = bitvec.New(numRoots)
	}
	for _, sp := range spOrder {
		live := spLive[sp]
		for r1 := live.Next(0); r1 >= 0; r1 = live.Next(r1 + 1) {
			for r2 := live.Next(r1 + 1); r2 >= 0; r2 = live.Next(r2 + 1) {
				adj[r1].Set(r2)
				adj[r2].Set(r1)
			}
		}
	}

	for r := int32(0); r < numRoots; r++ {
		if !needsSlot[r] {
			continue
		}
		used := make([]bool, numSlots+1)
		for nb := adj[r].Next(0); nb >= 0; nb = adj[r].Next(nb + 1) {
			if s := rootSlot[nb]; s >= 0 && s < int32(len(used)) {
				used[s] = true
			}
		}
		var slot int32
		for used[slot] {
			slot++
		}
		rootSlot[r] = slot
		if slot+1 > numSlots {
			numSlots = slot + 1
		}
	}

	return rootSlot, numSlots
}
