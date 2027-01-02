package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// ---------------------------------------------------------------------------
// Phase 2: Reachability Pruning, Cytron Mem2Reg, Memory SSA, FuncBuilder Emit
// ---------------------------------------------------------------------------

// irFuncView adapts *funcLowerer to ssa.FuncView so Phase 2 directly reuses
// internal/ssa.BuildDomTree and ComputeFrontiers.
type irFuncView struct{ fl *funcLowerer }
type irBlockView struct {
	fl *funcLowerer
	id ssa.BlockID
}

func (v irFuncView) NumBlocks() int          { return len(v.fl.blocks) }
func (v irFuncView) NumValues() int          { return len(v.fl.vals) }
func (v irFuncView) EntryBlock() ssa.BlockID { return 0 }
func (v irFuncView) BlockView(id ssa.BlockID) ssa.BlockView {
	return irBlockView{fl: v.fl, id: id}
}
func (v irFuncView) ValueBlock(id ssa.ValueID) ssa.BlockID {
	return ssa.BlockID(v.fl.vals[id].block)
}
func (v irFuncView) NumValueArgs(id ssa.ValueID) int { return len(v.fl.vals[id].args) }
func (v irFuncView) ValueArg(id ssa.ValueID, i int) ssa.ValueID {
	return ssa.ValueID(v.fl.vals[id].args[i])
}
func (v irFuncView) ValueMem(id ssa.ValueID) ssa.ValueID {
	return ssa.ValueID(v.fl.vals[id].mem)
}
func (v irFuncView) IsPhi(id ssa.ValueID) bool { return v.fl.vals[id].op == OpPhi }

func (b irBlockView) BlockID() ssa.BlockID      { return b.id }
func (b irBlockView) NumPreds() int             { return len(b.fl.blocks[b.id].preds) }
func (b irBlockView) Pred(i int) ssa.BlockID    { return ssa.BlockID(b.fl.blocks[b.id].preds[i].from) }
func (b irBlockView) NumSuccs() int             { return len(b.fl.blocks[b.id].succs) }
func (b irBlockView) Succ(i int) ssa.BlockID    { return ssa.BlockID(b.fl.blocks[b.id].succs[i]) }
func (b irBlockView) NumValues() int            { return len(b.fl.blocks[b.id].values) }
func (b irBlockView) ValueID(i int) ssa.ValueID { return ssa.ValueID(b.fl.blocks[b.id].values[i]) }
func (b irBlockView) NumControls() int          { return len(b.fl.blocks[b.id].controls) }
func (b irBlockView) Control(i int) ssa.ValueID { return ssa.ValueID(b.fl.blocks[b.id].controls[i]) }

func (fl *funcLowerer) finish() error {
	if fl.err != nil {
		return fl.err
	}
	// 1. Terminate any open blocks and compact to reachable blocks in RPO order.
	fl.pruneUnreachableAndBuildPreds()

	// 2. Build Dominator Tree and Dominance Frontiers using shared internal/ssa.
	dt := ssa.BuildDomTree(irFuncView{fl})
	dt.ComputeFrontiers(irFuncView{fl})

	// 3. Cytron Mem2Reg for non-address-taken scalar local slots + trivial Phi simplification.
	fl.runMem2Reg(dt)

	// 3.5. Devirtualize local OpCallIndirect(OpFuncAddr(sym), ...) -> OpCall(sym, ...)
	// so local zero-capture function literals (e.g. `utod := func(...)`) become
	// direct calls before dead-value pruning and Stage 2 summary extraction.
	fl.devirtualizeLocalFuncAddrCalls()

	// 4. Prune dead pure instructions left behind by Mem2Reg.
	fl.pruneDeadPureValues()

	// 5. Cytron Memory-Token SSA threading (guarantees linear memory chains).
	fl.threadMemorySSA(dt)

	// 6. Emit compacted, dense, verified SSA into Package via FuncBuilder.
	return fl.emitToPackage()
}

func (fl *funcLowerer) devirtualizeLocalFuncAddrCalls() {
	for _, blk := range fl.blocks {
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead || v.op != OpCallIndirect || len(v.args) == 0 {
				continue
			}
			callee := fl.vals[v.args[0]]
			if callee != nil && !callee.dead && callee.op == OpFuncAddr && callee.flags&FlagExternWeak == 0 {
				sym := fl.b.pkg.Symbol(callee.auxSym)
				if targetSym, flags, ok := fl.b.foreignDeclCallInfo(sym); ok {
					v.op = OpForeignCall
					v.auxSym = fl.b.internSym(targetSym)
					v.flags |= flags
				} else {
					v.op = OpCall
					v.auxSym = callee.auxSym
				}
				v.args = v.args[1:]
			}
		}
	}
}

