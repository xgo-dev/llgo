package coro

import (
	"slices"

	"github.com/xgo-dev/llvm"
)

type liveBlock struct {
	preds, succs []llvm.BasicBlock
	queued       bool
	def          map[llvm.Value]bool
	phiUse       map[llvm.BasicBlock][]llvm.Value // Indexed by incoming predecessor.

	// Keep IN in discovery order for deterministic PHI emission.
	in      []llvm.Value
	present map[llvm.Value]bool
}

func (b *liveBlock) addInput(v llvm.Value) {
	if b.def[v] || b.present[v] {
		return
	}
	b.present[v] = true
	b.in = append(b.in, v)
}

type liveness map[llvm.BasicBlock]*liveBlock

// analyzeLiveness computes the local SSA values needed on entry to each
// block reachable from a site. In the backward recurrence (SSA Book §9.2),
// dp[k][B] is IN[B] after k rounds. A PHI defines its result in B and
// reads each operand on the corresponding incoming edge.
//
//	dp[0][B]   = USE[B]
//	OUT[k][B]  = ⋃ { dp[k][S] ∪ PhiUse[B,S] | S ∈ succ(B) }
//	dp[k+1][B] = USE[B] ∪ (OUT[k][B] − DEF[B])
//
// USE[B] contains ordinary operands read before a local definition.
// DEF[B] contains all results defined in B. An exit has empty OUT.
//
//	B(park) ─┐
//	         ├─> K -> D: use(%x)
//	C(park) ─┘
//
// IN[D] = {%x}, so OUT[K] = {%x}. Both sites reuse IN[K] = {%x}.
func analyzeLiveness(sites ...llvm.BasicBlock) liveness {
	// 1. Share one table across sites. In the CFG above, discovering K
	// from both B and C records both predecessors but scans K's IR once.
	dp := make(liveness)
	var work []llvm.BasicBlock
	discover := func(bb llvm.BasicBlock) *liveBlock {
		if block := dp[bb]; block != nil {
			return block
		}
		block := &liveBlock{
			queued:  true,
			def:     make(map[llvm.Value]bool),
			present: make(map[llvm.Value]bool),
		}
		dp[bb] = block
		work = append(work, bb)
		return block
	}

	// 2. Seed IN with USE during the scan. Record PHI inputs even when
	// the predecessor lies outside the region starting at the site.
	//
	//	H: %x -> B: %p = phi [%x, H], [%y, A] -> use(%p, %z)
	//	A: %y -> B
	//
	// DEF[B] includes %p, USE[B] = {%z}, PhiUse[H,B] = {%x}.
	for _, site := range sites {
		discover(site)
	}
	for i := 0; i < len(work); i++ {
		bb := work[i]
		block := dp[bb]
		term := bb.LastInstruction()
		for j := range term.SuccessorsCount() {
			succ := term.Successor(j)
			block.succs = append(block.succs, succ)
			next := discover(succ)
			next.preds = append(next.preds, bb)
		}
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			isPhi := inst.InstructionOpcode() == llvm.PHI
			for j := range inst.OperandsCount() {
				v := inst.Operand(j)
				if v.IsAInstruction().IsNil() && v.IsAArgument().IsNil() {
					continue
				}
				if !isPhi {
					block.addInput(v)
					continue
				}
				if block.phiUse == nil {
					block.phiUse = make(map[llvm.BasicBlock][]llvm.Value)
				}
				pred := inst.IncomingBlock(j)
				block.phiUse[pred] = append(block.phiUse[pred], v)
			}
			if inst.Type().TypeKind() != llvm.VoidTypeKind {
				block.def[inst] = true
			}
		}
	}

	// 3. Keep one IN per block. Fixed USE and DEF make IN grow monotonically,
	// so each edge can use the latest IN[S]. Filtering DEF[B] in addInput
	// distributes the subtraction over the union and saves the OUT[B] set.
	//
	//	B -> S: IN[B] ← IN[B] ∪ ((IN[S] ∪ PhiUse[B,S]) − DEF[B])
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		block := dp[bb]
		block.queued = false
		before := len(block.in)
		for _, succ := range block.succs {
			next := dp[succ]
			for _, v := range next.in {
				block.addInput(v)
			}
			for _, v := range next.phiUse[bb] {
				block.addInput(v)
			}
		}

		// 4. Every block starts queued, including loops with no exit.
		// Revisit predecessors only when IN[B] grows. A pending visit
		// already covers all changes since the last one.
		//
		//	C -> B -> D: return %x
		//	^    |
		//	+----+
		//
		// If C ran first, adding %x to IN[B] schedules C again. Each
		// (block, value) enters IN at most once, so the worklist drains.
		if len(block.in) == before {
			continue
		}
		for _, pred := range block.preds {
			if !dp[pred].queued {
				dp[pred].queued = true
				work = append(work, pred)
			}
		}
	}
	return dp
}

// onEdge returns IN[to] ∪ PhiUse[from,to] after convergence. Each edge
// owns its slice because the caller remaps replaced PHIs in place.
//
//	H --case 1,7--> B: phi [%x, H], [%x, H], [%y, A]
//	A ------------> B
//
// With IN[B] = {%z}, both H edges need {%z, %x} and A needs {%z, %y}.
func (dp liveness) onEdge(from, to llvm.BasicBlock) []llvm.Value {
	block := dp[to]
	values := slices.Clone(block.in)
	seen := make(map[llvm.Value]bool)
	for _, v := range block.phiUse[from] {
		if block.present[v] || seen[v] {
			continue
		}
		seen[v] = true
		values = append(values, v)
	}
	return values
}

// A single defer edge init -> unwind only needs the region rooted at unwind.
func liveOnEdge(from, to llvm.BasicBlock) []llvm.Value {
	return analyzeLiveness(to).onEdge(from, to)
}
