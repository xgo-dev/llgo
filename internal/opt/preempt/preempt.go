// Package preempt implements the cooperative loop-backedge preemption poll
// insertion optimization pass. When IPA proves loop preemption is active for
// the program (goroutine spawn via UsesGoSpawn, C callbacks, or open-world
// plugins on stackless non-Wasm/non-baremetal targets), Run inserts a single
// cold-branch atomic flag poll into every eligible loop header so tight
// non-allocating Go loops yield cooperatively on GOMAXPROCS=1 and respond
// promptly to GC STW requests with zero fast-path calls, zero fast-path GC
// shadow-stack frames, and zero coroutine frame allocations unless preemption
// is actually requested.
package preempt

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// SymPreemptFlag is the global runtime preemption flag polled at loop headers.
const SymPreemptFlag = "runtime.rtPreemptFlag"

// atomicMonotonic matches lir.AtomicMonotonic (1) without importing internal/lir.
const atomicMonotonic int64 = 1

type pollMode uint8

const (
	pollNone pollMode = iota
	pollSuspend
	pollNoSuspend
)

// Options configures cooperative loop preemption insertion.
type Options struct {
	Debug      int
	DiagWriter io.Writer
	SpecFacts  map[string]ipa.FuncFacts
}

// Run inserts cooperative preemption polls at eligible loop headers in work.
// Functions in runtime/runtime-imported packages, //go:nosplit /
// //go:nowritebarrier* / //go:systemstack functions,
// and unreachable functions are strictly untouched. Functions whose loops can
// run without coroutine suspension (stack-alloc pressure + finite non-spin
// loops, or IPA/SpecFacts MaySuspend==false) receive FlagNonBlock STW+step
// polls instead of suspending polls.
func Run(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if work == nil {
		return fmt.Errorf("preempt: nil working package")
	}
	if work.IsFrozen() {
		return fmt.Errorf("preempt: expected mutable working package")
	}
	if facts == nil {
		return nil
	}
	if !facts.LoopPreemptActive() {
		return nil
	}
	if work.Policy().SuppressLoopPreempt() {
		return nil
	}

	var types *pollTypes
	origCount := work.NumFuncs()
	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !canPollFunc(work, fn, facts, opts.SpecFacts) {
			continue
		}
		if !fn.HasLoops() {
			continue
		}
		polled, stripPlans, stridedPlans := selectPollTargets(work, fn, facts, opts.SpecFacts)
		if len(polled) == 0 {
			continue
		}
		if types == nil {
			types = newPollTypes(work)
		}
		if err := rewriteFuncWithPolls(work, fn, polled, stripPlans, stridedPlans, types); err != nil {
			return fmt.Errorf("preempt: %s: %w", fn.Sym(), err)
		}
		if opts.Debug > 0 && opts.DiagWriter != nil {
			fmt.Fprintf(opts.DiagWriter, "%s: inserted %d cooperative loop preemption poll(s)\n", fn.Sym(), len(polled))
		}
	}
	return nil
}

type pollTypes struct {
	pkg      *goir.Package
	boolTID  goir.TypeID
	u32TID   goir.TypeID
	u32PtrID goir.TypeID
	memTID   goir.TypeID
	flagSym  goir.SymID
}

func newPollTypes(pkg *goir.Package) *pollTypes {
	t := &pollTypes{
		pkg:    pkg,
		memTID: pkg.MemType(),
	}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		ty := pkg.Type(id)
		if ty.Name() != "" {
			continue
		}
		switch ty.Kind() {
		case goir.TypeBool:
			if t.boolTID == 0 {
				t.boolTID = id
			}
		case goir.TypeUint32:
			if t.u32TID == 0 {
				t.u32TID = id
			}
		case goir.TypePointer:
			if t.u32PtrID == 0 && t.u32TID != 0 && ty.Elem().ID() == t.u32TID {
				t.u32PtrID = id
			}
		}
	}
	if t.boolTID == 0 {
		t.boolTID = pkg.AddBasicType(goir.TypeBool)
	}
	if t.u32TID == 0 {
		t.u32TID = pkg.AddBasicType(goir.TypeUint32)
	}
	if t.u32PtrID == 0 {
		for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
			ty := pkg.Type(id)
			if ty.Name() == "" && ty.Kind() == goir.TypePointer && ty.Elem().ID() == t.u32TID {
				t.u32PtrID = id
				break
			}
		}
	}
	if t.u32PtrID == 0 {
		t.u32PtrID = pkg.AddPointerType(t.u32TID)
	}
	t.flagSym = pkg.InternSymbol(SymPreemptFlag)
	return t
}