func (fl *funcLowerer) pruneUnreachableAndBuildPreds() {
	// Ensure every block has a valid terminator before traversing.
	for _, blk := range fl.blocks {
		if blk.kind == BlockInvalid {
			if len(fl.resTIDs) == 0 {
				blk.kind = BlockRet
			} else {
				blk.kind = BlockUnreachable
			}
		}
	}

	// Compute postorder DFS from b0 to get deterministic RPO of reachable blocks.
	n := len(fl.blocks)
	seen := make([]bool, n)
	var post []int
	type frame struct {
		b   int
		idx int
	}
	stack := []frame{{b: 0}}
	seen[0] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		blk := fl.blocks[top.b]
		if top.idx < len(blk.succs) {
			succ := blk.succs[top.idx]
			top.idx++
			if !seen[succ] {
				seen[succ] = true
				stack = append(stack, frame{b: succ})
			}
			continue
		}
		post = append(post, top.b)
		stack = stack[:len(stack)-1]
	}

	// Mark instructions in unreachable blocks dead.
	for i, blk := range fl.blocks {
		if !seen[i] {
			for _, vid := range blk.values {
				fl.vals[vid].dead = true
			}
		}
	}

	// Remap reachable blocks into dense RPO order (0..len(post)-1; b0 stays 0).
	remap := make([]int, n)
	for i := range remap {
		remap[i] = -1
	}
	newBlocks := make([]*irBlock, len(post))
	for i := range post {
		oldID := post[len(post)-1-i]
		remap[oldID] = i
		blk := fl.blocks[oldID]
		blk.id = i
		blk.preds = nil
		newBlocks[i] = blk
	}
	for _, blk := range newBlocks {
		for si, oldSucc := range blk.succs {
			newSucc := remap[oldSucc]
			blk.succs[si] = newSucc
			newBlocks[newSucc].preds = append(newBlocks[newSucc].preds, irEdge{
				from:     blk.id,
				succSlot: si,
			})
		}
		for _, vid := range blk.values {
			fl.vals[vid].block = blk.id
		}
	}
	fl.blocks = newBlocks
	fl.mergeLinearBlocks()
}

