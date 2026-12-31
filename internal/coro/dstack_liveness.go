package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// dstackBitmapPlan specifies the entry-block dstackPush bitmap and the minimal
// per-safepoint bitmap updates *(uint64*)(dsFrame + 8) = liveBM needed so dead
// pointer-bearing dstack items never retain heap objects or delay finalizers
// across later safepoints (e.g. GOROOT/test/fixedbugs/issue46725.go).
type dstackBitmapPlan struct {
	initBitmap  uint64
	storeBefore map[ssa.ValueID]uint64
}

type dstackSlotProj struct {
	slot int
	vid  ssa.ValueID
}

func canCarryDStackPtr(t goir.Type) bool {
	return !t.Valid() || t.HasAnyPointer() || t.Kind() == goir.TypeUintptr
}

func lookupFuncMaySafepoint(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) bool {
	if pkg != nil {
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return ipa.FuncFactsFromDerived(df).MaySafepoint()
		}
	}
	if facts == nil {
		return true
	}
	ff := facts.Func(sym)
	return !ff.Reachable() || ff.MaySafepoint()
}

func isDStackSafepoint(work *goir.Package, facts *ipa.ProgramFacts, v goir.Value, packedKind dstackItemKind, isPacked bool) bool {
	if isPacked {
		if packedKind == dstackItemConvert && v.NumArgs() >= 1 && v.Arg(0).Op() != goir.OpConstString {
			return true
		}
		return false
	}
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		switch sym {
		case "internal/abi.NoEscape", "runtime.tlsPtr",
			SymRuntimeDStackPush, SymRuntimeDStackPop,
			"runtime.memclrNoHeapPointers", "runtime.memmove",
			"crypto/internal/constanttime.boolToUint8":
			return false
		}
		return lookupFuncMaySafepoint(work, facts, sym)
	case goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall, goir.OpLLVMIntrinsic:
		return true
	case goir.OpIntrinsic:
		switch v.SymName() {
		case "runtime.decoderune", "complex", "real", "imag", "unsafe.Slice", "unsafe.String":
			return false
		}
		return true
	case goir.OpConvert:
		if v.NumArgs() < 1 {
			return false
		}
		sk := v.Arg(0).Type().Kind()
		dk := dstackResultDataType(v).Kind()
		if sk == goir.TypeString || dk == goir.TypeString {
			return true
		}
		return false
	}
	return goir.IsLocalSafepointValue(v)
}

func resolveDStackStoreRoots(fn goir.Func, dst ssa.ValueID) (roots []ssa.ValueID, unknown bool) {
	visited := make(map[ssa.ValueID]bool, 4)
	stack := []ssa.ValueID{dst}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == ssa.NoValue || visited[cur] {
			continue
		}
		visited[cur] = true
		cv := fn.Value(cur)
		switch cv.Op() {
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
			goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
			goir.OpIfaceData, goir.OpTypeAssert, goir.OpClosureEnv,
			goir.OpSliceAppend:
			if cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			} else {
				unknown = true
			}
		case goir.OpSelectN:
			if cv.IsMemory() || cv.NumArgs() == 0 {
				unknown = true
				continue
			}
			src := cv.Arg(0)
			switch src.Op() {
			case goir.OpAlloc, goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake,
				goir.OpMakeClosure, goir.OpMakeIface, goir.OpSliceSub, goir.OpSliceAppend,
				goir.OpConvert:
				stack = append(stack, src.ID())
			case goir.OpIntrinsic:
				if src.SymName() == "unsafe.Slice" || src.SymName() == "unsafe.String" {
					stack = append(stack, src.ID())
				} else {
					unknown = true
				}
			default:
				unknown = true
			}
		case goir.OpIntrinsic:
			if (cv.SymName() == "unsafe.Slice" || cv.SymName() == "unsafe.String") && cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			} else {
				unknown = true
			}
		case goir.OpPhi:
			for ai := range cv.NumArgs() {
				stack = append(stack, cv.ArgID(ai))
			}
		case goir.OpSliceMake:
			if cv.NumArgs() >= 2 {
				k := cv.Arg(0).Type().Kind()
				if k == goir.TypePointer || k == goir.TypeUnsafePtr {
					stack = append(stack, cv.ArgID(0))
					continue
				}
			}
			roots = append(roots, cur)
		case goir.OpConvert:
			if cv.NumArgs() >= 1 && cv.Arg(0).Type().Kind() == goir.TypeString &&
				dstackResultDataType(cv).Kind() == goir.TypeSlice {
				roots = append(roots, cur)
			} else if cv.NumArgs() > 0 {
				stack = append(stack, cv.ArgID(0))
			} else {
				unknown = true
			}
		case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake,
			goir.OpMakeClosure, goir.OpMakeIface:
			roots = append(roots, cur)
		default:
			unknown = true
		}
	}
	return roots, unknown
}