// computeMemPhiBlocks computes the exact iterated dominance frontier (IDF) of
// all memory-modifying blocks in fn (original non-Phi memory defs union polled
// headers), returning which reachable blocks require a memory OpPhi.
func computeMemPhiBlocks(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID, polled map[ssa.BlockID]pollMode) []bool {
	n := fn.NumBlocks()
	reachable := make([]bool, n)
	for _, b := range rpo {
		reachable[b] = true
	}

	// Build dominance frontier DF[x] for reachable blocks using the Cooper-Harvey-Kennedy
	// runner algorithm with O(1) per-block stamp deduplication.
	df := make([][]ssa.BlockID, n)
	dfSeen := make([]int32, n)
	for _, b := range rpo {
		blk := fn.Block(b)
		reachPreds := 0
		for pi := range blk.NumPreds() {
			if reachable[blk.Pred(pi)] {
				reachPreds++
			}
		}
		if reachPreds < 2 {
			continue
		}
		idomB := dt.IDom(b)
		stamp := int32(b) + 1
		for pi := range blk.NumPreds() {
			runner := blk.Pred(pi)
			if !reachable[runner] {
				continue
			}
			for runner != ssa.NoBlock && runner != idomB {
				if dfSeen[runner] != stamp {
					dfSeen[runner] = stamp
					df[runner] = append(df[runner], b)
				}
				next := dt.IDom(runner)
				if next == runner {
					break
				}
				runner = next
			}
		}
	}

	needsPhi := make([]bool, n)
	inWork := make([]bool, n)
	work := make([]ssa.BlockID, 0, len(rpo))

	for _, b := range rpo {
		if b == 0 {
			continue
		}
		modifies := polled[b] != pollNone
		if !modifies {
			blk := fn.Block(b)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() != goir.OpPhi && v.Op() != goir.OpInitMem && v.IsMemory() {
					modifies = true
					break
				}
			}
		}
		if modifies {
			inWork[b] = true
			work = append(work, b)
		}
	}

	for head := 0; head < len(work); head++ {
		x := work[head]
		for _, y := range df[x] {
			if y == 0 || needsPhi[y] {
				continue
			}
			needsPhi[y] = true
			if !inWork[y] {
				inWork[y] = true
				work = append(work, y)
			}
		}
	}
	return needsPhi
}

type clonedDataPhi struct {
	origID ssa.ValueID
	newID  ssa.ValueID
}

