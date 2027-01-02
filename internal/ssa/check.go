package ssa

import (
	"fmt"
	"slices"
)

const (
	verifyUseArg uint8 = iota
	verifyUseMem
	verifyUseControl
)

// VerifySSA checks core SSA invariants over f (mirroring cmd/compile/internal/ssa/check.go):
//   - Entry block has 0 predecessors;
//   - CFG edge multiset symmetry between Succ and Pred;
//   - Value placement, uniqueness, and Phi prefix ordering;
//   - Phi arity, non-memory-arg constraint, and per-predecessor dominance;
//   - Data-operand, memory-token (ValueMem), and block-control dominance.
func (d *DomTree) VerifySSA(f FuncView) error {
	if d == nil && f.NumBlocks() != 0 {
		return fmt.Errorf("ssa: missing DomTree")
	}
	_, err := verifySSA(f, d)
	return err
}

// VerifyStructure checks the CFG and value placement without computing
// dominance. On success it returns the reachable blocks, entry first,
// so callers can check other invariants without a second CFG traversal.
func VerifyStructure(f FuncView) ([]BlockID, error) {
	return verifySSA(f, nil)
}

func verifySSA(f FuncView, d *DomTree) ([]BlockID, error) {
	nBlocks := f.NumBlocks()
	if nBlocks == 0 {
		return nil, nil
	}
	entry := f.EntryBlock()
	if uint64(entry) >= uint64(nBlocks) {
		return nil, fmt.Errorf("ssa: entry block %s out of range [0, %d)", entry, nBlocks)
	}
	if d != nil && len(d.rpoIndex) != nBlocks {
		return nil, fmt.Errorf("ssa: DomTree block count mismatch (%d vs %d)", len(d.rpoIndex), nBlocks)
	}
	if np := f.BlockView(entry).NumPreds(); np != 0 {
		return nil, fmt.Errorf("ssa: entry block %s must have 0 predecessors, got %d", entry, np)
	}

	// 1. Verify BlockID consistency and exact edge multiset symmetry between Succ and Pred.
	totalSuccs := 0
	totalPreds := 0
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := f.BlockView(b)
		if bv.BlockID() != b {
			return nil, fmt.Errorf("ssa: block %s reports BlockID %s", b, bv.BlockID())
		}
		ns := bv.NumSuccs()
		for i := range ns {
			s := bv.Succ(i)
			if uint64(s) >= uint64(nBlocks) {
				return nil, fmt.Errorf("ssa: block %s successor %s out of range [0, %d)", b, s, nBlocks)
			}
		}
		np := bv.NumPreds()
		for i := range np {
			p := bv.Pred(i)
			if uint64(p) >= uint64(nBlocks) {
				return nil, fmt.Errorf("ssa: block %s predecessor %s out of range [0, %d)", b, p, nBlocks)
			}
		}
		totalSuccs += ns
		totalPreds += np
	}
	if totalSuccs != totalPreds {
		return nil, verifyCFGEdgesSlow(f, nBlocks)
	}
	if totalSuccs > 0 {
		// Pack (from, to) edges into a single non-pointer []uint64 allocation
		// so valid CFGs avoid two hash-map allocations and GC scanning.
		edges := make([]uint64, totalSuccs*2)
		succEdges := edges[:totalSuccs]
		predEdges := edges[totalSuccs:]
		si, pi := 0, 0
		for bi := range nBlocks {
			bv := f.BlockView(BlockID(bi))
			bHi := uint64(bi) << 32
			for i := range bv.NumSuccs() {
				succEdges[si] = bHi | uint64(bv.Succ(i))
				si++
			}
			bLo := uint64(bi)
			for i := range bv.NumPreds() {
				predEdges[pi] = (uint64(bv.Pred(i)) << 32) | bLo
				pi++
			}
		}
		slices.Sort(succEdges)
		slices.Sort(predEdges)
		if !slices.Equal(succEdges, predEdges) {
			return nil, verifyCFGEdgesSlow(f, nBlocks)
		}
	}

	// 2. Verify value placement, uniqueness, and Phi prefix ordering.
	// defLoc[v] == 0 means unplaced; otherwise (BlockID << 32) | uint64(pos + 1).
	nValues := f.NumValues()
	defLoc := make([]uint64, nValues)
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := f.BlockView(b)
		bHi := uint64(b) << 32
		seenNonPhi := false
		for pos := range bv.NumValues() {
			v := bv.ValueID(pos)
			if v == NoValue || uint64(v) >= uint64(nValues) {
				return nil, fmt.Errorf("ssa: %s instruction %d has invalid ValueID %s", b, pos, v)
			}
			if prev := defLoc[v]; prev != 0 {
				return nil, fmt.Errorf("ssa: %s defined in multiple locations (%s and %s)", v, BlockID(prev>>32), b)
			}
			if gotB := f.ValueBlock(v); gotB != b {
				return nil, fmt.Errorf("ssa: %s in %s reports ValueBlock %s", v, b, gotB)
			}
			if f.IsPhi(v) {
				if seenNonPhi {
					return nil, fmt.Errorf("ssa: Phi %s in %s appears after non-Phi instruction", v, b)
				}
			} else {
				seenNonPhi = true
			}
			defLoc[v] = bHi | uint64(pos+1)
		}
	}

	checkDefAvailable := func(defVal ValueID, useBlk BlockID, usePos int, useVal ValueID, useKind uint8, useIdx int) error {
		if defVal == NoValue || uint64(defVal) >= uint64(nValues) {
			return formatVerifyDefErr("references invalid ValueID", defVal, NoBlock, useBlk, useVal, useKind, useIdx)
		}
		loc := defLoc[defVal]
		if loc == 0 {
			return formatVerifyDefErr("references unplaced", defVal, NoBlock, useBlk, useVal, useKind, useIdx)
		}
		db := BlockID(loc >> 32)
		if db == useBlk {
			if int(uint32(loc)-1) >= usePos {
				return formatVerifyDefErr("uses before def", defVal, db, useBlk, useVal, useKind, useIdx)
			}
			return nil
		}
		if d != nil && !d.Dominates(db, useBlk) {
			return formatVerifyDefErr("does not dominate", defVal, db, useBlk, useVal, useKind, useIdx)
		}
		return nil
	}

	// 3. Check all reachable uses, including placement and Phi shape.
	// Without a dominator tree, a single graph walk suffices to find
	// exactly the same reachable blocks, in no particular order.
	var blocks []BlockID
	if d != nil {
		blocks = d.rpo
	} else {
		seen := make([]bool, nBlocks)
		seen[entry] = true
		blocks = append(make([]BlockID, 0, nBlocks), entry)
		for next := 0; next < len(blocks); next++ {
			bv := f.BlockView(blocks[next])
			for i := range bv.NumSuccs() {
				if s := bv.Succ(i); !seen[s] {
					seen[s] = true
					blocks = append(blocks, s)
				}
			}
		}
	}
	for _, b := range blocks {
		bv := f.BlockView(b)
		nInst := bv.NumValues()
		for pos := range nInst {
			v := bv.ValueID(pos)
			if f.IsPhi(v) {
				nPreds := bv.NumPreds()
				if nPreds == 0 {
					return nil, fmt.Errorf("ssa: Phi %s in %s with 0 predecessors", v, b)
				}
				if f.NumValueArgs(v) != nPreds {
					return nil, fmt.Errorf("ssa: Phi %s in %s has %d args, want %d (NumPreds)", v, b, f.NumValueArgs(v), nPreds)
				}
				if mem := f.ValueMem(v); mem != NoValue {
					return nil, fmt.Errorf("ssa: Phi %s in %s must not carry separate ValueMem %s", v, b, mem)
				}
				for k := range nPreds {
					pred := bv.Pred(k)
					arg := f.ValueArg(v, k)
					if arg == NoValue || uint64(arg) >= uint64(nValues) {
						return nil, fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s has invalid arg %s", v, b, k, pred, arg)
					}
					loc := defLoc[arg]
					if loc == 0 {
						return nil, fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s references unplaced %s", v, b, k, pred, arg)
					}
					db := BlockID(loc >> 32)
					if d != nil && d.rpoIndex[pred] >= 0 && !d.Dominates(db, pred) {
						return nil, fmt.Errorf("ssa: Phi %s in %s pred[%d]=%s uses %s from %s which does not dominate %s",
							v, b, k, pred, arg, db, pred)
					}
				}
				continue
			}

			nArgs := f.NumValueArgs(v)
			for k := range nArgs {
				if err := checkDefAvailable(f.ValueArg(v, k), b, pos, v, verifyUseArg, k); err != nil {
					return nil, err
				}
			}
			if mem := f.ValueMem(v); mem != NoValue {
				if err := checkDefAvailable(mem, b, pos, v, verifyUseMem, 0); err != nil {
					return nil, err
				}
			}
		}

		nCtrls := bv.NumControls()
		for k := range nCtrls {
			if err := checkDefAvailable(bv.Control(k), b, nInst, NoValue, verifyUseControl, k); err != nil {
				return nil, err
			}
		}
	}

	return blocks, nil
}

