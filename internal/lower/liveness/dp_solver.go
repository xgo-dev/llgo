package liveness

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	flagSafepoint uint8 = 1 << 0
	flagKeepAlive uint8 = 1 << 1
)

type tarjanFrame struct {
	u    int32
	succ int32
}

// runTarjanSCC decomposes the entire CFG of f (including unreachable blocks)
// into strongly connected components and invokes onSCC for each component in
// exact reverse topological order of the condensation DAG.
//
// When onSCC(members, sccID, nodeSCC) is called:
//   - Every w in members has nodeSCC[w] == sccID.
//   - Every successor s of every w in members is either internal
//     (nodeSCC[s] == sccID) or belongs to an already-processed SCC
//     (0 < nodeSCC[s] < sccID).
//   - members is ordered in exact DFS postorder (reverse RPO) with the SCC root
//     at members[len(members)-1], so iterating members forward (0..len-1) aligns
//     with backward dataflow propagation.
func runTarjanSCC(f *lir.Func, onSCC func(members []int32, sccID int32, nodeSCC []int32)) {
	nBlocks := f.NumBlocks()
	var (
		idxArr, lowArr, sccArr, tStackArr, postArr [32]int32
		dfsArr                                     [32]tarjanFrame
		index, low, nodeSCC, tStack, postStack     []int32
		dfs                                        []tarjanFrame
	)
	if nBlocks <= 32 {
		index = idxArr[:nBlocks]
		low = lowArr[:nBlocks]
		nodeSCC = sccArr[:nBlocks]
		tStack = tStackArr[:0]
		postStack = postArr[:0]
		dfs = dfsArr[:0]
	} else {
		slab := make([]int32, 5*nBlocks)
		index = slab[0:nBlocks]
		low = slab[nBlocks : 2*nBlocks]
		nodeSCC = slab[2*nBlocks : 3*nBlocks]
		tStack = slab[3*nBlocks : 3*nBlocks : 4*nBlocks]
		postStack = slab[4*nBlocks : 4*nBlocks : 5*nBlocks]
		dfs = make([]tarjanFrame, 0, min(nBlocks, 64))
	}

	var timer, sccID int32
	for start := int32(0); start < int32(nBlocks); start++ {
		if index[start] != 0 {
			continue
		}
		timer++
		index[start] = timer
		low[start] = timer
		tStack = append(tStack, start)
		dfs = append(dfs, tarjanFrame{u: start, succ: 0})

		for len(dfs) > 0 {
			top := &dfs[len(dfs)-1]
			u := top.u
			b := f.Block(ssa.BlockID(u))
			if int(top.succ) < b.NumSuccs() {
				w := int32(b.Succ(int(top.succ)))
				top.succ++
				if index[w] == 0 {
					timer++
					index[w] = timer
					low[w] = timer
					tStack = append(tStack, w)
					dfs = append(dfs, tarjanFrame{u: w, succ: 0})
				} else if nodeSCC[w] == 0 && index[w] < low[u] {
					low[u] = index[w]
				}
				continue
			}

			dfs = dfs[:len(dfs)-1]
			postStack = append(postStack, u)
			if len(dfs) > 0 {
				parent := dfs[len(dfs)-1].u
				if low[u] < low[parent] {
					low[parent] = low[u]
				}
			}
			if low[u] == index[u] {
				sccID++
				k := len(tStack) - 1
				for {
					w := tStack[k]
					nodeSCC[w] = sccID
					if w == u {
						break
					}
					k--
				}
				m := len(tStack) - k
				tStack = tStack[:k]
				pStart := len(postStack) - m
				members := postStack[pStart:]
				postStack = postStack[:pStart]
				onSCC(members, sccID, nodeSCC)
			}
		}
	}
}

// blockBits64 packs all per-block 64-root bitsets into 40 bytes (one L1 cache line).
type blockBits64 struct {
	phiOut  uint64
	use     uint64
	def     uint64
	liveIn  uint64
	liveOut uint64
}

