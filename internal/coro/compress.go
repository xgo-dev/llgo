package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isPureIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeInt, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUintptr:
		return true
	}
	return false
}

func isUnsignedIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUintptr:
		return true
	}
	return false
}

func isFloatTypeKind(k goir.TypeKind) bool {
	return k == goir.TypeFloat32 || k == goir.TypeFloat64
}

func isPureScalarOrPtrKind(k goir.TypeKind) bool {
	if isPureIntKind(k) || isFloatTypeKind(k) {
		return true
	}
	return k == goir.TypeBool || k == goir.TypePointer || k == goir.TypeUnsafePtr
}

func isSafePureShiftOp(v goir.Value) bool {
	if v.NumArgs() != 2 {
		return false
	}
	sh := v.Arg(1)
	if sh.Op() == goir.OpConstInt && sh.AuxInt() >= 0 {
		return true
	}
	return sh.Type().Valid() && isUnsignedIntKind(sh.Type().Kind())
}

// isPureConvertOp reports whether v is a strictly pure, non-allocating,
// non-trapping scalar/pointer OpConvert. Same-kind float conversions are
// excluded because Stage 6 lowers them to llvm.arithmetic.fence for Go 1.20+
// FP non-contraction semantics.
func isPureConvertOp(v goir.Value) bool {
	if v.Op() != goir.OpConvert || v.IsMemory() || v.MemoryArg() != ssa.NoValue || v.NumArgs() != 1 {
		return false
	}
	dstT := v.Type()
	srcT := v.Arg(0).Type()
	if !dstT.Valid() || !srcT.Valid() || dstT.IsTuple() || srcT.IsTuple() {
		return false
	}
	sk, dk := srcT.Kind(), dstT.Kind()
	if !isPureScalarOrPtrKind(sk) || !isPureScalarOrPtrKind(dk) {
		return false
	}
	if isFloatTypeKind(sk) && sk == dk {
		return false
	}
	return true
}

// isPureNonTrappingOp reports whether v reads no mutable memory, has no side
// effects, and cannot trap, panic, or allocate.
func isPureNonTrappingOp(v goir.Value) bool {
	if !v.Valid() || v.IsMemory() || v.MemoryArg() != ssa.NoValue {
		return false
	}
	t := v.Type()
	if !t.Valid() || t.IsTuple() {
		return false
	}
	switch v.Op() {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
		goir.OpStringPtr, goir.OpStringLen,
		goir.OpIfaceData, goir.OpIfaceType, goir.OpClosureEnv:
		return true
	case goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpNeg,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpNot:
		return isPureIntKind(t.Kind()) || t.Kind() == goir.TypeBool
	case goir.OpShl, goir.OpShr:
		return isPureIntKind(t.Kind()) && isSafePureShiftOp(v)
	case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		if v.NumArgs() != 2 || !v.Arg(0).Type().Valid() {
			return false
		}
		return isPureScalarOrPtrKind(v.Arg(0).Type().Kind())
	case goir.OpConvert:
		return isPureConvertOp(v)
	default:
		return false
	}
}

type allocPromoPlan struct {
	elimOp     map[ssa.ValueID]bool        // OpAlloc, OpStore, OpMemZero, OpLoad instructions to skip
	loadRepl   map[ssa.ValueID]ssa.ValueID // eliminated OpLoad data result -> replacement ValueID (ssa.NoValue => typed zero)
	loadZeroTy map[ssa.ValueID]goir.TypeID // when loadRepl[v] == ssa.NoValue, emit typed zero of this TypeID
}

