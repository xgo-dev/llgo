package ssa

import "fmt"

// VerifySSA checks core SSA invariants over f (mirroring cmd/compile/internal/ssa/check.go):
//   - Entry block has 0 predecessors;
//   - CFG edge multiset symmetry between Succ and Pred;
//   - Value placement, uniqueness, and Phi prefix ordering;
//   - Phi arity, non-memory-arg constraint, and per-predecessor dominance;
//   - Data-operand, memory-token (ValueMem), and block-control dominance.
func (d *DomTree) VerifySSA(f FuncView) error {
	nBlocks := f.NumBlocks()
	if nBlocks == 0 {
		return nil
	}
	entry := f.EntryBlock()
	if uint64(entry) >= uint64(nBlocks) {
		return fmt.Errorf("ssa: entry block %s out of range [0, %d)", entry, nBlocks)
	}
	if d == nil || len(d.rpoIndex) != nBlocks {
		return fmt.Errorf("ssa: DomTree block count mismatch (%d vs %d)", len(d.rpoIndex), nBlocks)
	}
	if np := f.BlockView(entry).NumPreds(); np != 0 {
		return fmt.Errorf("ssa: entry block %s must have 0 predecessors, got %d", entry, np)
	}

	// 1. Verify BlockID consistency and exact edge multiset symmetry between Succ and Pred.
	type edgePair struct{ from, to BlockID }
	succCount := make(map[edgePair]int)
	predCount := make(map[edgePair]int)
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := f.BlockView(b)
		if bv.BlockID() != b {
			return fmt.Errorf("ssa: block %s reports BlockID %s", b, bv.BlockID())
		}
		for i := range bv.NumSuccs() {
			s := bv.Succ(i)
			if uint64(s) >= uint64(nBlocks) {
				return fmt.Errorf("ssa: block %s successor %s out of range [0, %d)", b, s, nBlocks)
			}
			succCount[edgePair{b, s}]++
		}
		for i := range bv.NumPreds() {
			p := bv.Pred(i)
			if uint64(p) >= uint64(nBlocks) {
				return fmt.Errorf("ssa: block %s predecessor %s out of range [0, %d)", b, p, nBlocks)
			}
			predCount[edgePair{p, b}]++
		}
	}
	for e, cnt := range succCount {
		if predCount[e] != cnt {
			return fmt.Errorf("ssa: CFG edge mismatch %s -> %s (succ=%d, pred=%d)", e.from, e.to, cnt, predCount[e])
		}
	}
	for e, cnt := range predCount {
		if succCount[e] != cnt {
			return fmt.Errorf("ssa: CFG edge mismatch %s -> %s (succ=%d, pred=%d)", e.from, e.to, succCount[e], cnt)
		}
	}

	// 2. Verify value placement, uniqueness, and Phi prefix ordering.
	nValues := f.NumValues()
	defBlk := make([]BlockID, nValues)
	defPos := make([]int, nValues)
	for i := range nValues {
		defBlk[i] = NoBlock
		defPos[i] = -1
	}
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := f.BlockView(b)
		seenNonPhi := false
		for pos := range bv.NumValues() {
			v := bv.ValueID(pos)
			if v == NoValue || uint64(v) >= uint64(nValues) {
				return fmt.Errorf("ssa: %s instruction %d has invalid ValueID %s", b, pos, v)
			}
			if defBlk[v] != NoBlock {
				return fmt.Errorf("ssa: %s defined in multiple locations (%s and %s)", v, defBlk[v], b)
			}
			if gotB := f.ValueBlock(v); gotB != b {
				return fmt.Errorf("ssa: %s in %s reports ValueBlock %s", v, b, gotB)
			}
			if f.IsPhi(v) {
				if seenNonPhi {
					return fmt.Errorf("ssa: Phi %s in %s appears after non-Phi instruction", v, b)
				}
			} else {
				seenNonPhi = true
			}
			defBlk[v] = b
			defPos[v] = pos
		}
	}

	checkDefAvailable := func(defVal ValueID, useBlk BlockID, usePos int, context string) error {
		if defVal == NoValue || uint64(defVal) >= uint64(nValues) {
			return fmt.Errorf("ssa: %s references invalid ValueID %s", context, defVal)
		}
		db := defBlk[defVal]
		if db == NoBlock {
			return fmt.Errorf("ssa: %s references unplaced %s", context, defVal)
		}
		if db == useBlk {
			if defPos[defVal] >= usePos {
				return fmt.Errorf("ssa: %s uses %s before its definition in %s", context, defVal, useBlk)
			}
			return nil
		}
		if !d.Dominates(db, useBlk) {
			return fmt.Errorf("ssa: %s uses %s defined in %s which does not dominate %s", context, defVal, db, useBlk)
		}
		return nil
	}

	// 3. Verify SSA dominance across every reachable block.
	for _, b := range d.rpo {
		bv := f.BlockView(b)
		for pos := range bv.NumValues() {
			v := bv.ValueID(pos)
			if f.IsPhi(v) {
				if bv.NumPreds() == 0 {
					return fmt.Errorf("ssa: Phi %s in %s with 0 predecessors", v, b)
				}
				if f.NumValueArgs(v) != bv.NumPreds() {
					return fmt.Errorf("ssa: Phi %s in %s has %d args, want %d (NumPreds)", v, b, f.NumValueArgs(v), bv.NumPreds())
				}
				if mem := f.ValueMem(v); mem != NoValue {
					return fmt.Errorf("ssa: Phi %s in %s must not carry separate ValueMem %s", v, b, mem)
				}
				for k := range bv.NumPreds() {
					pred := bv.Pred(k)
					arg := f.ValueArg(v, k)
					if arg == NoValue || uint64(arg) >= uint64(nValues) {
						return fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s has invalid arg %s", v, b, k, pred, arg)
					}
					db := defBlk[arg]
					if db == NoBlock {
						return fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s references unplaced %s", v, b, k, pred, arg)
					}
					if d.rpoIndex[pred] >= 0 && !d.Dominates(db, pred) {
						return fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s uses %s from %s which does not dominate %s",
							v, b, k, pred, arg, db, pred)
					}
				}
				continue
			}

			for k := range f.NumValueArgs(v) {
				if err := checkDefAvailable(f.ValueArg(v, k), b, pos, fmt.Sprintf("%s arg[%d] in %s", v, k, b)); err != nil {
					return err
				}
			}
			if mem := f.ValueMem(v); mem != NoValue {
				if err := checkDefAvailable(mem, b, pos, fmt.Sprintf("%s mem in %s", v, b)); err != nil {
					return err
				}
			}
		}

		ctrlPos := bv.NumValues()
		for k := range bv.NumControls() {
			if err := checkDefAvailable(bv.Control(k), b, ctrlPos, fmt.Sprintf("%s control[%d]", b, k)); err != nil {
				return err
			}
		}
	}

	return nil
}
