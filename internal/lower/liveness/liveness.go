// Package liveness computes safepoint pointer liveness, interior-pointer base
// deduplication, KeepAlive lifetime extension, shrink-wrapped shadow-stack slot
// coloring, and per-safepoint (Slot, Value) stack maps strictly on Layer-2 LIR
// (mirroring cmd/compile/internal/liveness with zero dependency on internal/goir).
package liveness

import (
	"fmt"
	"math/bits"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// RootInput carries Go-semantic GC root provenance from LIR lowering into
// liveness without coupling internal/liveness to internal/goir.
//
// Call-Boundary Root-Handoff ABI Contract:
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
//	  no Go shadow stack, so LIR lowering MUST include the traceable original
//	  Go pointer (or a derived value resolvable via BaseOf -> GCRoots) in
//	  KeepAlives[sp]. Passing an untracked raw uintptr alone does NOT allow
//	  Analyze to infer heap provenance; //go:uintptrescapes heap-spilling and CGo
//	  pointer pinning remain separate GoIR / LIR lowering contracts.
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
// that LIR lowering must keep stored in that slot across the safepoint.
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

func emptyPlan() *Plan {
	return &Plan{
		ValueSlot: make(map[ssa.ValueID]int32),
		Maps:      make(map[ssa.ValueID]StackMap),
	}
}

// Analyze computes a precise GC root plan for f honoring caps and in.
// When !caps.NeedsShadowRoots (e.g. bdwgc, nogc, arena) or when no safepoints
// or GC roots exist, Analyze returns a zero-slot empty Plan.
func Analyze(f *lir.Func, in RootInput, caps gc.GCModeCaps) (*Plan, error) {
	if f == nil {
		return nil, fmt.Errorf("liveness: nil lir.Func")
	}
	nBlocks := f.NumBlocks()
	if !caps.NeedsShadowRoots || nBlocks == 0 || len(in.Safepoints) == 0 {
		return emptyPlan(), nil
	}

	nValues := f.NumValues()
	var (
		flagsArr  [128]uint8
		idxArr    [128]int32
		spCntArr  [32]int32
		rootsArr  [64]ssa.ValueID
		valFlags  []uint8
		valRootIx []int32
		blkSPCnt  []int32
		rootIDs   []ssa.ValueID
	)
	if nValues <= len(flagsArr) {
		valFlags = flagsArr[:nValues]
		valRootIx = idxArr[:nValues]
	} else {
		valFlags = make([]uint8, nValues)
		valRootIx = make([]int32, nValues)
	}
	if nBlocks <= len(spCntArr) {
		blkSPCnt = spCntArr[:nBlocks]
	} else {
		blkSPCnt = make([]int32, nBlocks)
	}

	nSafepoints, err := validateAndIndexRoots(f, in, valFlags, valRootIx, blkSPCnt, rootsArr[:0], &rootIDs)
	if err != nil {
		return nil, err
	}
	if nSafepoints == 0 || len(rootIDs) == 0 {
		return emptyPlan(), nil
	}

	if len(rootIDs) <= 64 {
		return analyzeSmallRoots(f, in, rootIDs, valRootIx, valFlags, blkSPCnt, nSafepoints), nil
	}
	return analyzeMultiRoots(f, in, rootIDs, valRootIx, valFlags, blkSPCnt, nSafepoints), nil
}

func validateAndIndexRoots(
	f *lir.Func,
	in RootInput,
	valFlags []uint8,
	valRootIdx []int32,
	blkSPCnt []int32,
	rootsBuf []ssa.ValueID,
	outRootIDs *[]ssa.ValueID,
) (int, error) {
	nValues := f.NumValues()
	validVal := func(v ssa.ValueID) bool {
		return v != ssa.NoValue && uint64(v) < uint64(nValues)
	}

	for v, isRoot := range in.GCRoots {
		if isRoot && !validVal(v) {
			return 0, fmt.Errorf("liveness: GCRoots contains invalid ValueID %s", v)
		}
	}
	for derived, base := range in.BaseOf {
		if !validVal(derived) || !validVal(base) {
			return 0, fmt.Errorf("liveness: BaseOf[%s]=%s contains invalid ValueID", derived, base)
		}
	}
	nSafepoints := 0
	for sp, isSP := range in.Safepoints {
		if !isSP {
			continue
		}
		if !validVal(sp) {
			return 0, fmt.Errorf("liveness: Safepoints contains invalid ValueID %s", sp)
		}
		v := f.Value(sp)
		if v.Op == lir.OpPhi {
			return 0, fmt.Errorf("liveness: Safepoints anchor %s cannot be OpPhi", sp)
		}
		valFlags[sp] |= flagSafepoint
		blkSPCnt[v.BlockID]++
		nSafepoints++
	}
	for at, vals := range in.KeepAlives {
		if !validVal(at) {
			return 0, fmt.Errorf("liveness: KeepAlives anchor %s is invalid", at)
		}
		if f.Value(at).Op == lir.OpPhi {
			return 0, fmt.Errorf("liveness: KeepAlives anchor %s cannot be OpPhi; anchor on a non-Phi instruction", at)
		}
		for _, v := range vals {
			if !validVal(v) {
				return 0, fmt.Errorf("liveness: KeepAlives[%s] contains invalid ValueID %s", at, v)
			}
		}
		if len(vals) > 0 {
			valFlags[at] |= flagKeepAlive
		}
	}

	for i := range valRootIdx {
		valRootIdx[i] = -1
	}

	rootIDs := rootsBuf
	if len(in.BaseOf) == 0 {
		if cap(rootIDs) < len(in.GCRoots) {
			rootIDs = make([]ssa.ValueID, 0, len(in.GCRoots))
		}
		for v, isRoot := range in.GCRoots {
			if isRoot {
				rootIDs = append(rootIDs, v)
			}
		}
		if len(rootIDs) == 0 {
			*outRootIDs = nil
			return nSafepoints, nil
		}
		slices.Sort(rootIDs)
		for i, id := range rootIDs {
			valRootIdx[id] = int32(i)
		}
		*outRootIDs = rootIDs
		return nSafepoints, nil
	}

	// Resolve BaseOf chains with cycle detection, deduplicating canonical base
	// roots directly in valRootIdx (-2 = seen base) without allocating extra maps.
	resolvedBase := make(map[ssa.ValueID]ssa.ValueID, len(in.BaseOf))
	limit := len(in.BaseOf) + 1
	resolveBase := func(v ssa.ValueID) (ssa.ValueID, error) {
		if b, ok := resolvedBase[v]; ok {
			return b, nil
		}
		cur := v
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

	for v, isRoot := range in.GCRoots {
		if !isRoot {
			continue
		}
		base, err := resolveBase(v)
		if err != nil {
			return 0, err
		}
		if valRootIdx[base] == -1 {
			valRootIdx[base] = -2
			rootIDs = append(rootIDs, base)
		}
	}
	for derived := range in.BaseOf {
		base, err := resolveBase(derived)
		if err != nil {
			return 0, err
		}
		if (in.GCRoots[base] || in.GCRoots[derived]) && valRootIdx[base] == -1 {
			valRootIdx[base] = -2
			rootIDs = append(rootIDs, base)
		}
	}
	if len(rootIDs) == 0 {
		*outRootIDs = nil
		return nSafepoints, nil
	}
	slices.Sort(rootIDs)
	for i, id := range rootIDs {
		valRootIdx[id] = int32(i)
	}
	for derived := range in.BaseOf {
		base := resolvedBase[derived]
		if r := valRootIdx[base]; r >= 0 {
			valRootIdx[derived] = r
		}
	}
	*outRootIDs = rootIDs
	return nSafepoints, nil
}

func analyzeSmallRoots(
	f *lir.Func,
	in RootInput,
	rootIDs []ssa.ValueID,
	valRootIdx []int32,
	valFlags []uint8,
	blkSPCnt []int32,
	nSafepoints int,
) *Plan {
	nBlocks := f.NumBlocks()
	var (
		stArr [32]blockBits64
		st    []blockBits64
	)
	singleBlock := nBlocks == 1 && f.Block(0).NumSuccs() == 0
	if !singleBlock {
		if nBlocks <= len(stArr) {
			st = stArr[:nBlocks]
		} else {
			st = make([]blockBits64, nBlocks)
		}
		solveLiveness64(f, in, rootIDs, valRootIdx, valFlags, st)
	}

	var (
		spIDArr   [32]ssa.ValueID
		spMaskArr [32]uint64
		spIDs     []ssa.ValueID
		spMasks   []uint64
	)
	if nSafepoints <= len(spIDArr) {
		spIDs = spIDArr[:0]
		spMasks = spMaskArr[:0]
	} else {
		spIDs = make([]ssa.ValueID, 0, nSafepoints)
		spMasks = make([]uint64, 0, nSafepoints)
	}

	var needsMask uint64
	totalBindings := 0
	for bi := range nBlocks {
		rem := blkSPCnt[bi]
		if rem == 0 {
			continue
		}
		b := f.Block(ssa.BlockID(bi))
		var cur uint64
		if !singleBlock {
			cur = st[bi].liveOut
		}
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				cur |= uint64(1) << uint(r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					cur &^= uint64(1) << uint(r)
				}
				continue
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				cur &^= uint64(1) << uint(r)
			}
			if valFlags[vid]&flagKeepAlive != 0 {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						cur |= uint64(1) << uint(r)
					}
				}
			}
			if valFlags[vid]&flagSafepoint != 0 {
				spIDs = append(spIDs, vid)
				spMasks = append(spMasks, cur)
				needsMask |= cur
				totalBindings += bits.OnesCount64(cur)
				rem--
				if rem == 0 {
					break
				}
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					cur |= uint64(1) << uint(r)
				}
			}
		}
	}

	// Exact greedy coloring on [0, len(rootIDs)) matching ssa.ColorCoLive bit-for-bit.
	var adj [64]uint64
	var rootSlot [64]int32
	for i := range len(rootIDs) {
		rootSlot[i] = -1
	}
	var numSlots int32
	if needsMask != 0 {
		for _, mask := range spMasks {
			if mask&(mask-1) == 0 {
				continue
			}
			for m := mask; m != 0; m &= m - 1 {
				adj[bits.TrailingZeros64(m)] |= mask
			}
		}
		for m := needsMask; m != 0; m &= m - 1 {
			i := bits.TrailingZeros64(m)
			var usedColors uint64
			for nb := adj[i] & ((uint64(1) << uint(i)) - 1); nb != 0; nb &= nb - 1 {
				usedColors |= uint64(1) << uint(rootSlot[bits.TrailingZeros64(nb)])
			}
			c := int32(bits.TrailingZeros64(^usedColors))
			rootSlot[i] = c
			if c+1 > numSlots {
				numSlots = c + 1
			}
		}
	}

	plan := &Plan{
		ShadowSlots: numSlots,
		ValueSlot:   make(map[ssa.ValueID]int32, bits.OnesCount64(needsMask)),
		Maps:        make(map[ssa.ValueID]StackMap, len(spIDs)),
	}
	for m := needsMask; m != 0; m &= m - 1 {
		r := bits.TrailingZeros64(m)
		plan.ValueSlot[rootIDs[r]] = rootSlot[r]
	}

	slotWords32 := int((numSlots + 31) / 32)
	var livePtrsArena []uint32
	if slotWords32 > 0 && len(spIDs) > 0 {
		livePtrsArena = make([]uint32, len(spIDs)*slotWords32)
	}
	var bindingsArena []SlotBinding
	if totalBindings > 0 {
		bindingsArena = make([]SlotBinding, totalBindings)
	}
	bindOff := 0
	for idx, sp := range spIDs {
		mask := spMasks[idx]
		var bv bitvec.BitVec
		if slotWords32 > 0 {
			wOff := idx * slotWords32
			bv = bitvec.BitVec{N: numSlots, B: livePtrsArena[wOff : wOff+slotWords32 : wOff+slotWords32]}
		}
		cnt := bits.OnesCount64(mask)
		var bindings []SlotBinding
		if cnt > 0 {
			bindings = bindingsArena[bindOff : bindOff : bindOff+cnt]
			bindOff += cnt
			prevSlot := int32(-1)
			sorted := true
			for m := mask; m != 0; m &= m - 1 {
				r := bits.TrailingZeros64(m)
				s := rootSlot[r]
				bv.B[uint32(s)>>5] |= 1 << (uint32(s) & 31)
				if s < prevSlot {
					sorted = false
				}
				prevSlot = s
				bindings = append(bindings, SlotBinding{Slot: s, Value: rootIDs[r]})
			}
			if !sorted {
				slices.SortFunc(bindings, func(a, b SlotBinding) int {
					return int(a.Slot - b.Slot)
				})
			}
		}
		plan.Maps[sp] = StackMap{LivePtrs: bv, Bindings: bindings}
	}
	return plan
}

