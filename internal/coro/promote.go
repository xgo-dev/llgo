package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isUncondRematOp(op goir.Op) bool {
	switch op {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr:
		return true
	}
	return false
}

func isCondRematOp(v goir.Value) bool {
	if !v.IsPure() {
		return false
	}
	switch v.Op() {
	case goir.OpFieldAddr, goir.OpPtrAdd,
		goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
		goir.OpStringPtr, goir.OpStringLen,
		goir.OpIfaceData, goir.OpIfaceType,
		goir.OpClosureEnv:
		return v.NumArgs() > 0
	}
	return false
}

func pruneCondRemat(
	fn goir.Func,
	rawLive bitvec.BitVec,
	uncondRemat map[ssa.ValueID]bool,
	isTracked func(ssa.ValueID) bool,
) (spilled []ssa.ValueID, remat []ssa.ValueID) {
	kept := bitvec.New(rawLive.N)
	kept.Copy(rawLive)

	var candidates []ssa.ValueID
	for u := rawLive.Next(0); u >= 0; u = rawLive.Next(u + 1) {
		vid := ssa.ValueID(u)
		if isCondRematOp(fn.Value(vid)) {
			candidates = append(candidates, vid)
		}
	}

	rematSet := make(map[ssa.ValueID]bool)
	// Fixed-point loop over candidates (collected in ascending ValueID order):
	// drop a cond-remat candidate iff every operand is unconditionally
	// rematerializable, already in rematSet, or still in kept. Because the loop
	// iterates until convergence, chains like FieldAddr(FieldAddr(base, 0), 1)
	// resolve regardless of candidate order, and topoSortRemat orders emission.
	changed := true
	for changed {
		changed = false
		for _, vid := range candidates {
			if rematSet[vid] {
				continue
			}
			v := fn.Value(vid)
			allAvail := true
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if uncondRemat[arg] || rematSet[arg] {
					continue
				}
				if !isTracked(arg) || !kept.Get(int32(arg)) {
					allAvail = false
					break
				}
			}
			if allAvail {
				// Any remaining kept value is spilled directly and does not depend
				// on vid for reconstruction; any rematerialized user sees vid in
				// rematSet and topoSortRemat emits vid before it.
				rematSet[vid] = true
				kept.Unset(int32(vid))
				changed = true
			}
		}
	}

	for u := kept.Next(0); u >= 0; u = kept.Next(u + 1) {
		spilled = append(spilled, ssa.ValueID(u))
	}
	// Order remat values topologically so operands are rematerialized before users.
	remat = topoSortRemat(fn, rematSet)
	return spilled, remat
}

func topoSortRemat(fn goir.Func, rematSet map[ssa.ValueID]bool) []ssa.ValueID {
	if len(rematSet) == 0 {
		return nil
	}
	keys := make([]ssa.ValueID, 0, len(rematSet))
	for vid := range rematSet {
		keys = append(keys, vid)
	}
	slices.Sort(keys)

	visited := make(map[ssa.ValueID]bool, len(keys))
	out := make([]ssa.ValueID, 0, len(keys))
	var visit func(vid ssa.ValueID)
	visit = func(vid ssa.ValueID) {
		if visited[vid] {
			return
		}
		visited[vid] = true
		v := fn.Value(vid)
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if rematSet[arg] {
				visit(arg)
			}
		}
		out = append(out, vid)
	}
	for _, k := range keys {
		visit(k)
	}
	return out
}