// solveLiveness64 computes exact per-block liveIn and liveOut for functions
// with <= 64 canonical GC roots using single-pass reverse-topological DP on
// DAG regions, closed-form single-step DP on self-loops, and SCC-local FIFO
// worklist fixpoint strictly inside multi-block cyclic SCCs.
func solveLiveness64(
	f *lir.Func,
	in RootInput,
	rootIDs []ssa.ValueID,
	valRootIdx []int32,
	valFlags []uint8,
	st []blockBits64,
) {
	nBlocks := f.NumBlocks()
	isForwardDAG := true

	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		if isForwardDAG {
			for si := range b.NumSuccs() {
				if int(b.Succ(si)) <= bi {
					isForwardDAG = false
					break
				}
			}
		}
		nPreds := b.NumPreds()
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if f.ValOp(vid) != lir.OpPhi {
				break
			}
			for k := range nPreds {
				if r := valRootIdx[f.ValueArg(vid, k)]; r >= 0 {
					st[b.Pred(k)].phiOut |= uint64(1) << uint(r)
				}
			}
		}

		var use, def uint64
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				use |= uint64(1) << uint(r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			if f.ValOp(vid) == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					bit := uint64(1) << uint(r)
					use &^= bit
					def |= bit
				}
				continue
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				bit := uint64(1) << uint(r)
				use &^= bit
				def |= bit
			}
			for ai := range f.NumValueArgs(vid) {
				if r := valRootIdx[f.ValueArg(vid, ai)]; r >= 0 {
					use |= uint64(1) << uint(r)
				}
			}
			if valFlags[vid]&flagKeepAlive != 0 {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						use |= uint64(1) << uint(r)
					}
				}
			}
		}
		st[bi].use = use
		st[bi].def = def
	}

	if isForwardDAG {
		for bi := nBlocks - 1; bi >= 0; bi-- {
			b := f.Block(ssa.BlockID(bi))
			out := st[bi].phiOut
			for si := range b.NumSuccs() {
				out |= st[b.Succ(si)].liveIn
			}
			st[bi].liveOut = out
			st[bi].liveIn = st[bi].use | (out &^ st[bi].def)
		}
		return
	}

	var (
		posArr, wlArr [32]int32
		inWLArr       [32]bool
		posInSCC, wl  []int32
		inWL          []bool
	)
	ensureWL := func(size int) {
		if posInSCC == nil {
			if nBlocks <= 32 {
				posInSCC = posArr[:nBlocks]
				inWL = inWLArr[:nBlocks]
				wl = wlArr[:32]
			} else {
				posInSCC = make([]int32, nBlocks)
				inWL = make([]bool, nBlocks)
			}
		}
		if len(wl) < size {
			wl = make([]int32, size)
		}
	}

	runTarjanSCC(f, func(members []int32, sccID int32, nodeSCC []int32) {
		if len(members) == 1 {
			bi := members[0]
			b := f.Block(ssa.BlockID(bi))
			out := st[bi].phiOut
			hasSelf := false
			for si := range b.NumSuccs() {
				s := int32(b.Succ(si))
				if s == bi {
					hasSelf = true
				} else {
					out |= st[s].liveIn
				}
			}
			inBits := st[bi].use | (out &^ st[bi].def)
			if hasSelf {
				out |= inBits
			}
			st[bi].liveOut = out
			st[bi].liveIn = inBits
			return
		}

		m := len(members)
		ensureWL(m)
		for i, bi := range members {
			posInSCC[bi] = int32(i)
		}

		head, tail, count := 0, 0, 0
		enqueue := func(p int32) {
			if !inWL[p] {
				inWL[p] = true
				wl[tail] = p
				tail++
				if tail == m {
					tail = 0
				}
				count++
			}
		}

		// Pass 1: exact DFS postorder (reverse RPO) inside SCC folds external
		// boundaries and phiOut; only back-edge predecessors already evaluated
		// (posInSCC[p] <= i) need re-checking via the worklist.
		for i := range m {
			bi := members[i]
			b := f.Block(ssa.BlockID(bi))
			out := st[bi].phiOut
			for si := range b.NumSuccs() {
				out |= st[b.Succ(si)].liveIn
			}
			inBits := st[bi].use | (out &^ st[bi].def)
			st[bi].liveOut = out
			st[bi].liveIn = inBits
			if inBits != 0 {
				for pi := range b.NumPreds() {
					p := int32(b.Pred(pi))
					if nodeSCC[p] == sccID && posInSCC[p] <= int32(i) {
						enqueue(p)
					}
				}
			}
		}

		// Pass 2+: SCC-local FIFO worklist propagates only changed liveIn bits.
		for count > 0 {
			bi := wl[head]
			head++
			if head == m {
				head = 0
			}
			count--
			inWL[bi] = false

			b := f.Block(ssa.BlockID(bi))
			out := st[bi].liveOut
			for si := range b.NumSuccs() {
				out |= st[b.Succ(si)].liveIn
			}
			if out != st[bi].liveOut {
				st[bi].liveOut = out
				newIn := st[bi].liveIn | (out &^ st[bi].def)
				if newIn != st[bi].liveIn {
					st[bi].liveIn = newIn
					for pi := range b.NumPreds() {
						p := int32(b.Pred(pi))
						if nodeSCC[p] == sccID {
							enqueue(p)
						}
					}
				}
			}
		}
	})
}