func analyzeMultiRoots(
	f *lir.Func,
	in RootInput,
	rootIDs []ssa.ValueID,
	valRootIdx []int32,
	valFlags []uint8,
	blkSPCnt []int32,
	nSafepoints int,
) *Plan {
	nBlocks := f.NumBlocks()
	numRoots := len(rootIDs)
	words64 := (numRoots + 63) / 64

	singleBlock := nBlocks == 1 && f.Block(0).NumSuccs() == 0
	var ml multiWordLiveness
	if !singleBlock {
		ml = solveLivenessMulti(f, in, rootIDs, valRootIdx, valFlags)
	}

	curBuf := make([]uint64, words64)
	spIDs := make([]ssa.ValueID, 0, nSafepoints)
	spStart := make([]int32, 0, nSafepoints+1)
	spStart = append(spStart, 0)
	spRoots := make([]int32, 0, nSafepoints*4)
	needsSlot := make([]bool, numRoots)

	for bi := range nBlocks {
		rem := blkSPCnt[bi]
		if rem == 0 {
			continue
		}
		b := f.Block(ssa.BlockID(bi))
		hasBits := false
		if !singleBlock {
			hasBits = ml.computeLiveOut(f, bi, curBuf)
		}
		if !hasBits {
			clear(curBuf)
		}
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				curBuf[uint32(r)>>6] |= uint64(1) << (uint32(r) & 63)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					curBuf[uint32(r)>>6] &^= uint64(1) << (uint32(r) & 63)
				}
				continue
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				curBuf[uint32(r)>>6] &^= uint64(1) << (uint32(r) & 63)
			}
			if valFlags[vid]&flagKeepAlive != 0 {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						curBuf[uint32(r)>>6] |= uint64(1) << (uint32(r) & 63)
					}
				}
			}
			if valFlags[vid]&flagSafepoint != 0 {
				spIDs = append(spIDs, vid)
				for w, word := range curBuf {
					base := int32(w << 6)
					for word != 0 {
						r := base + int32(bits.TrailingZeros64(word))
						spRoots = append(spRoots, r)
						needsSlot[r] = true
						word &= word - 1
					}
				}
				spStart = append(spStart, int32(len(spRoots)))
				rem--
				if rem == 0 {
					break
				}
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					curBuf[uint32(r)>>6] |= uint64(1) << (uint32(r) & 63)
				}
			}
		}
	}

	rootSlot, numSlots, numActive := colorMultiRoots(numRoots, needsSlot, spStart, spRoots)

	plan := &Plan{
		ShadowSlots: numSlots,
		ValueSlot:   make(map[ssa.ValueID]int32, numActive),
		Maps:        make(map[ssa.ValueID]StackMap, len(spIDs)),
	}
	for r, id := range rootIDs {
		if s := rootSlot[r]; s >= 0 {
			plan.ValueSlot[id] = s
		}
	}

	slotWords32 := int((numSlots + 31) / 32)
	var livePtrsArena []uint32
	if slotWords32 > 0 && len(spIDs) > 0 {
		livePtrsArena = make([]uint32, len(spIDs)*slotWords32)
	}
	var bindingsArena []SlotBinding
	if len(spRoots) > 0 {
		bindingsArena = make([]SlotBinding, len(spRoots))
	}
	bindOff := 0
	for idx, sp := range spIDs {
		var bv bitvec.BitVec
		if slotWords32 > 0 {
			wOff := idx * slotWords32
			bv = bitvec.BitVec{N: numSlots, B: livePtrsArena[wOff : wOff+slotWords32 : wOff+slotWords32]}
		}
		roots := spRoots[spStart[idx]:spStart[idx+1]]
		var bindings []SlotBinding
		if len(roots) > 0 {
			bindings = bindingsArena[bindOff : bindOff : bindOff+len(roots)]
			bindOff += len(roots)
			prevSlot := int32(-1)
			sorted := true
			for _, r := range roots {
				s := rootSlot[r]
				bv.B[uint32(s)>>5] |= 1 << (uint32(s) & 31)
				if s < prevSlot {
					sorted = false
				}
				prevSlot = s
				bindings = append(bindings, SlotBinding{Slot: s, Value: rootIDs[r]})
			}
			if !sorted {
				slices.SortFunc(bindings, func(a, b SlotBinding) int {
					return int(a.Slot - b.Slot)
				})
			}
		}
		plan.Maps[sp] = StackMap{LivePtrs: bv, Bindings: bindings}
	}
	return plan
}