func (fl *funcLowerer) runMem2Reg(dt *ssa.DomTree) {
	if len(fl.slots) == 0 {
		return
	}
	// Drain pending named/anonymous struct definitions so isPromotableType sees
	// exact completed sizes for parameter and local struct slots.
	fl.b.types.drainPending()

	// Map slot pointer ValueID -> slot index.
	ptrToSlot := make(map[int]int, len(fl.slots))
	for _, s := range fl.slots {
		if s.promotable && !isPromotableType(fl.b.pkg.Type(s.elemType)) {
			s.promotable = false
		}
		if s.promotable && !fl.vals[s.allocTuple].dead {
			ptrToSlot[s.ptrVal] = s.id
		}
	}
	if len(ptrToSlot) == 0 {
		return
	}

	// Verify each candidate slot is used ONLY by direct OpLoad(ptr) and OpStore(ptr, val).
	for _, blk := range fl.blocks {
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead {
				continue
			}
			for ai, arg := range v.args {
				sid, isSlot := ptrToSlot[arg]
				if !isSlot {
					continue
				}
				switch v.op {
				case OpLoad:
					if ai != 0 || v.flags&FlagRelaxedAtomic != 0 || !typesIdentical(fl.b.pkg.Type(v.typeID), fl.b.pkg.Type(fl.slots[sid].elemType)) {
						fl.slots[sid].promotable = false
					}
				case OpStore:
					if ai != 0 {
						// Slot pointer stored as a value escapes.
						fl.slots[sid].promotable = false
					}
				default:
					fl.slots[sid].promotable = false
				}
			}
		}
		for _, ctrl := range blk.controls {
			if sid, isSlot := ptrToSlot[ctrl]; isSlot {
				fl.slots[sid].promotable = false
			}
		}
	}

	// Collect final promotable slots and their defining blocks.
	promotable := make(map[int]bool)
	defBlocks := make(map[int][]int)
	for _, s := range fl.slots {
		if s.promotable && !fl.vals[s.allocTuple].dead {
			promotable[s.id] = true
		}
	}
	if len(promotable) == 0 {
		return
	}

	seenSlotMark := make([]uint32, len(fl.slots))
	var blkEpoch uint32
	for _, blk := range fl.blocks {
		blkEpoch++
		if blkEpoch == 0 {
			clear(seenSlotMark)
			blkEpoch = 1
		}
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead || v.op != OpStore || len(v.args) < 2 {
				continue
			}
			if sid, ok := ptrToSlot[v.args[0]]; ok && promotable[sid] && seenSlotMark[sid] != blkEpoch {
				seenSlotMark[sid] = blkEpoch
				defBlocks[sid] = append(defBlocks[sid], blk.id)
			}
		}
	}

	// Place Cytron IDF Phis for each promotable slot in deterministic ascending
	// slot order so Phi ValueIDs and FuncBodyHash/SliceHash stay stable across builds.
	promotableIDs := make([]int, 0, len(promotable))
	for sid := range promotable {
		promotableIDs = append(promotableIDs, sid)
	}
	slices.Sort(promotableIDs)

	type slotPhiEntry struct {
		sid   int
		phiID int
	}

	nBlocks := len(fl.blocks)
	slotPhi := make([][]slotPhiEntry, nBlocks)
	hasPhiMark := make([]uint32, nBlocks)
	inWorkMark := make([]uint32, nBlocks)
	var work []int
	var epoch uint32
	for _, sid := range promotableIDs {
		epoch++
		if epoch == 0 {
			clear(hasPhiMark)
			clear(inWorkMark)
			epoch = 1
		}
		work = work[:0]
		for _, db := range defBlocks[sid] {
			inWorkMark[db] = epoch
			work = append(work, db)
		}
		for len(work) > 0 {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			for _, yID := range dt.Frontier(ssa.BlockID(x)) {
				y := int(yID)
				if hasPhiMark[y] == epoch {
					continue
				}
				hasPhiMark[y] = epoch
				phiID := fl.prependPhi(y, fl.slots[sid].elemType)
				slotPhi[y] = append(slotPhi[y], slotPhiEntry{sid: sid, phiID: phiID})
				if inWorkMark[y] != epoch {
					inWorkMark[y] = epoch
					work = append(work, y)
				}
			}
		}
	}

	// Dominator-tree preorder rename across all promotable slots simultaneously.
	curVal := make([]int, len(fl.slots))
	replace := make(map[int]int)
	resolve := func(id int) int {
		for {
			next, ok := replace[id]
			if !ok || next == id {
				return id
			}
			id = next
		}
	}
	readCur := func(sid int) int {
		if curVal[sid] == 0 {
			curVal[sid] = fl.emitZeroInEntry(fl.slots[sid].elemType)
		}
		return resolve(curVal[sid])
	}

	type undoEntry struct {
		sid int
		old int
	}

	var rename func(b int)
	rename = func(b int) {
		var undo []undoEntry
		setCur := func(sid, val int) {
			undo = append(undo, undoEntry{sid: sid, old: curVal[sid]})
			curVal[sid] = val
		}

		// Record Phi definitions at block entry (deterministic ascending slot order).
		for _, ent := range slotPhi[b] {
			fl.recordMem2RegPhiUpdate(ent.sid, ent.phiID)
			setCur(ent.sid, ent.phiID)
		}

		blk := fl.blocks[b]
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead || v.op == OpPhi {
				continue
			}
			for i, a := range v.args {
				v.args[i] = resolve(a)
			}
			switch v.op {
			case OpStore:
				if sid, ok := ptrToSlot[v.args[0]]; ok && promotable[sid] {
					val := resolve(v.args[1])
					if fl.slots[sid].promotedVal == 0 {
						fl.slots[sid].promotedVal = val
					}
					fl.recordMem2RegStoreUpdate(sid, v.id, val, v.pos, v.scope)
					setCur(sid, val)
					v.dead = true
				}
			case OpLoad:
				if sid, ok := ptrToSlot[v.args[0]]; ok && promotable[sid] {
					replace[v.id] = readCur(sid)
					v.dead = true
				}
			}
		}
		for i, ctrl := range blk.controls {
			blk.controls[i] = resolve(ctrl)
		}

		// Populate incoming Phi operands in deterministic ascending slot order
		// so lazy emitZeroInEntry calls in readCur produce identical entry blocks.
		for si, succ := range blk.succs {
			phis := slotPhi[succ]
			if len(phis) == 0 {
				continue
			}
			predIdx := -1
			for pi, pe := range fl.blocks[succ].preds {
				if pe.from == b && pe.succSlot == si {
					predIdx = pi
					break
				}
			}
			if predIdx < 0 {
				continue
			}
			for _, ent := range phis {
				fl.vals[ent.phiID].args[predIdx] = readCur(ent.sid)
			}
		}

		for _, child := range dt.Children(ssa.BlockID(b)) {
			rename(int(child))
		}

		for i := len(undo) - 1; i >= 0; i-- {
			curVal[undo[i].sid] = undo[i].old
		}
	}
	rename(0)

	// Mark promoted allocas and their SelectN projections dead.
	for sid := range promotable {
		s := fl.slots[sid]
		fl.vals[s.allocTuple].dead = true
		fl.vals[s.ptrVal].dead = true
		fl.vals[s.allocMem].dead = true
	}

	// Apply replacements across all Phis and instructions, then simplify trivial/dead Phis.
	fl.applyReplacementsAndSimplifyPhis(replace)
	for sid := range promotable {
		if pv := fl.slots[sid].promotedVal; pv != 0 {
			fl.slots[sid].promotedVal = resolve(pv)
		}
	}
	fl.resolveMem2RegUpdates(resolve)
}