// multiWordLiveness holds compact sparse transfer tables and lazy-empty flat
// uint64 liveIn rows for functions with > 64 canonical GC roots.
type multiWordLiveness struct {
	words64     int
	phiOff      []int32
	phiRoots    []int32
	liveInOff   []int32 // offset into liveInArena (multiple of words64), or -1 if empty
	liveInArena []uint64
}

func (m *multiWordLiveness) computeLiveOut(f *lir.Func, bi int, dst []uint64) bool {
	b := f.Block(ssa.BlockID(bi))
	hasBits := false
	w := m.words64
	for si := range b.NumSuccs() {
		if off := m.liveInOff[b.Succ(si)]; off >= 0 {
			src := m.liveInArena[off : int(off)+w]
			if !hasBits {
				copy(dst, src)
				hasBits = true
			} else {
				orWords64(dst, src)
			}
		}
	}
	if phiStart, phiEnd := m.phiOff[bi], m.phiOff[bi+1]; phiStart < phiEnd {
		if !hasBits {
			clear(dst)
			hasBits = true
		}
		for _, r := range m.phiRoots[phiStart:phiEnd] {
			dst[uint32(r)>>6] |= uint64(1) << (uint32(r) & 63)
		}
	}
	return hasBits
}

func solveLivenessMulti(
	f *lir.Func,
	in RootInput,
	rootIDs []ssa.ValueID,
	valRootIdx []int32,
	valFlags []uint8,
) multiWordLiveness {
	nBlocks := f.NumBlocks()
	numRoots := len(rootIDs)
	words64 := (numRoots + 63) / 64

	// 1. Build sparse CSR phiOut[bi] in two linear passes over Phi instructions.
	phiOff := make([]int32, nBlocks+1)
	totalPhi := 0
	isForwardDAG := true
	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		if isForwardDAG {
			for si := range b.NumSuccs() {
				if int(b.Succ(si)) <= bi {
					isForwardDAG = false
					break
				}
			}
		}
		nPreds := b.NumPreds()
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if f.ValOp(vid) != lir.OpPhi {
				break
			}
			for k := range nPreds {
				if valRootIdx[f.ValueArg(vid, k)] >= 0 {
					phiOff[int(b.Pred(k))+1]++
					totalPhi++
				}
			}
		}
	}
	for bi := 1; bi <= nBlocks; bi++ {
		phiOff[bi] += phiOff[bi-1]
	}
	var phiRoots []int32
	if totalPhi > 0 {
		phiRoots = make([]int32, totalPhi)
		phiWrite := make([]int32, nBlocks)
		copy(phiWrite, phiOff[:nBlocks])
		for bi := range nBlocks {
			b := f.Block(ssa.BlockID(bi))
			nPreds := b.NumPreds()
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if f.ValOp(vid) != lir.OpPhi {
					break
				}
				for k := range nPreds {
					if r := valRootIdx[f.ValueArg(vid, k)]; r >= 0 {
						pred := b.Pred(k)
						phiRoots[phiWrite[pred]] = r
						phiWrite[pred]++
					}
				}
			}
		}
	}

	// 2. Build sparse deduplicated CSR blockUse[bi] and blockDef[bi] in one
	//    forward scan using generation stamps (zero per-block bitvec allocs).
	useOff := make([]int32, nBlocks+1)
	defOff := make([]int32, nBlocks+1)
	useRoots := make([]int32, 0, min(numRoots*2, nBlocks*4+16))
	defRoots := make([]int32, 0, numRoots)
	stamps := make([]int32, 2*numRoots)
	defStamp := stamps[:numRoots]
	useStamp := stamps[numRoots:]

	for bi := range nBlocks {
		stamp := int32(bi + 1)
		b := f.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			if f.ValOp(vid) == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					if defStamp[r] != stamp {
						defStamp[r] = stamp
						defRoots = append(defRoots, r)
					}
				}
				continue
			}
			for ai := range f.NumValueArgs(vid) {
				if r := valRootIdx[f.ValueArg(vid, ai)]; r >= 0 && defStamp[r] != stamp && useStamp[r] != stamp {
					useStamp[r] = stamp
					useRoots = append(useRoots, r)
				}
			}
			if valFlags[vid]&flagKeepAlive != 0 {
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 && defStamp[r] != stamp && useStamp[r] != stamp {
						useStamp[r] = stamp
						useRoots = append(useRoots, r)
					}
				}
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				if defStamp[r] != stamp {
					defStamp[r] = stamp
					defRoots = append(defRoots, r)
				}
			}
		}
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 && defStamp[r] != stamp && useStamp[r] != stamp {
				useStamp[r] = stamp
				useRoots = append(useRoots, r)
			}
		}
		useOff[bi+1] = int32(len(useRoots))
		defOff[bi+1] = int32(len(defRoots))
	}

	// 3. Solve exact liveIn via lazy-empty flat uint64 arena.
	liveInOff := make([]int32, nBlocks)
	for i := range liveInOff {
		liveInOff[i] = -1
	}
	ml := multiWordLiveness{
		words64:   words64,
		phiOff:    phiOff,
		phiRoots:  phiRoots,
		liveInOff: liveInOff,
	}

	buf := make([]uint64, words64)
	storeFreshLiveIn := func(bi int, hasBits bool) bool {
		if !hasBits || !hasAnyBit64(buf) {
			return false
		}
		if ml.liveInArena == nil {
			initWords := min(nBlocks*words64, max(words64*64, 65536))
			ml.liveInArena = make([]uint64, 0, initWords)
		}
		off := int32(len(ml.liveInArena))
		ml.liveInArena = append(ml.liveInArena, buf...)
		ml.liveInOff[bi] = off
		return true
	}

	evalInitialBlock := func(bi int) bool {
		hasBits := ml.computeLiveOut(f, bi, buf)
		if hasBits {
			for _, r := range defRoots[defOff[bi]:defOff[bi+1]] {
				buf[uint32(r)>>6] &^= uint64(1) << (uint32(r) & 63)
			}
		}
		if u0, u1 := useOff[bi], useOff[bi+1]; u0 < u1 {
			if !hasBits {
				clear(buf)
				hasBits = true
			}
			for _, r := range useRoots[u0:u1] {
				buf[uint32(r)>>6] |= uint64(1) << (uint32(r) & 63)
			}
		}
		return storeFreshLiveIn(bi, hasBits)
	}

	if isForwardDAG {
		for bi := nBlocks - 1; bi >= 0; bi-- {
			evalInitialBlock(bi)
		}
		return ml
	}

	var posInSCC, wl []int32
	var inWL []bool
	ensureWL := func(size int) {
		if posInSCC == nil {
			posInSCC = make([]int32, nBlocks)
			inWL = make([]bool, nBlocks)
		}
		if len(wl) < size {
			wl = make([]int32, size)
		}
	}

	runTarjanSCC(f, func(members []int32, sccID int32, nodeSCC []int32) {
		if len(members) == 1 {
			// Handles both acyclic single-block SCCs and self-loops in one closed-form step:
			// liveInOff[bi] is -1 during evalInitialBlock, so self-edge contributes 0,
			// yielding liveIn[bi] = use[bi] | (E[bi] &^ def[bi]).
			evalInitialBlock(int(members[0]))
			return
		}

		m := len(members)
		ensureWL(m)
		for i, bi := range members {
			posInSCC[bi] = int32(i)
		}

		head, tail, count := 0, 0, 0
		enqueue := func(p int32) {
			if !inWL[p] {
				inWL[p] = true
				wl[tail] = p
				tail++
				if tail == m {
					tail = 0
				}
				count++
			}
		}

		// Pass 1: exact DFS postorder (reverse RPO) inside SCC.
		for i := range m {
			bi := members[i]
			if evalInitialBlock(int(bi)) {
				b := f.Block(ssa.BlockID(bi))
				for pi := range b.NumPreds() {
					p := int32(b.Pred(pi))
					if nodeSCC[p] == sccID && posInSCC[p] <= int32(i) {
						enqueue(p)
					}
				}
			}
		}

		// Pass 2+: SCC-local FIFO worklist propagating only internal SCC edges.
		for count > 0 {
			bi := wl[head]
			head++
			if head == m {
				head = 0
			}
			count--
			inWL[bi] = false

			b := f.Block(ssa.BlockID(bi))
			hasBits := false
			for si := range b.NumSuccs() {
				s := int32(b.Succ(si))
				if nodeSCC[s] != sccID {
					continue
				}
				if off := ml.liveInOff[s]; off >= 0 {
					src := ml.liveInArena[off : int(off)+words64]
					if !hasBits {
						copy(buf, src)
						hasBits = true
					} else {
						orWords64(buf, src)
					}
				}
			}
			if !hasBits {
				continue
			}
			for _, r := range defRoots[defOff[bi]:defOff[bi+1]] {
				buf[uint32(r)>>6] &^= uint64(1) << (uint32(r) & 63)
			}

			var changed bool
			if off := ml.liveInOff[bi]; off >= 0 {
				changed = orIntoChanged64(ml.liveInArena[off:int(off)+words64], buf)
			} else {
				changed = storeFreshLiveIn(int(bi), true)
			}
			if changed {
				for pi := range b.NumPreds() {
					p := int32(b.Pred(pi))
					if nodeSCC[p] == sccID {
						enqueue(p)
					}
				}
			}
		}
	})

	return ml
}