// compressFuncBeforeCoroSplit runs lightweight, provably sound pre-split frame
// compression on a MaySuspend function before alloca promotion and live-across-
// suspend analysis:
//  1. Safe non-address-taken OpAlloc promotion (dead allocas and single-
//     dominating-store / zero-init allocas, skipping ResultSlots and deferState).
//  2. Frame-safe dominator-scoped pure CSE (never extending non-remat live
//     ranges across a new suspend point).
//  3. Pre-split pure non-trapping DCE (including dead non-memory Phis).
//
// Zero-clone fast path: when no alloca, CSE match, or dead non-constant pure
// instruction changes, fn is returned untouched without cloning.
func compressFuncBeforeCoroSplit(
	work *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) (goir.Func, bool, error) {
	if work == nil || !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasSuspendOp) {
		return fn, false, nil
	}

	anyChanged := false
	cur := fn
	for round := range 2 {
		_ = round
		next, changed, err := compressFuncRound(work, cur, facts, localMaySusp)
		if err != nil {
			return cur, anyChanged, err
		}
		if !changed {
			break
		}
		cur = next
		anyChanged = true
	}
	return cur, anyChanged, nil
}

func compressFuncRound(
	work *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) (goir.Func, bool, error) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return fn, false, nil
	}
	scan := scanFuncSuspendInfoWithLocal(work, fn, rpo, facts, localMaySusp)
	if len(scan.sites) == 0 {
		return fn, false, nil
	}

	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	reachable := make([]bool, nBlocks)
	for _, b := range rpo {
		reachable[b] = true
	}

	// Build instruction position table and use lists across reachable blocks.
	valPos := make([]int, nVals)
	for i := range valPos {
		valPos[i] = -1
	}
	users := make([][]ssa.ValueID, nVals)
	termUsed := make([]bool, nVals)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			valPos[vid] = pos
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if int(arg) < nVals {
					users[arg] = append(users[arg], vid)
				}
			}
		}
		for ci := range b.NumControls() {
			c := b.Control(ci)
			if int(c) < nVals {
				termUsed[c] = true
			}
		}
	}

	// 1. Plan safe non-address-taken alloca promotion.
	ap := planSafeAllocaCompression(fn, dt, rpo, scan, valPos, users, termUsed)

	// 2. Plan frame-safe intra-segment pure CSE (never extending live ranges
	//    across suspend sites or pointer live ranges across safepoints).
	cseRepl, cseCount := planFrameSafePureCSE(fn, rpo, scan)

	// Merge replacement maps: loadRepl (for eliminated loads) + cseRepl.
	repl := make([]ssa.ValueID, nVals)
	for i := range repl {
		repl[i] = ssa.NoValue
	}
	for k, v := range cseRepl {
		repl[k] = v
	}
	if ap != nil {
		for k, v := range ap.loadRepl {
			if v != ssa.NoValue {
				repl[k] = v
			}
		}
	}
	resolve := func(id ssa.ValueID) ssa.ValueID {
		for int(id) < nVals && repl[id] != ssa.NoValue {
			id = repl[id]
		}
		return id
	}

	// 3. Plan pure non-trapping DCE (backward mark from all root-live ops).
	live := make([]bool, nVals)
	var wl []ssa.ValueID
	mark := func(id ssa.ValueID) {
		if id == ssa.NoValue || int(id) >= nVals {
			return
		}
		id = resolve(id)
		if id == ssa.NoValue || int(id) >= nVals || live[id] {
			return
		}
		if ap != nil && ap.loadZeroTy[id] != 0 {
			return
		}
		live[id] = true
		wl = append(wl, id)
	}

	for ri := range fn.NumResultSlots() {
		if rs := fn.ResultSlot(ri); rs != ssa.NoValue {
			mark(rs)
		}
	}

	for _, bid := range rpo {
		b := fn.Block(bid)
		for ci := range b.NumControls() {
			mark(b.Control(ci))
		}
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			if ap != nil && ap.elimOp[vid] {
				continue
			}
			v := fn.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && ap != nil && ap.elimOp[v.ArgID(0)] {
				continue
			}
			if v.Op() == goir.OpPhi {
				if v.IsMemory() {
					mark(vid)
				}
				continue
			}
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam {
				mark(vid)
				continue
			}
			if !isPureNonTrappingOp(v) {
				mark(vid)
			}
		}
	}

	for len(wl) > 0 {
		curID := wl[len(wl)-1]
		wl = wl[:len(wl)-1]
		v := fn.Value(curID)
		if v.Op() == goir.OpPhi {
			ob := fn.Block(v.BlockID())
			for pi := range v.NumArgs() {
				if pi < ob.NumPreds() && !reachable[ob.Pred(pi)] {
					continue
				}
				mark(v.ArgID(pi))
			}
			continue
		}
		for ai := range v.NumArgs() {
			mark(v.ArgID(ai))
		}
	}

	// Count meaningful eliminations before deciding whether to clone fn.
	elimAllocCount := 0
	if ap != nil {
		elimAllocCount = len(ap.elimOp)
	}
	deadNonConstCount := 0
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			if live[vid] {
				continue
			}
			if ap != nil && ap.elimOp[vid] {
				continue
			}
			v := fn.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && ap != nil && ap.elimOp[v.ArgID(0)] {
				continue
			}
			if !isUncondRematOp(v.Op()) {
				deadNonConstCount++
			}
		}
	}

	if elimAllocCount == 0 && cseCount == 0 && deadNonConstCount == 0 {
		return fn, false, nil
	}

	// 4. Rebuild fn cleanly in RPO order into work.
	rebuilt, err := rebuildCompressedFunc(work, fn, rpo, reachable, ap, repl, live)
	if err != nil {
		return fn, false, err
	}
	return rebuilt, true, nil
}

