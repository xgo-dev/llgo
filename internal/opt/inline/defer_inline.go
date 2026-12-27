package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	maxInlinedDeferPushes = 64
	deferOpInlineCost     = 5
)

// computeLocalDeferInlineCost computes an intra-package inline cost for a
// defer-bearing function fn when every reachable OpDeferPush in fn is:
//  1. Acyclic (cannot reach itself in fn's CFG, so open-coded stack defer
//     lowering applies rather than dynamic list allocation);
//  2. Strictly drained by OpDeferRun before every reachable BlockRet (so
//     inlining into a defer-free caller leaves zero active defers upon return);
//  3. Targeting a statically known intra-package defined function containing no
//     OpRecover (so inlining cannot alter Go's direct-defer recover() frame
//     depth or cause a callee recover() to prematurely return from the caller).
//
// Returns -1 if fn is ineligible for defer-bearing intra-package inlining.
func computeLocalDeferInlineCost(pkg *goir.Package, fn goir.Func) int32 {
	if pkg == nil || !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasDefer) {
		return -1
	}
	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return -1
	}
	liveBlks := goir.ConstReachableBlocks(fn)
	coldBlks := goir.ColdPanicBlocks(fn, liveBlks)
	if len(coldBlks) > 0 && coldBlks[0] {
		return -1
	}

	isRuntimeNoSplit := fn.IsNoSplit() && fn.SkipCrossPkgInline()
	var cost int32
	hasRet := false
	deferCount := 0
	var pushBlks []ssa.BlockID

	for idx, bid := range rpo {
		if !liveBlks[bid] {
			continue
		}
		b := fn.Block(bid)
		if b.Kind() == goir.BlockRet {
			hasRet = true
		}
		isCold := coldBlks[bid]
		if !isCold && idx > 0 {
			cost += 2
		}
		blkHasPush := false
		for vi := range b.NumValues() {
			v := b.Value(vi)
			op := v.Op()
			var c int32
			switch op {
			case goir.OpDeferPush:
				deferCount++
				if deferCount > maxInlinedDeferPushes {
					return -1
				}
				if !deferPushTargetSafeToInline(pkg, v) {
					return -1
				}
				blkHasPush = true
				c = deferOpInlineCost
			case goir.OpDeferRun:
				c = deferOpInlineCost
			default:
				c = goir.OpInlineCost(op)
				if c < 0 {
					return -1
				}
			}
			if isCold && op != goir.OpGoSpawn && op != goir.OpChanSelect {
				continue
			}
			switch op {
			case goir.OpNilCheck:
				if v.HasFlag(goir.FlagNonNil) || isRuntimeNoSplit {
					c = 0
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if v.HasFlag(goir.FlagInBounds) || isRuntimeNoSplit {
					c = 0
				}
			case goir.OpCall:
				sym := v.SymName()
				if sym == "internal/abi.NoEscape" {
					c = 0
				} else if rtcontract.HasHardwareIntrinsic(sym, nil) {
					c = 1
				}
			}
			cost += c
		}
		if blkHasPush {
			pushBlks = append(pushBlks, bid)
		}
	}
	if !hasRet || deferCount == 0 {
		return -1
	}
	if !deferPushesAcyclicAndDrained(fn, liveBlks, pushBlks) {
		return -1
	}
	return cost
}

func deferPushTargetSafeToInline(pkg *goir.Package, v goir.Value) bool {
	sym := v.SymName()
	if sym == "" {
		return false
	}
	callee := pkg.Func(sym)
	if !callee.Valid() || !callee.IsDefined() || callee.HasUintptrEscapes() {
		return false
	}
	return !funcHasRecoverOp(callee)
}

func funcHasRecoverOp(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpRecover {
				return true
			}
		}
	}
	return false
}

// deferPushesAcyclicAndDrained verifies two properties over liveBlks:
//  1. No block containing OpDeferPush can reach itself (acyclic open-coded defer).
//  2. Every reachable path from any OpDeferPush to a BlockRet executes OpDeferRun
//     after the last OpDeferPush along that path (zero active defers on return).
func deferPushesAcyclicAndDrained(fn goir.Func, liveBlks []bool, pushBlks []ssa.BlockID) bool {
	nBlocks := fn.NumBlocks()
	visited := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, 16)

	// 1. Verify no OpDeferPush block lies in a CFG cycle.
	for _, start := range pushBlks {
		clear(visited)
		queue = queue[:0]
		sb := fn.Block(start)
		for si := range sb.NumSuccs() {
			succ := sb.Succ(si)
			if succ == start {
				return false
			}
			if int(succ) >= 0 && int(succ) < nBlocks && liveBlks[succ] && !visited[succ] {
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
		for head := 0; head < len(queue); head++ {
			cur := fn.Block(queue[head])
			for si := range cur.NumSuccs() {
				succ := cur.Succ(si)
				if succ == start {
					return false
				}
				if int(succ) >= 0 && int(succ) < nBlocks && liveBlks[succ] && !visited[succ] {
					visited[succ] = true
					queue = append(queue, succ)
				}
			}
		}
	}

	// 2. Forward active-defer dataflow: activeIn[b] = true iff some path reaches
	//    entry of b with an undrained OpDeferPush; activeOut[b] = true iff some
	//    path exits b with an undrained OpDeferPush.
	activeIn := make([]bool, nBlocks)
	activeOut := make([]bool, nBlocks)
	blockTransfer := func(bid ssa.BlockID, inActive bool) bool {
		active := inActive
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch b.Value(vi).Op() {
			case goir.OpDeferPush:
				active = true
			case goir.OpDeferRun:
				active = false
			}
		}
		return active
	}

	queue = queue[:0]
	for _, pb := range pushBlks {
		if blockTransfer(pb, false) && !activeOut[pb] {
			activeOut[pb] = true
			queue = append(queue, pb)
		}
	}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		b := fn.Block(bid)
		if b.Kind() == goir.BlockRet {
			return false
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if int(succ) < 0 || int(succ) >= nBlocks || !liveBlks[succ] || activeIn[succ] {
				continue
			}
			activeIn[succ] = true
			if blockTransfer(succ, true) && !activeOut[succ] {
				activeOut[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	for bi := range nBlocks {
		if activeOut[bi] && fn.BlockAt(bi).Kind() == goir.BlockRet {
			return false
		}
	}
	return true
}

// blockInCycle reports whether bid can reach itself along live CFG edges in fn
// (covering both natural loops and irreducible cycles).
func blockInCycle(fn goir.Func, liveBlks []bool, bid ssa.BlockID) bool {
	nBlocks := fn.NumBlocks()
	visited := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, 16)
	sb := fn.Block(bid)
	for si := range sb.NumSuccs() {
		succ := sb.Succ(si)
		if succ == bid {
			return true
		}
		if int(succ) >= 0 && int(succ) < nBlocks && liveBlks[succ] && !visited[succ] {
			visited[succ] = true
			queue = append(queue, succ)
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := fn.Block(queue[head])
		for si := range cur.NumSuccs() {
			succ := cur.Succ(si)
			if succ == bid {
				return true
			}
			if int(succ) >= 0 && int(succ) < nBlocks && liveBlks[succ] && !visited[succ] {
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return false
}