func orWords64(dst, src []uint64) {
	n := len(dst)
	if n == 0 {
		return
	}
	_ = dst[n-1]
	_ = src[n-1]
	i := 0
	for ; i+3 < n; i += 4 {
		dst[i] |= src[i]
		dst[i+1] |= src[i+1]
		dst[i+2] |= src[i+2]
		dst[i+3] |= src[i+3]
	}
	for ; i < n; i++ {
		dst[i] |= src[i]
	}
}

func orIntoChanged64(dst, src []uint64) bool {
	n := len(dst)
	if n == 0 {
		return false
	}
	_ = dst[n-1]
	_ = src[n-1]
	var diff uint64
	i := 0
	for ; i+3 < n; i += 4 {
		d0, d1, d2, d3 := dst[i], dst[i+1], dst[i+2], dst[i+3]
		n0, n1, n2, n3 := d0|src[i], d1|src[i+1], d2|src[i+2], d3|src[i+3]
		dst[i], dst[i+1], dst[i+2], dst[i+3] = n0, n1, n2, n3
		diff |= (n0 ^ d0) | (n1 ^ d1) | (n2 ^ d2) | (n3 ^ d3)
	}
	for ; i < n; i++ {
		d := dst[i]
		nv := d | src[i]
		dst[i] = nv
		diff |= nv ^ d
	}
	return diff != 0
}

func hasAnyBit64(words []uint64) bool {
	var acc uint64
	n := len(words)
	i := 0
	for ; i+3 < n; i += 4 {
		acc |= words[i] | words[i+1] | words[i+2] | words[i+3]
	}
	for ; i < n; i++ {
		acc |= words[i]
	}
	return acc != 0
}