func planSafeAllocaCompression(
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	scan funcSuspendScan,
	valPos []int,
	users [][]ssa.ValueID,
	termUsed []bool,
) *allocPromoPlan {
	if !scan.hasNonDStackAlloc {
		return nil
	}

	// Protect ResultSlots and compiler-synthesized b0 *fn$deferState.
	protected := make(map[ssa.ValueID]bool)
	for ri := range fn.NumResultSlots() {
		if rs := fn.ResultSlot(ri); rs != ssa.NoValue {
			protected[rs] = true
		}
	}
	wantUnwind := fn.Sym() + DeferUnwindSymSuffix
	for _, dp := range scan.deferPushes {
		if dp.block == 0 {
			dpv := fn.Value(dp.val)
			if dpv.SymName() == wantUnwind && dpv.NumArgs() == 1 {
				protected[dpv.ArgID(0)] = true
			}
		}
	}

	var plan *allocPromoPlan
	ensurePlan := func() *allocPromoPlan {
		if plan == nil {
			plan = &allocPromoPlan{
				elimOp:     make(map[ssa.ValueID]bool),
				loadRepl:   make(map[ssa.ValueID]ssa.ValueID),
				loadZeroTy: make(map[ssa.ValueID]goir.TypeID),
			}
		}
		return plan
	}

	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpAlloc || v.UsesDStack() {
				continue
			}
			allocTID := v.AuxType()
			if allocTID == 0 {
				continue
			}

			// Locate pointer result of this OpAlloc.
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
			if ptrID == ssa.NoValue || protected[ptrID] || termUsed[ptrID] {
				continue
			}
			ptrT := fn.Value(ptrID).Type()
			if ptrT.Kind() != goir.TypePointer || !ptrT.Elem().Valid() || ptrT.Elem().Size() == 0 {
				continue
			}
			allocT := ptrT.Elem()

			var stores []ssa.ValueID
			var loads []ssa.ValueID
			var zeros []ssa.ValueID
			safe := true
			for _, uid := range users[ptrID] {
				uv := fn.Value(uid)
				switch uv.Op() {
				case goir.OpStore:
					if uv.NumArgs() != 2 || uv.ArgID(0) != ptrID || uv.ArgID(1) == ptrID {
						safe = false
					} else if !uv.Arg(1).Type().Identical(allocT) {
						safe = false
					} else {
						stores = append(stores, uid)
					}
				case goir.OpLoad:
					if uv.NumArgs() != 1 || uv.ArgID(0) != ptrID {
						safe = false
					} else {
						loads = append(loads, uid)
					}
				case goir.OpMemZero:
					if uv.NumArgs() != 1 || uv.ArgID(0) != ptrID {
						safe = false
					} else {
						zeros = append(zeros, uid)
					}
				default:
					safe = false
				}
				if !safe {
					break
				}
			}
			if !safe {
				continue
			}

			// Case A: Dead alloca (zero loads) -> delete alloc, stores, memzeros.
			if len(loads) == 0 {
				p := ensurePlan()
				p.elimOp[vid] = true
				for _, sid := range stores {
					p.elimOp[sid] = true
				}
				for _, zid := range zeros {
					p.elimOp[zid] = true
				}
				continue
			}

			// Case B: Zero stores (always zero-initialized, small types only so
			// b0 typed zero never triggers a large-aggregate temp alloc) or
			// single dominating store.
			if len(stores) > 1 {
				continue
			}
			if len(stores) == 0 && isLargeAggregateSlot(allocT) {
				continue
			}
			var replVal ssa.ValueID
			if len(stores) == 1 {
				stID := stores[0]
				stV := fn.Value(stID)
				stBlk := stV.BlockID()
				stPos := valPos[stID]
				// Any OpMemZero must strictly precede the single store in the alloc block.
				zeroOK := true
				for _, zid := range zeros {
					zv := fn.Value(zid)
					if zv.BlockID() != bid || stBlk != bid || valPos[zid] >= stPos {
						zeroOK = false
						break
					}
				}
				if !zeroOK {
					continue
				}
				allDom := true
				for _, lid := range loads {
					lv := fn.Value(lid)
					lb := lv.BlockID()
					if lb == stBlk {
						if valPos[lid] <= stPos {
							allDom = false
							break
						}
					} else if !dt.Dominates(stBlk, lb) {
						allDom = false
						break
					}
				}
				if !allDom {
					continue
				}
				replVal = stV.ArgID(1)
			}

			// Verify every load extracts a matching type and find its data ValueID.
			type loadBinding struct {
				opID   ssa.ValueID
				dataID ssa.ValueID
				dataT  goir.TypeID
			}
			bindings := make([]loadBinding, 0, len(loads))
			loadOK := true
			for _, lid := range loads {
				lv := fn.Value(lid)
				dataID := ssa.NoValue
				if lv.Type().IsTuple() {
					lb := fn.Block(lv.BlockID())
					lpos := valPos[lid]
					for j := lpos + 1; j < lb.NumValues(); j++ {
						pv := fn.Value(lb.ValueID(j))
						if pv.Op() == goir.OpSelectN && pv.ArgID(0) == lid && !pv.IsMemory() {
							dataID = pv.ID()
							break
						}
					}
				} else if !lv.IsMemory() {
					dataID = lid
				}
				if dataID != ssa.NoValue && !fn.Value(dataID).Type().Identical(allocT) {
					loadOK = false
					break
				}
				bindings = append(bindings, loadBinding{
					opID:   lid,
					dataID: dataID,
					dataT:  allocT.ID(),
				})
			}
			if !loadOK {
				continue
			}

			p := ensurePlan()
			p.elimOp[vid] = true
			for _, sid := range stores {
				p.elimOp[sid] = true
			}
			for _, zid := range zeros {
				p.elimOp[zid] = true
			}
			for _, lb := range bindings {
				p.elimOp[lb.opID] = true
				if lb.dataID != ssa.NoValue {
					if replVal != ssa.NoValue {
						p.loadRepl[lb.dataID] = replVal
					} else {
						p.loadZeroTy[lb.dataID] = lb.dataT
					}
				}
			}
		}
	}
	return plan
}