// rewriteFuncWithPolls rebuilds fn in RPO with cold-branch cooperative
// preemption polls inserted at every header block in polled (strip-mining
// eligible pure counted leaf loops in stripPlans), threading valid SSA memory
// tokens across all blocks (including pure-arithmetic loops).
func rewriteFuncWithPolls(
	work *goir.Package,
	fn goir.Func,
	polled map[ssa.BlockID]pollMode,
	stripPlans map[ssa.BlockID]*stripMinePlan,
	stridedPlans map[ssa.BlockID]*stridedPollPlan,
	pt *pollTypes,
) error {
	dt := fn.DomTree()
	rpo := dt.RPO()
	nOld := fn.NumBlocks()
	if len(rpo) == 0 {
		return nil
	}
	needsMemPhi := computeMemPhiBlocks(fn, dt, rpo, polled)

	// Index which strip-mined loop (if any) owns each body block.
	bodyOwner := make(map[ssa.BlockID]*stripMineState)
	stripStates := make(map[ssa.BlockID]*stripMineState, len(stripPlans))

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)

	headBlk := make([]ssa.BlockID, nOld)
	flagChkBlk := make([]ssa.BlockID, nOld)
	preemptBlk := make([]ssa.BlockID, nOld)
	contBlk := make([]ssa.BlockID, nOld)
	tailBlk := make([]ssa.BlockID, nOld)
	for i := range nOld {
		headBlk[i] = ssa.NoBlock
		flagChkBlk[i] = ssa.NoBlock
		preemptBlk[i] = ssa.NoBlock
		contBlk[i] = ssa.NoBlock
		tailBlk[i] = ssa.NoBlock
	}

	// Pre-allocate new blocks in RPO order so entry block 0 stays BlockID(0).
	for _, ob := range rpo {
		hb := fb.AddBlock()
		headBlk[ob] = hb
		if pl := stripPlans[ob]; pl != nil {
			var st *stripMineState
			if pl.mode == stripModeCounter {
				st = &stripMineState{
					plan:       pl,
					preemptBlk: fb.AddBlock(),
					stripInit:  fb.AddBlock(),
					innerHdr:   fb.AddBlock(),
					outerToIn:  make(map[ssa.ValueID]ssa.ValueID),
				}
			} else {
				st = &stripMineState{
					plan:         pl,
					checkBackBlk: fb.AddBlock(),
					pollBlk:      fb.AddBlock(),
					preemptBlk:   fb.AddBlock(),
					stripInit:    fb.AddBlock(),
					addSpanBlk:   fb.AddBlock(),
					satJoin:      fb.AddBlock(),
					useSatBlk:    fb.AddBlock(),
					stripJoin:    fb.AddBlock(),
					innerHdr:     fb.AddBlock(),
					outerToIn:    make(map[ssa.ValueID]ssa.ValueID),
				}
			}
			stripStates[ob] = st
			for b := range pl.inLoop {
				if b != ob {
					bodyOwner[b] = st
				}
			}
			tailBlk[ob] = hb
		} else if polled[ob] != pollNone {
			if stridedPlans[ob] != nil {
				flagChkBlk[ob] = fb.AddBlock()
			}
			pb := fb.AddBlock()
			cb := fb.AddBlock()
			preemptBlk[ob] = pb
			contBlk[ob] = cb
			tailBlk[ob] = cb
		} else {
			tailBlk[ob] = hb
		}
	}

	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nOld)
	outMem := make([]ssa.ValueID, nOld)
	memPhiOf := make([]ssa.ValueID, nOld)
	dataPhisOf := make([][]clonedDataPhi, nOld)
	wiredOrigPreds := make([][]int, nOld)
	var synthOneU32, synthFalseBool, synthTrueBool ssa.ValueID

	lookup := func(oldID ssa.ValueID) ssa.ValueID {
		if oldID == ssa.NoValue || int(oldID) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[oldID]
	}

	for _, ob := range rpo {
		origBlk := fn.Block(ob)
		hb := headBlk[ob]
		owner := bodyOwner[ob]

		// Inside a strip-mined loop body, references to the header's OpPhis must
		// resolve to the inner strip Phis rather than H_outer's Phis.
		blockLookup := lookup
		if owner != nil {
			blockLookup = func(oldID ssa.ValueID) ssa.ValueID {
				if mapped, ok := owner.outerToIn[oldID]; ok {
					return mapped
				}
				return lookup(oldID)
			}
		}

		// 1. Entry memory token + parameter/Phi prefix on hb.
		var curMem ssa.ValueID
		if ob == 0 {
			curMem = fb.InitMem()
			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				switch v.Op() {
				case goir.OpInitMem:
					valMap[v.ID()] = curMem
				case goir.OpParam:
					pid := fb.Param(int(v.AuxInt()))
					copyValMeta(fb.Value(pid), v)
					valMap[v.ID()] = pid
				}
			}
		} else {
			wp := wiredOrigPreds[ob]
			if needsMemPhi[ob] {
				mArgs := make([]ssa.ValueID, len(wp))
				for k, origPredIdx := range wp {
					pred := origBlk.Pred(origPredIdx)
					if owner != nil && pred == owner.plan.header {
						mArgs[k] = owner.innerMemOut
					} else {
						mArgs[k] = outMem[pred]
					}
				}
				mp := fb.AddPhi(hb, pt.memTID, mArgs...)
				memPhiOf[ob] = mp
				curMem = mp
			} else {
				idom := dt.IDom(ob)
				if owner != nil && idom == owner.plan.header {
					curMem = owner.innerMemOut
				} else {
					curMem = outMem[idom]
				}
			}

			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				if v.Op() != goir.OpPhi {
					continue
				}
				if v.IsMemory() {
					// Original memory Phis are superseded by minimal IDF memory Phis.
					valMap[v.ID()] = curMem
					continue
				}
				pArgs := make([]ssa.ValueID, len(wp))
				for k, origPredIdx := range wp {
					pArgs[k] = blockLookup(v.ArgID(origPredIdx))
				}
				newPhi := fb.AddPhi(hb, v.TypeID(), pArgs...)
				copyValMeta(fb.Value(newPhi), v)
				valMap[v.ID()] = newPhi
				dataPhisOf[ob] = append(dataPhisOf[ob], clonedDataPhi{origID: v.ID(), newID: newPhi})
			}
		}

		// 2a. Strip-mined loop header: emit H_outer, poll/preempt, strip init,
		//     and H_inner; skip standard body/terminator cloning.
		if st := stripStates[ob]; st != nil {
			visited[ob] = true
			if st.plan.mode == stripModeCounter {
				emitStripMinedCounterHeader(
					fb, fn, st.plan, hb, curMem, dataPhisOf[ob], valMap, lookup, pt, st,
					headBlk, visited, wiredOrigPreds, memPhiOf, dataPhisOf,
				)
				outMem[ob] = st.innerMemOut
			} else {
				outMem[ob] = curMem
				wp := wiredOrigPreds[ob]
				cFalse := fb.AddConstInt(0, pt.boolTID, 0)
				bArgs := make([]ssa.ValueID, len(wp))
				for k := range wp {
					bArgs[k] = cFalse
				}
				st.backPhi = fb.AddPhi(hb, pt.boolTID, bArgs...)
				emitStripMinedHeader(
					fb, fn, st.plan, hb, curMem, dataPhisOf[ob], valMap, lookup, pt, st,
					headBlk, visited, wiredOrigPreds, memPhiOf, dataPhisOf,
				)
			}
			continue
		}

		// 2b. Standard polled header: emit cold-branch preemption check on hb -> {pb, cb},
		//     or stride-gated check `if (iv & 1023) == 0 { if rtPreemptFlag != 0 { poll } }`
		//     for unit-stride counted call-bearing loops.
		bodyBlk := hb
		if mode := polled[ob]; mode != pollNone {
			pb := preemptBlk[ob]
			cb := contBlk[ob]
			if sp := stridedPlans[ob]; sp != nil {
				fbk := flagChkBlk[ob]
				hBuilder := fb.Block(hb)
				switch sp.kind {
				case stridedPollIV:
					ivNew := lookup(sp.ivPhi)
					cMask := fb.AddConstInt(hb, sp.ivTID, pollStrideMask)
					cZeroIV := fb.AddConstInt(hb, sp.ivTID, 0)
					rem := hBuilder.AddOp(goir.OpAnd, sp.ivTID, ssa.NoValue, 0, 0, 0, ivNew, cMask)
					hit := hBuilder.AddOp(goir.OpCmpEQ, pt.boolTID, ssa.NoValue, 0, 0, 0, rem.ID(), cZeroIV)
					hit.AddFlags(goir.FlagUnlikely)
					fb.SetBlock(hb, goir.If(hit.ID(), fbk, cb))
				case stridedPollSynthCounter:
					if synthOneU32 == ssa.NoValue {
						synthOneU32 = fb.AddConstInt(0, pt.u32TID, 1)
					}
					wp := wiredOrigPreds[ob]
					cArgs := make([]ssa.ValueID, len(wp))
					for k := range wp {
						cArgs[k] = synthOneU32
					}
					sp.synthPhi = fb.AddPhi(hb, pt.u32TID, cArgs...)
					cMask := fb.AddConstInt(hb, pt.u32TID, pollStrideMask)
					cZero := fb.AddConstInt(hb, pt.u32TID, 0)
					rem := hBuilder.AddOp(goir.OpAnd, pt.u32TID, ssa.NoValue, 0, 0, 0, sp.synthPhi, cMask)
					hit := hBuilder.AddOp(goir.OpCmpEQ, pt.boolTID, ssa.NoValue, 0, 0, 0, rem.ID(), cZero)
					hit.AddFlags(goir.FlagUnlikely)
					fb.SetBlock(hb, goir.If(hit.ID(), fbk, cb))
				case stridedPollBackEdgeOnly:
					if synthFalseBool == ssa.NoValue {
						synthFalseBool = fb.AddConstInt(0, pt.boolTID, 0)
						synthTrueBool = fb.AddConstInt(0, pt.boolTID, 1)
					}
					wp := wiredOrigPreds[ob]
					bArgs := make([]ssa.ValueID, len(wp))
					for k := range wp {
						bArgs[k] = synthFalseBool
					}
					sp.synthPhi = fb.AddPhi(hb, pt.boolTID, bArgs...)
					fb.SetBlock(hb, goir.If(sp.synthPhi, fbk, cb))
				}

				fBuilder := fb.Block(fbk)
				flagAddr := fBuilder.AddOp(goir.OpGlobalAddr, pt.u32PtrID, ssa.NoValue, 0, pt.flagSym, 0)
				loadRes, mAtomic := fBuilder.AddMemOp(goir.OpAtomic, curMem, atomicMonotonic, 0, 0, []goir.TypeID{pt.u32TID}, flagAddr.ID())
				zero32 := fb.AddConstInt(fbk, pt.u32TID, 0)
				need := fBuilder.AddOp(goir.OpCmpNE, pt.boolTID, ssa.NoValue, 0, 0, 0, loadRes[0].ID(), zero32)
				need.AddFlags(goir.FlagUnlikely)
				fb.SetBlock(fbk, goir.If(need.ID(), pb, cb))

				pBuilder := fb.Block(pb)
				_, mPreempt := pBuilder.AddMemOp(goir.OpPreemptCheck, mAtomic.ID(), 0, 0, 0, nil)
				if mode == pollNoSuspend {
					mPreempt.AddFlags(goir.FlagNonBlock)
				}
				fb.SetBlock(pb, goir.Plain(cb))

				// Predecessors of cb are [hb (edge 0), fbk (edge 1), pb (edge 2)] in exact wiring order.
				curMem = fb.AddPhi(cb, pt.memTID, curMem, mAtomic.ID(), mPreempt.ID())
				if sp.kind == stridedPollSynthCounter {
					sp.synthNextCnt = fb.Block(cb).AddOp(goir.OpAdd, pt.u32TID, ssa.NoValue, 0, 0, 0, sp.synthPhi, synthOneU32).ID()
				}
			} else {
				hBuilder := fb.Block(hb)

				flagAddr := hBuilder.AddOp(goir.OpGlobalAddr, pt.u32PtrID, ssa.NoValue, 0, pt.flagSym, 0)
				loadRes, mAtomic := hBuilder.AddMemOp(goir.OpAtomic, curMem, atomicMonotonic, 0, 0, []goir.TypeID{pt.u32TID}, flagAddr.ID())
				zero32 := fb.AddConstInt(hb, pt.u32TID, 0)
				need := hBuilder.AddOp(goir.OpCmpNE, pt.boolTID, ssa.NoValue, 0, 0, 0, loadRes[0].ID(), zero32)
				need.AddFlags(goir.FlagUnlikely)
				fb.SetBlock(hb, goir.If(need.ID(), pb, cb))

				pBuilder := fb.Block(pb)
				_, mPreempt := pBuilder.AddMemOp(goir.OpPreemptCheck, mAtomic.ID(), 0, 0, 0, nil)
				if mode == pollNoSuspend {
					mPreempt.AddFlags(goir.FlagNonBlock)
				}
				fb.SetBlock(pb, goir.Plain(cb))

				// Predecessors of cb are [hb (edge 0), pb (edge 1)] in exact wiring order.
				curMem = fb.AddPhi(cb, pt.memTID, mAtomic.ID(), mPreempt.ID())
			}
			bodyBlk = cb
		}

		// 3. Clone all non-Phi/non-Param/non-InitMem instructions of origBlk into bodyBlk.
		dstBlk := fb.Block(bodyBlk)
		for vi := range origBlk.NumValues() {
			v := origBlk.Value(vi)
			switch v.Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpPhi:
				continue
			}
			newID, nextMem := cloneInstruction(dstBlk, fb, v, curMem, blockLookup)
			valMap[v.ID()] = newID
			curMem = nextMem
		}

		outMem[ob] = curMem
		visited[ob] = true

		// 4a. Latch of a strip-mined loop: branch to H_inner (fast unpolled
		//     inner back-edge) vs H_outer (polled outer strip).
		if owner != nil && ob == owner.plan.latch {
			tb := tailBlk[ob]
			se := origBlk.SuccEdge(0)
			origPredIdx := se.Index()
			hdrOrig := owner.plan.header
			var cont goir.Value
			var innerPhis []goir.PhiIncoming
			if owner.innerMemPhi != ssa.NoValue {
				innerPhis = append(innerPhis, goir.PhiIncoming{Phi: owner.innerMemPhi, Value: curMem})
			}
			if owner.plan.mode == stripModeCounter {
				cOne := fb.AddConstInt(tb, pt.u32TID, 1)
				cZero := fb.AddConstInt(tb, pt.u32TID, 0)
				cntNext := fb.Block(tb).AddOp(goir.OpSub, pt.u32TID, ssa.NoValue, 0, 0, 0, owner.cntPhi, cOne)
				cont = fb.Block(tb).AddOp(goir.OpCmpNE, pt.boolTID, ssa.NoValue, 0, 0, 0, cntNext.ID(), cZero)
				innerPhis = append(innerPhis, goir.PhiIncoming{Phi: owner.cntPhi, Value: cntNext.ID()})
			} else {
				ivInner := owner.outerToIn[owner.plan.ivPhi]
				cont = fb.Block(tb).AddOp(goir.OpCmpLT, pt.boolTID, ssa.NoValue, 0, 0, 0, ivInner, owner.limitVal)
			}
			for _, dp := range owner.innerData {
				origPhi := fn.Value(dp.origID)
				innerPhis = append(innerPhis, goir.PhiIncoming{
					Phi:   dp.newID,
					Value: blockLookup(origPhi.ArgID(origPredIdx)),
				})
			}

			var outerPhis []goir.PhiIncoming
			if mp := memPhiOf[hdrOrig]; mp != ssa.NoValue {
				outerPhis = append(outerPhis, goir.PhiIncoming{Phi: mp, Value: curMem})
			}
			if owner.backPhi != ssa.NoValue {
				cTrue := fb.AddConstInt(tb, pt.boolTID, 1)
				outerPhis = append(outerPhis, goir.PhiIncoming{Phi: owner.backPhi, Value: cTrue})
			}
			for _, dp := range dataPhisOf[hdrOrig] {
				origPhi := fn.Value(dp.origID)
				outerPhis = append(outerPhis, goir.PhiIncoming{
					Phi:   dp.newID,
					Value: blockLookup(origPhi.ArgID(origPredIdx)),
				})
			}

			spec := goir.If(cont.ID(), owner.innerHdr, headBlk[hdrOrig])
			if len(innerPhis) > 0 {
				spec = spec.WithEdgePhis(0, innerPhis...)
			}
			if len(outerPhis) > 0 {
				spec = spec.WithEdgePhis(1, outerPhis...)
			}
			fb.SetBlock(tb, spec)
			fb.SetBlockLoc(tb, origBlk.TermLoc(), origBlk.TermInlSite())
			continue
		}

		// 4b. Emit origBlk's terminator on tailBlk[ob], attaching NewEdgePhis for
		//     any already-visited successor blocks (loop back-edges / cross-edges).
		tb := tailBlk[ob]
		var spec goir.BlockSpec
		switch origBlk.Kind() {
		case goir.BlockPlain:
			spec = goir.Plain(headBlk[origBlk.Succ(0)])
		case goir.BlockIf:
			spec = goir.If(blockLookup(origBlk.Control(0)), headBlk[origBlk.Succ(0)], headBlk[origBlk.Succ(1)])
		case goir.BlockSwitch:
			cases := make([]goir.SwitchCase, origBlk.NumSwitchCases())
			for ci := range cases {
				cases[ci] = goir.SwitchCase{
					Value:  origBlk.SwitchCase(ci),
					Target: headBlk[origBlk.Succ(1+ci)],
				}
			}
			spec = goir.Switch(blockLookup(origBlk.Control(0)), headBlk[origBlk.Succ(0)], cases...)
		case goir.BlockRet:
			rets := make([]ssa.ValueID, origBlk.NumControls())
			for ci := range rets {
				rets[ci] = blockLookup(origBlk.Control(ci))
			}
			spec = goir.Ret(rets...)
		case goir.BlockExit:
			spec = goir.Exit(blockLookup(origBlk.Control(0)))
		case goir.BlockUnreachable:
			spec = goir.Unreachable()
		default:
			return fmt.Errorf("unsupported block kind %s in %s", origBlk.Kind(), ob)
		}

		for ei := range origBlk.NumSuccs() {
			se := origBlk.SuccEdge(ei)
			succOrig := se.Block()
			origPredIdx := se.Index()
			if !visited[succOrig] {
				wiredOrigPreds[succOrig] = append(wiredOrigPreds[succOrig], origPredIdx)
				continue
			}
			var phis []goir.PhiIncoming
			if mp := memPhiOf[succOrig]; mp != ssa.NoValue {
				phis = append(phis, goir.PhiIncoming{Phi: mp, Value: curMem})
			}
			if sp := stridedPlans[succOrig]; sp != nil && sp.synthPhi != ssa.NoValue {
				switch sp.kind {
				case stridedPollSynthCounter:
					val := synthOneU32
					if sp.inLoop[ob] {
						val = sp.synthNextCnt
					}
					phis = append(phis, goir.PhiIncoming{Phi: sp.synthPhi, Value: val})
				case stridedPollBackEdgeOnly:
					val := synthFalseBool
					if sp.inLoop[ob] {
						val = synthTrueBool
					}
					phis = append(phis, goir.PhiIncoming{Phi: sp.synthPhi, Value: val})
				}
			}
			for _, dp := range dataPhisOf[succOrig] {
				origPhi := fn.Value(dp.origID)
				phis = append(phis, goir.PhiIncoming{
					Phi:   dp.newID,
					Value: blockLookup(origPhi.ArgID(origPredIdx)),
				})
			}
			if len(phis) > 0 {
				spec = spec.WithEdgePhis(ei, phis...)
			}
		}

		fb.SetBlock(tb, spec)
		fb.SetBlockLoc(tb, origBlk.TermLoc(), origBlk.TermInlSite())
	}

	fn.RemapResultSlots(fb, lookup)
	fn.RemapVars(fb, lookup)
	work.ReplaceFunc(fb)
	return nil
}

func cloneInstruction(
	dstBlk goir.Block,
	fb *goir.FuncBuilder,
	v goir.Value,
	curMem ssa.ValueID,
	lookup func(ssa.ValueID) ssa.ValueID,
) (newID, nextMem ssa.ValueID) {
	memIn := ssa.NoValue
	if v.MemoryArg() != ssa.NoValue {
		memIn = curMem
	}
	var args []ssa.ValueID
	if n := v.NumArgs(); n > 0 {
		args = make([]ssa.ValueID, n)
		for i := range n {
			args[i] = lookup(v.ArgID(i))
		}
	}
	nv := dstBlk.AddOp(v.Op(), v.TypeID(), memIn, v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
	copyValMeta(nv, v)
	nextMem = curMem
	if v.IsMemory() {
		nextMem = nv.ID()
	}
	return nv.ID(), nextMem
}

func copyValMeta(dst, src goir.Value) {
	if fl := src.Flags(); fl != 0 {
		dst.SetFlags(fl)
	}
	if loc := src.Loc(); loc.IsValid() {
		dst.SetLoc(loc)
	}
	if site := src.InlSite(); site != 0 {
		dst.SetInlSite(site)
	}
}