func (fl *funcLowerer) prependPhi(blk int, tid TypeID) int {
	nPreds := len(fl.blocks[blk].preds)
	id := len(fl.vals)
	fl.vals = append(fl.vals, &irVal{
		id:     id,
		block:  blk,
		op:     OpPhi,
		typeID: tid,
		args:   make([]int, nPreds),
		slotID: -1,
	})
	// Insert at the end of the Phi prefix in blk.
	b := fl.blocks[blk]
	pos := 0
	for pos < len(b.values) && fl.vals[b.values[pos]].op == OpPhi {
		pos++
	}
	b.values = slices.Insert(b.values, pos, id)
	return id
}

func (fl *funcLowerer) applyReplacementsAndSimplifyPhis(replace map[int]int) {
	resolve := func(id int) int {
		for {
			next, ok := replace[id]
			if !ok || next == id {
				return id
			}
			id = next
		}
	}

	rewriteAll := func() {
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if v.dead {
					continue
				}
				for i, a := range v.args {
					v.args[i] = resolve(a)
				}
			}
			for i, ctrl := range blk.controls {
				blk.controls[i] = resolve(ctrl)
			}
		}
	}

	rewriteAll()

	// Iteratively simplify trivial Phis (Braun's rule) and eliminate unused Phis.
	for {
		changed := false
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if v.dead || v.op != OpPhi {
					continue
				}
				same := 0
				trivial := true
				for _, a := range v.args {
					ra := resolve(a)
					if ra == v.id {
						continue
					}
					if same == 0 {
						same = ra
					} else if same != ra {
						trivial = false
						break
					}
				}
				if trivial && same != 0 {
					replace[v.id] = same
					v.dead = true
					changed = true
				}
			}
		}
		if changed {
			rewriteAll()
		}

		// Prune Phis with no path to any non-Phi instruction or block control
		// (eliminates both unused Phis and dead Phi-to-Phi cycles across nested
		// loops/merges left behind by minimal Cytron IDF placement).
		livePhi := make([]bool, len(fl.vals))
		var phiWork []int
		markPhi := func(id int) {
			if id > 0 && !fl.vals[id].dead && fl.vals[id].op == OpPhi && !livePhi[id] {
				livePhi[id] = true
				phiWork = append(phiWork, id)
			}
		}
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if v.dead || v.op == OpPhi {
					continue
				}
				for _, a := range v.args {
					markPhi(a)
				}
				if v.hasMem {
					markPhi(v.mem)
				}
			}
			for _, ctrl := range blk.controls {
				markPhi(ctrl)
			}
		}
		for len(phiWork) > 0 {
			pid := phiWork[len(phiWork)-1]
			phiWork = phiWork[:len(phiWork)-1]
			for _, a := range fl.vals[pid].args {
				markPhi(a)
			}
		}
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if !v.dead && v.op == OpPhi && !livePhi[v.id] {
					v.dead = true
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (fl *funcLowerer) pruneDeadPureValues() {
	for {
		used := make([]bool, len(fl.vals))
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if v.dead {
					continue
				}
				for _, a := range v.args {
					used[a] = true
				}
			}
			for _, ctrl := range blk.controls {
				used[ctrl] = true
			}
		}
		removed := false
		for _, blk := range fl.blocks {
			for _, vid := range blk.values {
				v := fl.vals[vid]
				if v.dead || used[v.id] {
					continue
				}
				if v.hasMem || v.prodMem || v.op == OpInitMem || v.op == OpParam || v.op == OpSelectN || v.op == OpClosureEnv || fl.mayPanicPureVal(v) {
					continue
				}
				v.dead = true
				removed = true
			}
		}
		if !removed {
			break
		}
	}
}

