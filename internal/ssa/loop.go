package ssa

import "slices"

// Loop describes one natural loop in the loop nesting forest
// (mirroring cmd/compile/internal/ssa/loopbce.go).
type Loop struct {
	Header    BlockID
	Preheader BlockID // NoBlock if multiple outside entries or non-dedicated pred
	Latches   []BlockID
	Exits     []BlockID // Blocks inside the loop with at least one successor outside
	Blocks    []BlockID
	Parent    *Loop
	Depth     int
}

func (l *Loop) Contains(b BlockID) bool {
	for _, id := range l.Blocks {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsLatch(b BlockID) bool {
	for _, id := range l.Latches {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsExit(b BlockID) bool {
	for _, id := range l.Exits {
		if id == b {
			return true
		}
	}
	return false
}

type loopRecord struct {
	header    BlockID
	preheader BlockID
	parent    int32 // -1 if top-level
	depth     int32 // 1-based nesting depth
	latchOff  uint32
	latchLen  uint32
	exitOff   uint32
	exitLen   uint32
	blockOff  uint32
	blockLen  uint32
}

// loopTable is an immutable, pointer-free (noscan) CSR representation of a
// function's natural loop nesting forest, cached lazily on DomTree so hot
// read-only loop queries execute in O(1)/O(depth) with zero allocations.
type loopTable struct {
	loops      []loopRecord
	innerLoop  []int32   // per-block innermost natural loop index (-1 if not in any loop)
	allLatches []BlockID // flat backing for all loops' Latches
	allExits   []BlockID // flat backing for all loops' Exits
	allBlocks  []BlockID // flat backing for all loops' Blocks
}

var emptyLoopTable loopTable

// LoopInfo is an immutable, zero-allocation read-only handle over a DomTree's
// cached natural loop nesting forest. Acquire once per function via
// dt.LoopInfo(f) to answer InLoop, LoopDepth, IsLoopHeader, LoopHeader, and
// SameOrOuterLoops queries without cloning maps or slices.
type LoopInfo struct {
	tbl *loopTable
}

// HasLoops reports whether the function contains at least one natural loop.
func (li LoopInfo) HasLoops() bool {
	return li.tbl != nil && len(li.tbl.loops) > 0
}

// NumLoops returns the number of natural loops in RPO header order.
func (li LoopInfo) NumLoops() int {
	if li.tbl == nil {
		return 0
	}
	return len(li.tbl.loops)
}

// InLoop reports whether bid belongs to at least one natural loop.
func (li LoopInfo) InLoop(bid BlockID) bool {
	return li.InnerLoopIndex(bid) >= 0
}

// LoopDepth returns the maximum natural-loop nesting depth of bid (0 if bid is
// not inside any natural loop).
func (li LoopInfo) LoopDepth(bid BlockID) int32 {
	idx := li.InnerLoopIndex(bid)
	if idx < 0 {
		return 0
	}
	return li.tbl.loops[idx].depth
}

// LoopHeader returns the header of the innermost natural loop containing bid,
// or NoBlock if bid is not inside any natural loop.
func (li LoopInfo) LoopHeader(bid BlockID) BlockID {
	idx := li.InnerLoopIndex(bid)
	if idx < 0 {
		return NoBlock
	}
	return li.tbl.loops[idx].header
}

// IsLoopHeader reports whether bid is the header of a natural loop.
// Because a natural loop's header is always strictly dominated by any outer
// enclosing loop header, the innermost loop containing a header h is always
// L(h) itself.
func (li LoopInfo) IsLoopHeader(bid BlockID) bool {
	idx := li.InnerLoopIndex(bid)
	return idx >= 0 && li.tbl.loops[idx].header == bid
}

// HeaderAt returns the header BlockID of natural loop i (ordered by header RPO).
func (li LoopInfo) HeaderAt(i int) BlockID {
	if li.tbl == nil || uint(i) >= uint(len(li.tbl.loops)) {
		return NoBlock
	}
	return li.tbl.loops[i].header
}

// InnerLoopIndex returns the index of the innermost natural loop containing bid,
// or -1 if bid is not inside any natural loop.
func (li LoopInfo) InnerLoopIndex(bid BlockID) int {
	if li.tbl == nil || uint64(bid) >= uint64(len(li.tbl.innerLoop)) {
		return -1
	}
	return int(li.tbl.innerLoop[bid])
}

// ParentIndex returns the parent loop index of loopIdx, or -1 if loopIdx is a
// top-level loop or out of range.
func (li LoopInfo) ParentIndex(loopIdx int) int {
	if li.tbl == nil || uint(loopIdx) >= uint(len(li.tbl.loops)) {
		return -1
	}
	return int(li.tbl.loops[loopIdx].parent)
}

// SameOrOuterLoops reports whether every natural loop containing targetBlk also
// contains srcBlk. Runs in O(nesting depth) with zero allocations.
func (li LoopInfo) SameOrOuterLoops(srcBlk, targetBlk BlockID) bool {
	dstIdx := li.InnerLoopIndex(targetBlk)
	if dstIdx < 0 {
		return true
	}
	srcIdx := li.InnerLoopIndex(srcBlk)
	if srcIdx < 0 {
		return false
	}
	if srcIdx == dstIdx {
		return true
	}
	loops := li.tbl.loops
	dstDepth := loops[dstIdx].depth
	cur := int32(srcIdx)
	for cur >= 0 && loops[cur].depth > dstDepth {
		cur = loops[cur].parent
	}
	return int(cur) == dstIdx
}

// ForEachBlock invokes fn for each BlockID in natural loop loopIdx (sorted
// ascending) until fn returns false, without exposing internal backing slices.
func (li LoopInfo) ForEachBlock(loopIdx int, fn func(BlockID) bool) {
	if li.tbl == nil || uint(loopIdx) >= uint(len(li.tbl.loops)) || fn == nil {
		return
	}
	rec := li.tbl.loops[loopIdx]
	for _, b := range li.tbl.allBlocks[rec.blockOff : rec.blockOff+rec.blockLen] {
		if !fn(b) {
			return
		}
	}
}

// ComputeLoops lazily computes and caches the immutable natural loop table on
// d for f. Safe for concurrent calls on a shared DomTree; computed strictly
// once via sync.Once with a lock-free atomic fast path on subsequent calls.
func (d *DomTree) ComputeLoops(f FuncView) {
	_ = d.ensureLoops(f)
}

// LoopInfo returns a zero-allocation read-only handle over d's cached natural
// loop nesting forest for f, computing it lazily on first access.
func (d *DomTree) LoopInfo(f FuncView) LoopInfo {
	return LoopInfo{tbl: d.ensureLoops(f)}
}

// InLoop reports whether bid belongs to at least one natural loop in d's cached
// loop table (populated by ComputeLoops, LoopInfo, or Loops).
func (d *DomTree) InLoop(bid BlockID) bool {
	if d == nil {
		return false
	}
	return LoopInfo{tbl: d.loopTbl.Load()}.InLoop(bid)
}

// LoopDepth returns the maximum natural-loop nesting depth of bid from d's
// cached loop table (0 if not in any loop or loops have not been computed).
func (d *DomTree) LoopDepth(bid BlockID) int32 {
	if d == nil {
		return 0
	}
	return LoopInfo{tbl: d.loopTbl.Load()}.LoopDepth(bid)
}

// IsLoopHeader reports whether bid is a natural loop header in d's cached loop
// table (populated by ComputeLoops, LoopInfo, or Loops).
func (d *DomTree) IsLoopHeader(bid BlockID) bool {
	if d == nil {
		return false
	}
	return LoopInfo{tbl: d.loopTbl.Load()}.IsLoopHeader(bid)
}

// LoopHeader returns the header of the innermost natural loop containing bid
// from d's cached loop table, or NoBlock if bid is not in any loop.
func (d *DomTree) LoopHeader(bid BlockID) BlockID {
	if d == nil {
		return NoBlock
	}
	return LoopInfo{tbl: d.loopTbl.Load()}.LoopHeader(bid)
}

func (d *DomTree) ensureLoops(f FuncView) *loopTable {
	if d == nil || f == nil || len(d.rpo) == 0 {
		return &emptyLoopTable
	}
	if f.NumBlocks() != len(d.rpoIndex) {
		panic("ssa: Loops FuncView block count mismatches DomTree")
	}
	if tbl := d.loopTbl.Load(); tbl != nil {
		return tbl
	}
	d.loopOnce.Do(func() {
		d.loopTbl.Store(buildLoopTable(d, f))
	})
	return d.loopTbl.Load()
}

func buildLoopTable(d *DomTree, f FuncView) *loopTable {
	n := f.NumBlocks()

	// 1. Collect back-edges u -> h grouped by loop header h without allocating
	//    anything on acyclic CFGs (the common case).
	type hdrLatches struct {
		header  BlockID
		latches []BlockID
	}
	var headerIdx []int32
	var headers []hdrLatches
	for _, u := range d.rpo {
		bv := f.BlockView(u)
		for si := range bv.NumSuccs() {
			h := bv.Succ(si)
			if uint64(h) >= uint64(n) || d.rpoIndex[h] < 0 {
				continue
			}
			if !d.Dominates(h, u) {
				continue
			}
			if headerIdx == nil {
				headerIdx = make([]int32, n)
				for i := range headerIdx {
					headerIdx[i] = -1
				}
			}
			hi := headerIdx[h]
			if hi < 0 {
				hi = int32(len(headers))
				headerIdx[h] = hi
				headers = append(headers, hdrLatches{
					header:  h,
					latches: []BlockID{u},
				})
			} else if !slices.Contains(headers[hi].latches, u) {
				headers[hi].latches = append(headers[hi].latches, u)
			}
		}
	}
	if len(headers) == 0 {
		return &emptyLoopTable
	}

	// Sort headers deterministically by RPO position. Because every enclosing
	// loop header strictly dominates inner loop headers, RPO order guarantees
	// every enclosing loop appears before every loop it encloses.
	slices.SortFunc(headers, func(a, b hdrLatches) int {
		return int(d.rpoIndex[a.header]) - int(d.rpoIndex[b.header])
	})

	// 2. Compute each natural loop body via backward DFS using reusable epoch
	//    markers (zero hash maps) and pack into flat CSR slices.
	tbl := &loopTable{
		loops:     make([]loopRecord, len(headers)),
		innerLoop: make([]int32, n),
	}
	for i := range tbl.innerLoop {
		tbl.innerLoop[i] = -1
	}

	seenMark := make([]uint32, n)
	var epoch uint32
	var stack []BlockID
	var body []BlockID

	for i := range headers {
		h := headers[i].header
		latches := headers[i].latches
		slices.Sort(latches)

		epoch++
		seenMark[h] = epoch
		body = append(body[:0], h)
		stack = stack[:0]
		for _, latch := range latches {
			if seenMark[latch] != epoch {
				seenMark[latch] = epoch
				body = append(body, latch)
				stack = append(stack, latch)
			}
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			cb := f.BlockView(cur)
			for pi := range cb.NumPreds() {
				p := cb.Pred(pi)
				if uint64(p) >= uint64(n) || d.rpoIndex[p] < 0 {
					continue
				}
				if seenMark[p] != epoch {
					seenMark[p] = epoch
					body = append(body, p)
					stack = append(stack, p)
				}
			}
		}
		slices.Sort(body)

		// Dedicated preheader: exactly one reachable predecessor outside the
		// loop, whose only successor is h.
		preheader := NoBlock
		outsideCount := 0
		hb := f.BlockView(h)
		for pi := range hb.NumPreds() {
			p := hb.Pred(pi)
			if uint64(p) >= uint64(n) || d.rpoIndex[p] < 0 || seenMark[p] == epoch {
				continue
			}
			outsideCount++
			preheader = p
		}
		if outsideCount != 1 || f.BlockView(preheader).NumSuccs() != 1 {
			preheader = NoBlock
		}

		// Exits: blocks inside the loop having at least one successor outside.
		exitOff := uint32(len(tbl.allExits))
		for _, b := range body {
			bv := f.BlockView(b)
			for si := range bv.NumSuccs() {
				s := bv.Succ(si)
				if uint64(s) >= uint64(n) || seenMark[s] != epoch {
					tbl.allExits = append(tbl.allExits, b)
					break
				}
			}
		}
		exitLen := uint32(len(tbl.allExits)) - exitOff

		latchOff := uint32(len(tbl.allLatches))
		tbl.allLatches = append(tbl.allLatches, latches...)

		blockOff := uint32(len(tbl.allBlocks))
		tbl.allBlocks = append(tbl.allBlocks, body...)

		// 3. Build nesting tree + innerLoop map in O(|body|): all strictly
		//    enclosing loops have smaller index and already stamped innerLoop[h].
		parent := tbl.innerLoop[h]
		depth := int32(1)
		if parent >= 0 {
			depth = tbl.loops[parent].depth + 1
		}
		tbl.loops[i] = loopRecord{
			header:    h,
			preheader: preheader,
			parent:    parent,
			depth:     depth,
			latchOff:  latchOff,
			latchLen:  uint32(len(latches)),
			exitOff:   exitOff,
			exitLen:   exitLen,
			blockOff:  blockOff,
			blockLen:  uint32(len(body)),
		}
		for _, b := range body {
			tbl.innerLoop[b] = int32(i)
		}
	}

	tbl.allLatches = slices.Clip(tbl.allLatches)
	tbl.allExits = slices.Clip(tbl.allExits)
	tbl.allBlocks = slices.Clip(tbl.allBlocks)
	return tbl
}

// Loops computes the natural loop nesting forest using this dominator tree.
// Each natural loop corresponds to a distinct loop header h reachable from
// f.EntryBlock() that dominates at least one predecessor (back-edge latch u -> h).
// Returned loops are ordered deterministically by header RPO index, with Parent
// pointers and 1-based nesting Depth populated. Each call returns a fresh,
// isolated deep snapshot so mutating returned structs or slices cannot corrupt
// cached loop metadata.
func (d *DomTree) Loops(f FuncView) []*Loop {
	tbl := d.ensureLoops(f)
	if len(tbl.loops) == 0 {
		return nil
	}
	out := make([]*Loop, len(tbl.loops))
	for i := range tbl.loops {
		rec := tbl.loops[i]
		lp := &Loop{
			Header:    rec.header,
			Preheader: rec.preheader,
			Latches:   slices.Clone(tbl.allLatches[rec.latchOff : rec.latchOff+rec.latchLen]),
			Exits:     slices.Clone(tbl.allExits[rec.exitOff : rec.exitOff+rec.exitLen]),
			Blocks:    slices.Clone(tbl.allBlocks[rec.blockOff : rec.blockOff+rec.blockLen]),
			Depth:     int(rec.depth),
		}
		if rec.parent >= 0 {
			lp.Parent = out[rec.parent]
		}
		out[i] = lp
	}
	return out
}