// findPromotedAllocs identifies native-stack OpAlloc instructions whose address
// can survive across a suspend point (including live-across pointers, self-
// referential structs, loop-crossing allocas, address-escaping stores, and
// pointers passed to suspending calls/defers) so Stage 5 promotes ONLY unsafe
// cross-suspend allocas to OpHeapAlloc before splitting while keeping strictly
// post-suspend and non-cross-suspend locals on the native OS stack.
func findPromotedAllocs(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	loops []*ssa.Loop,
	sites []siteInfo,
	sitesByBlock map[ssa.BlockID][]int,
	rawLive []bitvec.BitVec,
	hasNonDStackAlloc bool,
	facts *ipa.ProgramFacts,
) (map[ssa.ValueID]bool, []ssa.ValueID) {
	// Fast-path O(1) exit when no native-stack OpAlloc exists in fn.
	if !hasNonDStackAlloc {
		return nil, nil
	}

	// Precompute which blocks can reach at least one suspend site.
	siteBlocks := make(map[ssa.BlockID]bool, len(sites))
	siteSet := make(map[ssa.ValueID]bool, len(sites))
	for _, s := range sites {
		siteBlocks[s.block] = true
		siteSet[s.callVal] = true
	}

	// Precompute backward reachability from all suspend-site blocks.
	canReachSiteBlock := make(map[ssa.BlockID]bool, len(rpo))
	var bq []ssa.BlockID
	for sb := range siteBlocks {
		canReachSiteBlock[sb] = true
		bq = append(bq, sb)
	}
	for head := 0; head < len(bq); head++ {
		cur := bq[head]
		b := fn.Block(cur)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if !canReachSiteBlock[p] {
				canReachSiteBlock[p] = true
				bq = append(bq, p)
			}
		}
	}

	// Precompute loops that contain at least one suspend site.
	suspLoopBlocks := make(map[ssa.BlockID]bool)
	for _, L := range loops {
		hasSusp := false
		for _, b := range L.Blocks {
			if siteBlocks[b] {
				hasSusp = true
				break
			}
		}
		if hasSusp {
			for _, b := range L.Blocks {
				suspLoopBlocks[b] = true
			}
		}
	}

	// Build use-list across all reachable blocks for fast derived-pointer tracing.
	users := make(map[ssa.ValueID][]ssa.ValueID)
	retControls := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				users[arg] = append(users[arg], vid)
			}
		}
		if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
			for ci := range b.NumControls() {
				retControls[b.Control(ci)] = true
			}
		}
	}

	// Determine whether a suspend site is reachable AFTER (block, pos) in O(deg).
	canReachSuspendAfter := func(bid ssa.BlockID, pos int) bool {
		// sitesByBlock[bid] is ordered by ascending callPos, so checking the last
		// suspend site in bid suffices in O(1).
		if bs := sitesByBlock[bid]; len(bs) > 0 && sites[bs[len(bs)-1]].callPos > pos {
			return true
		}
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			if canReachSiteBlock[b.Succ(si)] {
				return true
			}
		}
		return false
	}

	promoted := make(map[ssa.ValueID]bool)
	var promotedList []ssa.ValueID

	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpAlloc {
				continue
			}
			// Allocations already routed to Per-G dstack are off the native OS stack.
			if v.UsesDStack() {
				continue
			}

			// Find pointer result ValueID of this OpAlloc.
			ptrID := ssa.NoValue
			if v.Type().IsTuple() {
				for j := pos + 1; j < b.NumValues(); j++ {
					pv := fn.Value(b.ValueID(j))
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid && !pv.IsMemory() {
						ptrID = pv.ID()
						break
					}
				}
			} else if !v.IsMemory() {
				ptrID = vid
			}
			if ptrID == ssa.NoValue {
				continue
			}

			// If no suspend site is reachable after this allocation (and it's not
			// inside a suspending loop), this alloca is strictly post-suspend and
			// completely safe on the native OS stack!
			if !canReachSuspendAfter(bid, pos) && !suspLoopBlocks[bid] {
				continue
			}

			// Compute transitive closure of values derived from ptrID.
			derived := map[ssa.ValueID]bool{ptrID: true}
			work := []ssa.ValueID{ptrID}
			unsafe := false

			for head := 0; head < len(work) && !unsafe; head++ {
				cur := work[head]
				// Check 1: Is cur directly live across any suspend site?
				for si := range rawLive {
					if rawLive[si].Get(int32(cur)) {
						unsafe = true
						break
					}
				}
				if unsafe {
					break
				}
				// Check 2: Returned / exited directly?
				if retControls[cur] {
					unsafe = true
					break
				}
				// Inspect all users of cur.
				pushDerived := func(id ssa.ValueID) {
					if !derived[id] {
						derived[id] = true
						work = append(work, id)
					}
				}
				for _, uid := range users[cur] {
					uv := fn.Value(uid)
					switch uv.Op() {
					case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
						goir.OpConvert, goir.OpPhi,
						goir.OpSliceMake, goir.OpSliceSub, goir.OpSlicePtr,
						goir.OpStringPtr, goir.OpIfaceData, goir.OpClosureEnv,
						goir.OpMakeIface, goir.OpTypeAssert, goir.OpMakeTuple, goir.OpSelectN:
						pushDerived(uid)
					case goir.OpLoad, goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
						goir.OpSliceLen, goir.OpSliceCap, goir.OpStringLen, goir.OpIfaceType,
						goir.OpMemZero, goir.OpKeepAlive, goir.OpMapIterNext,
						goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
						// Pure dereference, metadata read, or comparison does not escape address.
					case goir.OpMapIterInit:
						if uv.NumArgs() >= 2 && uv.ArgID(1) == cur {
							pushDerived(uid)
						} else {
							unsafe = true
						}
					case goir.OpStore:
						// Storing cur as the VALUE (arg[1]) into any memory (including
						// self-referential struct `s.self = &s`) escapes the address.
						if uv.NumArgs() >= 2 && uv.ArgID(1) == cur {
							unsafe = true
						}
					case goir.OpDeferPush:
						// Captured by a defer that may execute on normal return or panic unwind after a suspend site.
						unsafe = true
					case goir.OpCall:
						if siteSet[uid] || facts == nil {
							// Passed directly to a suspending call or unknown escape facts.
							unsafe = true
						} else {
							esc := lookupFuncEscape(pkg, facts, uv.SymName())
							for ai := range uv.NumArgs() {
								if uv.ArgID(ai) != cur {
									continue
								}
								if esc.ParamEscapes(ai) {
									unsafe = true
									break
								}
								// Parameter may flow into callee return value(s) even when
								// !ParamEscapes(ai) (e.g., func id(p *T) *T { return p }).
								// Follow every aliased return slot into derived so any
								// post-call spill, store, return, or escape is caught.
								if esc.ParamAliasesReturn(ai) {
									if uv.Type().IsTuple() {
										for _, selID := range users[uid] {
											sv := fn.Value(selID)
											if sv.Op() != goir.OpSelectN {
												unsafe = true
												break
											}
											if sv.IsMemory() {
												continue
											}
											if esc.ParamAliasesReturnSlot(ai, int(sv.AuxInt())) {
												pushDerived(selID)
											}
										}
									} else if !uv.IsMemory() && esc.ParamAliasesReturnSlot(ai, 0) {
										pushDerived(uid)
									}
									if unsafe {
										break
									}
								}
							}
						}
					default:
						// Conservative fallback for any other op (OpAtomic, OpIntrinsic,
						// OpLLVMIntrinsic, OpSIMD, OpPanic, OpForeignCall, OpPyCall,
						// OpIfaceCall, OpCallIndirect, OpChanSend, OpGoSpawn,
						// OpMakeClosure, OpMapAssign, OpSliceAppend, OpMemCopy, etc.).
						unsafe = true
					}
					if unsafe {
						break
					}
				}
			}

			if unsafe {
				promoted[vid] = true
				promotedList = append(promotedList, vid)
			}
		}
	}

	return promoted, promotedList
}