func (fl *funcLowerer) mayPanicPureVal(v *irVal) bool {
	var arg0T, arg1T Type
	var arg0IsNil, hasArg1, arg1IsNil, arg1IsConst bool
	var arg1Const int64
	if len(v.args) >= 1 {
		a0 := fl.vals[v.args[0]]
		arg0T = fl.b.pkg.Type(a0.typeID)
		arg0IsNil = a0.op == OpConstNil || a0.op == OpConstZero
	}
	if len(v.args) >= 2 {
		hasArg1 = true
		a1 := fl.vals[v.args[1]]
		arg1T = fl.b.pkg.Type(a1.typeID)
		arg1IsNil = a1.op == OpConstNil || a1.op == OpConstZero
		if a1.op == OpConstInt {
			arg1IsConst = true
			arg1Const = a1.auxInt
		}
	}
	return isLocalPanicPureOp(v.op, fl.b.pkg.Type(v.typeID), arg0T, arg0IsNil, hasArg1, arg1T, arg1IsNil, arg1IsConst, arg1Const)
}

func (fl *funcLowerer) threadMemorySSA(dt *ssa.DomTree) {
	// Check whether any live instruction touches memory.
	hasAnyMem := false
	memDefBlocks := make([]bool, len(fl.blocks))
	memDefBlocks[0] = true
	for _, blk := range fl.blocks {
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead {
				continue
			}
			if v.hasMem || v.prodMem {
				hasAnyMem = true
			}
			if v.prodMem {
				memDefBlocks[blk.id] = true
			}
		}
	}
	if !hasAnyMem {
		return
	}

	// Insert unique OpInitMem at the very start of b0.
	memTID := fl.b.pkg.MemType()
	initMemID := len(fl.vals)
	fl.vals = append(fl.vals, &irVal{
		id:      initMemID,
		block:   0,
		op:      OpInitMem,
		typeID:  memTID,
		prodMem: true,
		slotID:  -1,
	})
	fl.blocks[0].values = slices.Insert(fl.blocks[0].values, 0, initMemID)

	// Place OpPhi <mem> at IDF(memDefBlocks).
	nBlocks := len(fl.blocks)
	memPhi := make([]int, nBlocks)
	inWork := make([]bool, nBlocks)
	var work []int
	for bi, isDef := range memDefBlocks {
		if isDef {
			inWork[bi] = true
			work = append(work, bi)
		}
	}
	for len(work) > 0 {
		x := work[len(work)-1]
		work = work[:len(work)-1]
		for _, yID := range dt.Frontier(ssa.BlockID(x)) {
			y := int(yID)
			if memPhi[y] != 0 {
				continue
			}
			memPhi[y] = fl.prependPhi(y, memTID)
			if !inWork[y] {
				inWork[y] = true
				work = append(work, y)
			}
		}
	}

	// Dominator-tree preorder memory rename.
	curMem := initMemID
	var renameMem func(b int)
	renameMem = func(b int) {
		saved := curMem
		if memPhi[b] != 0 {
			curMem = memPhi[b]
		}
		blk := fl.blocks[b]
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead || v.op == OpPhi {
				continue
			}
			if v.op == OpInitMem {
				curMem = v.id
				continue
			}
			if v.hasMem {
				v.mem = curMem
			}
			if v.prodMem {
				curMem = v.id
			}
		}
		for si, succ := range blk.succs {
			if memPhi[succ] == 0 {
				continue
			}
			for pi, pe := range fl.blocks[succ].preds {
				if pe.from == b && pe.succSlot == si {
					fl.vals[memPhi[succ]].args[pi] = curMem
					break
				}
			}
		}
		for _, child := range dt.Children(ssa.BlockID(b)) {
			renameMem(int(child))
		}
		curMem = saved
	}
	renameMem(0)
}
