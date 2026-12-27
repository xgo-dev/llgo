package coro

import (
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
					case goir.OpChanSelect:
						if !uv.HasFlag(goir.FlagNonBlock) || siteSet[uid] {
							unsafe = true
						}
					case goir.OpDeferPush:
						// Captured by a defer that may execute on normal return or panic unwind after a suspend site.
						unsafe = true
					case goir.OpCall:
						if siteSet[uid] || facts == nil {
							// Passed directly to a suspending call or unknown escape facts.
							unsafe = true
						} else if uv.SymName() == "internal/abi.NoEscape" {
							if !noEscapeCallSafeAcrossSuspends(fn, ptrID, derived, uv, siteSet, rawLive, users, retControls) {
								unsafe = true
							}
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
						// OpLLVMIntrinsic, OpSIMD, OpPanic, OpForeignCall,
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

// noEscapeCallSafeAcrossSuspends verifies that the pointer returned by
// internal/abi.NoEscape(p) never crosses a coroutine suspend site, is never
// passed to a suspending call, never escapes via return/exit or memory store,
// and only feeds non-suspending calls with non-pointer (or unused) results.
func noEscapeCallSafeAcrossSuspends(
	fn goir.Func,
	allocPtrID ssa.ValueID,
	derived map[ssa.ValueID]bool,
	noEscCall goir.Value,
	siteSet map[ssa.ValueID]bool,
	rawLive []bitvec.BitVec,
	users map[ssa.ValueID][]ssa.ValueID,
	retControls map[ssa.ValueID]bool,
) bool {
	callID := noEscCall.ID()
	seen := make(map[ssa.ValueID]bool, 4)
	var queue []ssa.ValueID
	push := func(id ssa.ValueID) {
		if !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	if noEscCall.Type().IsTuple() {
		for _, selID := range users[callID] {
			sv := fn.Value(selID)
			if sv.Op() != goir.OpSelectN {
				return false
			}
			if !sv.IsMemory() {
				push(selID)
			}
		}
	} else if !noEscCall.IsMemory() {
		push(callID)
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for si := range rawLive {
			if rawLive[si].Get(int32(cur)) {
				return false
			}
		}
		if retControls[cur] {
			return false
		}
		for _, uid := range users[cur] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpConvert, goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpPhi, goir.OpSelectN:
				push(uid)
			case goir.OpLoad, goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
				goir.OpMemZero, goir.OpKeepAlive,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			case goir.OpStore:
				if uv.NumArgs() < 2 {
					return false
				}
				if uv.ArgID(1) == cur {
					// Allow a self-referential abi.NoEscape store into a field of
					// the same non-cross-suspend allocation (e.g. strings.Builder's
					// b.addr = (*Builder)(abi.NoEscape(unsafe.Pointer(b)))) when
					// the slot is never whole-loaded and every load from dst is
					// strictly compared (never dereferenced or escaped).
					dst := uv.ArgID(0)
					if !derived[dst] || !selfNoEscapeStoreOnlyCompared(fn, allocPtrID, dst, uid, users, retControls) {
						return false
					}
				}
			case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall:
				if siteSet[uid] {
					return false
				}
				if uv.Type().IsTuple() {
					for _, selID := range users[uid] {
						sv := fn.Value(selID)
						if sv.Op() != goir.OpSelectN {
							return false
						}
						if !sv.IsMemory() && sv.Type().HasPointers() && (len(users[selID]) > 0 || retControls[selID]) {
							return false
						}
					}
				} else if !uv.IsMemory() && uv.Type().HasPointers() && (len(users[uid]) > 0 || retControls[uid]) {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func selfNoEscapeStoreOnlyCompared(
	fn goir.Func,
	allocPtrID ssa.ValueID,
	dst ssa.ValueID,
	storeID ssa.ValueID,
	users map[ssa.ValueID][]ssa.ValueID,
	retControls map[ssa.ValueID]bool,
) bool {
	// Ensure the struct containing dst is never whole-loaded (which could copy
	// the self-pointer out of the allocation).
	for _, uid := range users[allocPtrID] {
		if fn.Value(uid).Op() == goir.OpLoad {
			return false
		}
	}
	// Every load from dst must strictly feed comparisons or nil checks.
	for _, uid := range users[dst] {
		if uid == storeID {
			continue
		}
		uv := fn.Value(uid)
		switch uv.Op() {
		case goir.OpLoad:
			if retControls[uid] {
				return false
			}
			for _, luid := range users[uid] {
				switch fn.Value(luid).Op() {
				case goir.OpCmpEQ, goir.OpCmpNE, goir.OpNilCheck:
				default:
					return false
				}
			}
		case goir.OpMemZero:
		default:
			return false
		}
	}
	return true
}