func formatVerifyDefErr(reason string, defVal ValueID, defBlk, useBlk BlockID, useVal ValueID, useKind uint8, useIdx int) error {
	var ctx string
	switch useKind {
	case verifyUseArg:
		ctx = fmt.Sprintf("%s arg[%d] in %s", useVal, useIdx, useBlk)
	case verifyUseMem:
		ctx = fmt.Sprintf("%s mem in %s", useVal, useBlk)
	default:
		ctx = fmt.Sprintf("%s control[%d]", useBlk, useIdx)
	}
	switch reason {
	case "references invalid ValueID":
		return fmt.Errorf("ssa: %s references invalid ValueID %s", ctx, defVal)
	case "references unplaced":
		return fmt.Errorf("ssa: %s references unplaced %s", ctx, defVal)
	case "uses before def":
		return fmt.Errorf("ssa: %s uses %s before its definition in %s", ctx, defVal, useBlk)
	default:
		return fmt.Errorf("ssa: %s uses %s defined in %s which does not dominate %s", ctx, defVal, defBlk, useBlk)
	}
}

func verifyCFGEdgesSlow(f FuncView, nBlocks int) error {
	type edgePair struct{ from, to BlockID }
	succCount := make(map[edgePair]int)
	predCount := make(map[edgePair]int)
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := f.BlockView(b)
		for i := range bv.NumSuccs() {
			succCount[edgePair{b, bv.Succ(i)}]++
		}
		for i := range bv.NumPreds() {
			predCount[edgePair{bv.Pred(i), b}]++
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
	return fmt.Errorf("ssa: CFG edge multiset mismatch")
}