type dstackBMState struct {
	kind uint8 // 0=unvisited, 1=exact, 2=unknown
	val  uint64
}

func meetDStackBMState(a, b dstackBMState) dstackBMState {
	if a.kind == 0 {
		return b
	}
	if b.kind == 0 {
		return a
	}
	if a.kind == 1 && b.kind == 1 && a.val == b.val {
		return a
	}
	return dstackBMState{kind: 2}
}

func dstackBMValidAt(st dstackBMState, live, written uint64) bool {
	if st.kind != 1 {
		return false
	}
	return (st.val&live) == live && (st.val&(written&^live)) == 0
}

func planDStackBitmaps(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	items []dstackItem,
	itemByVal map[ssa.ValueID]int,
	fullBitmap uint64,
	facts *ipa.ProgramFacts,
) dstackBitmapPlan {
	if fullBitmap == 0 {
		return dstackBitmapPlan{initBitmap: 0}
	}
	if fn.HasUintptrEscapes() {
		return dstackBitmapPlan{initBitmap: fullBitmap}
	}

	nVals := fn.NumValues()
	nBlocks := fn.NumBlocks()

	// 1. Identify safepoints and index non-memory OpSelectN projections.
	isSP := make([]bool, nVals)
	var safepoints []ssa.ValueID
	callProjs := make(map[ssa.ValueID][]dstackSlotProj)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
				src := v.ArgID(0)
				callProjs[src] = append(callProjs[src], dstackSlotProj{slot: int(v.AuxInt()), vid: vid})
			}
			var pk dstackItemKind
			idx, packed := itemByVal[vid]
			if packed {
				pk = items[idx].kind
			}
			if isDStackSafepoint(work, facts, v, pk, packed) {
				isSP[vid] = true
				safepoints = append(safepoints, vid)
			}
		}
	}
	if len(safepoints) == 0 {
		return dstackBitmapPlan{initBitmap: fullBitmap}
	}

	// 2. Compute provenance bitmask valMask[v]: union of itemMask for every
	//    pointer-bearing dstack item reachable through SSA value v.
	valMask := make([]uint64, nVals)
	memRootMask := make(map[ssa.ValueID]uint64)
	var pinnedBitmap uint64

	for _, it := range items {
		if it.itemMask != 0 {
			valMask[it.vid] |= it.itemMask
		}
	}

	changed := false
	orVal := func(id ssa.ValueID, m uint64) {
		if id == ssa.NoValue || m == 0 {
			return
		}
		if (valMask[id] | m) != valMask[id] {
			valMask[id] |= m
			changed = true
		}
	}
	pin := func(m uint64) {
		if m != 0 && (pinnedBitmap|m) != pinnedBitmap {
			pinnedBitmap |= m
			changed = true
		}
	}
	storeTo := func(dst ssa.ValueID, m uint64) {
		if m == 0 {
			return
		}
		roots, unk := resolveDStackStoreRoots(fn, dst)
		if unk {
			pin(m)
		}
		for _, r := range roots {
			if (memRootMask[r] | m) != memRootMask[r] {
				memRootMask[r] |= m
				changed = true
			}
		}
	}
	propagateAllRets := func(vid ssa.ValueID, v goir.Value, m uint64) {
		if m == 0 {
			return
		}
		if v.Type().IsTuple() {
			for _, p := range callProjs[vid] {
				if canCarryDStackPtr(fn.Value(p.vid).Type()) {
					orVal(p.vid, m)
				}
			}
		} else if !v.IsMemory() && canCarryDStackPtr(v.Type()) {
			orVal(vid, m)
		}
	}

	for {
		changed = false
		for r, mm := range memRootMask {
			orVal(r, mm)
		}
		for _, bid := range rpo {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				v := fn.Value(vid)
				switch v.Op() {
				case goir.OpSelectN:
					if v.IsMemory() || v.NumArgs() != 1 {
						continue
					}
					src := v.Arg(0)
					switch src.Op() {
					case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect,
						goir.OpForeignCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic,
						goir.OpChanRecv:
						// Propagated at the call/intrinsic instruction below.
					case goir.OpLoad, goir.OpMapLookup:
						if canCarryDStackPtr(v.Type()) && src.NumArgs() > 0 {
							roots, unk := resolveDStackStoreRoots(fn, src.ArgID(0))
							var m uint64
							for _, r := range roots {
								m |= memRootMask[r]
							}
							if unk {
								m |= valMask[src.ArgID(0)]
							}
							orVal(vid, m)
						}
					case goir.OpMakeTuple:
						idx := int(v.AuxInt())
						if idx >= 0 && idx < src.NumArgs() {
							orVal(vid, valMask[src.ArgID(idx)])
						}
					default:
						orVal(vid, valMask[src.ID()])
					}

				case goir.OpLoad, goir.OpMapLookup:
					if !v.Type().IsTuple() && !v.IsMemory() && v.NumArgs() > 0 && canCarryDStackPtr(v.Type()) {
						roots, unk := resolveDStackStoreRoots(fn, v.ArgID(0))
						var m uint64
						for _, r := range roots {
							m |= memRootMask[r]
						}
						if unk {
							m |= valMask[v.ArgID(0)]
						}
						orVal(vid, m)
					}

				case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
					goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
					goir.OpIfaceData, goir.OpTypeAssert, goir.OpClosureEnv,
					goir.OpConvert:
					if v.NumArgs() > 0 {
						orVal(vid, valMask[v.ArgID(0)])
					}

				case goir.OpPhi, goir.OpMakeTuple, goir.OpMakeIface, goir.OpMakeClosure,
					goir.OpSliceAppend:
					if !v.IsMemory() {
						for ai := range v.NumArgs() {
							orVal(vid, valMask[v.ArgID(ai)])
						}
					}

				case goir.OpMapIterInit:
					if v.NumArgs() >= 2 {
						storeTo(v.ArgID(1), valMask[v.ArgID(0)])
						orVal(vid, valMask[v.ArgID(0)]|valMask[v.ArgID(1)])
					} else if v.NumArgs() == 1 {
						orVal(vid, valMask[v.ArgID(0)])
					}

				case goir.OpSliceMake:
					if v.NumArgs() >= 2 {
						k := v.Arg(0).Type().Kind()
						if k == goir.TypePointer || k == goir.TypeUnsafePtr {
							orVal(vid, valMask[v.ArgID(0)])
						}
					}

				case goir.OpStore, goir.OpMemCopy, goir.OpSliceCopy:
					if v.NumArgs() >= 2 {
						storeTo(v.ArgID(0), valMask[v.ArgID(1)])
					}

				case goir.OpMapAssign:
					if v.NumArgs() >= 3 {
						storeTo(v.ArgID(0), valMask[v.ArgID(1)]|valMask[v.ArgID(2)])
					}

				case goir.OpAtomic:
					if v.NumArgs() >= 2 {
						var m uint64
						for ai := 1; ai < v.NumArgs(); ai++ {
							m |= valMask[v.ArgID(ai)]
						}
						storeTo(v.ArgID(0), m)
					}

				case goir.OpDeferPush, goir.OpGoSpawn, goir.OpChanSend, goir.OpChanSelect, goir.OpPanic:
					for ai := range v.NumArgs() {
						pin(valMask[v.ArgID(ai)])
					}

				case goir.OpCall:
					sym := v.SymName()
					if sym == "internal/abi.NoEscape" && v.NumArgs() == 1 {
						propagateAllRets(vid, v, valMask[v.ArgID(0)])
						continue
					}
					es := lookupFuncEscape(work, facts, sym)
					callee := work.Func(sym)
					noEsc := v.HasFlag(goir.FlagNoEscape) || (callee.Valid() && callee.Policy()&goir.PolicyNoEscape != 0)
					for ai := range v.NumArgs() {
						am := valMask[v.ArgID(ai)]
						if am == 0 {
							continue
						}
						if !es.Known() || es.ParamAliasesReturn(ai) {
							if !es.Known() || !es.HasExactReturnSlots(ai) {
								propagateAllRets(vid, v, am)
							} else if v.Type().IsTuple() {
								for _, p := range callProjs[vid] {
									if es.ParamAliasesReturnSlot(ai, p.slot) && canCarryDStackPtr(fn.Value(p.vid).Type()) {
										orVal(p.vid, am)
									}
								}
							} else if !v.IsMemory() && es.ParamAliasesReturnSlot(ai, 0) && canCarryDStackPtr(v.Type()) {
								orVal(vid, am)
							}
						}
						if noEsc && v.NumArgs() >= 2 {
							for aj := range v.NumArgs() {
								if aj == ai || !canCarryDStackPtr(v.Arg(aj).Type()) {
									continue
								}
								if es.Known() && es.ParamReadOnly(aj) {
									continue
								}
								storeTo(v.ArgID(aj), am)
							}
						}
					}

				case goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall,
					goir.OpIntrinsic, goir.OpLLVMIntrinsic:
					if v.Op() == goir.OpIntrinsic &&
						(v.SymName() == "unsafe.Slice" || v.SymName() == "unsafe.String") &&
						v.NumArgs() > 0 {
						propagateAllRets(vid, v, valMask[v.ArgID(0)])
						continue
					}
					var m uint64
					for ai := range v.NumArgs() {
						m |= valMask[v.ArgID(ai)]
					}
					if m != 0 {
						propagateAllRets(vid, v, m)
					}
				}
			}
			if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
				for ci := range b.NumControls() {
					pin(valMask[b.Control(ci)])
				}
			}
		}
		if !changed {
			break
		}
	}

	if (pinnedBitmap & fullBitmap) == fullBitmap {
		return dstackBitmapPlan{initBitmap: fullBitmap}
	}

	// 3. Forward reachability of written item bits across the CFG (including loops).
	writtenIn := make([]uint64, nBlocks)
	writtenOut := make([]uint64, nBlocks)
	writtenBefore := make(map[ssa.ValueID]uint64, len(safepoints))
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}
	for {
		wChanged := false
		for _, bid := range rpo {
			cur := writtenIn[bid]
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if idx, ok := itemByVal[vid]; ok {
					cur |= items[idx].itemMask
				}
			}
			if cur != writtenOut[bid] {
				writtenOut[bid] = cur
				wChanged = true
			}
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if reachable[succ] && (writtenIn[succ]|cur) != writtenIn[succ] {
					writtenIn[succ] |= cur
					wChanged = true
				}
			}
		}
		if !wChanged {
			break
		}
	}
	for _, bid := range rpo {
		cur := writtenIn[bid]
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if isSP[vid] {
				writtenBefore[vid] = cur
			}
			if idx, ok := itemByVal[vid]; ok {
				cur |= items[idx].itemMask
			}
		}
	}

	// 4. Backward SSA liveness over values with valMask[v] != 0 to compute the
	//    exact live dstack pointer bitmap required at each safepoint.
	track := func(vid ssa.ValueID) bool {
		return !fn.Value(vid).IsMemory() && valMask[vid] != 0
	}
	lv := fn.Liveness(track)
	live := make([]bool, nVals)
	var liveList []ssa.ValueID
	setLive := func(vid ssa.ValueID) {
		if vid == ssa.NoValue || !track(vid) || live[vid] {
			return
		}
		live[vid] = true
		liveList = append(liveList, vid)
	}

	liveBM := make(map[ssa.ValueID]uint64, len(safepoints))
	needDynamic := false
	for _, bid := range rpo {
		for _, u := range liveList {
			live[u] = false
		}
		liveList = liveList[:0]
		lv.ForEachLiveOut(bid, setLive)
		b := fn.Block(bid)
		for ci := range b.NumControls() {
			setLive(b.Control(ci))
		}
		for vi := b.NumValues() - 1; vi >= 0; vi-- {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				continue
			}
			live[vid] = false
			if isSP[vid] {
				bm := pinnedBitmap
				for _, u := range liveList {
					if live[u] {
						bm |= valMask[u]
					}
				}
				for ai := range v.NumArgs() {
					if arg := v.ArgID(ai); arg != ssa.NoValue {
						bm |= valMask[arg]
					}
				}
				bm &= fullBitmap
				liveBM[vid] = bm
				if (writtenBefore[vid] &^ bm) != 0 {
					needDynamic = true
				}
			}
			for ai := range v.NumArgs() {
				setLive(v.ArgID(ai))
			}
		}
	}

	if !needDynamic {
		return dstackBitmapPlan{initBitmap: fullBitmap}
	}

	// 5. Monotone height-2 forward lattice over CFG to emit the minimum set of
	//    *(uint64*)(dsFrame + 8) = liveBM stores before safepoints.
	inState := make([]dstackBMState, nBlocks)
	inState[rpo[0]] = dstackBMState{kind: 1, val: fullBitmap}
	for {
		sChanged := false
		for _, bid := range rpo {
			cur := inState[bid]
			if cur.kind == 0 {
				continue
			}
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if !isSP[vid] {
					continue
				}
				if !dstackBMValidAt(cur, liveBM[vid], writtenBefore[vid]) {
					cur = dstackBMState{kind: 1, val: liveBM[vid]}
				}
			}
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if !reachable[succ] {
					continue
				}
				next := meetDStackBMState(inState[succ], cur)
				if next != inState[succ] {
					inState[succ] = next
					sChanged = true
				}
			}
		}
		if !sChanged {
			break
		}
	}

	storeBefore := make(map[ssa.ValueID]uint64)
	for _, bid := range rpo {
		cur := inState[bid]
		if cur.kind == 0 {
			continue
		}
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if !isSP[vid] {
				continue
			}
			if !dstackBMValidAt(cur, liveBM[vid], writtenBefore[vid]) {
				storeBefore[vid] = liveBM[vid]
				cur = dstackBMState{kind: 1, val: liveBM[vid]}
			}
		}
	}

	return dstackBitmapPlan{
		initBitmap:  fullBitmap,
		storeBefore: storeBefore,
	}
}
