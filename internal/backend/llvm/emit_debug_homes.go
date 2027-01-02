package llvm

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) setupO0ParamHomes(fs *funcState, fds *funcDebugState, addrTakenArg map[int32]bool) error {
	for i, dv := range fds.sp.Vars {
		if fds.varMD[i] == 0 || dv.ArgIdx <= 0 || dv.LocKind != lir.DebugLocValue || dv.ValueID == lir.NoValue || len(dv.Updates) > 0 {
			continue
		}
		if addrTakenArg[dv.ArgIdx] {
			continue
		}
		vid := int(dv.ValueID)
		if vid >= fs.fn.NumValues() {
			continue
		}
		lv := fs.fn.Value(dv.ValueID)
		if lv.Op != lir.OpParam {
			continue
		}
		if _, exists := fds.paramHomes[vid]; exists {
			continue
		}
		pIdx := int(lv.AuxInt)
		tyStr, err := e.llvmType(lv.TypeID)
		if err != nil {
			return err
		}
		if lv.Type().Kind() == lir.PhysVoid || lv.Type().Size() == 0 {
			continue
		}
		lirAlign := max(lv.Type().Align(), 1)

		if fs.cabiPlan != nil {
			pp, ok := fs.cabiPlan.ParamForLIRIndex(pIdx)
			if !ok || pp.Kind == cabi.PassIgnore || pp.IsLIRSRet {
				continue
			}
			switch pp.Kind {
			case cabi.PassCoerce:
				slot := fmt.Sprintf("%%cabi.parg.%d", pp.LIRParamIdx)
				_, bufAl := cabi.CoerceBufferLayout(fs.cabiPlan.Target, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
				al := min(bufAl, lirAlign)
				home := &paramHome{
					slot:        slot,
					tyStr:       tyStr,
					align:       max(al, 1),
					needsReload: !pp.IsLIRPtr,
					exprStr:     "!DIExpression()",
				}
				fds.paramHomes[vid] = home
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassByVal:
				slot := "%p" + strconv.Itoa(pp.LLVMStart)
				al := min(max(pp.Align, 1), lirAlign)
				fds.paramHomes[vid] = &paramHome{
					slot:        slot,
					tyStr:       tyStr,
					align:       max(al, 1),
					needsReload: !pp.IsLIRPtr,
					exprStr:     "!DIExpression()",
				}
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassIndirect:
				slot := fmt.Sprintf("%%dbg.p.%d", pp.LIRParamIdx)
				fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
					name:  slot,
					tyStr: "ptr",
					align: e.rt.addrSize,
				})
				al := min(max(pp.Align, 1), lirAlign)
				fds.paramHomes[vid] = &paramHome{
					slot:          slot,
					storeVal:      "%p" + strconv.Itoa(pp.LLVMStart),
					storeTy:       "ptr",
					tyStr:         tyStr,
					align:         max(al, 1),
					isIndirectPtr: !pp.IsLIRPtr,
					needsReload:   true,
					exprStr:       "!DIExpression(DW_OP_deref)",
				}
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassDirect:
				slot := fmt.Sprintf("%%dbg.p.%d", pp.LIRParamIdx)
				fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
					name:  slot,
					tyStr: tyStr,
					align: lirAlign,
				})
				fds.paramHomes[vid] = &paramHome{
					slot:        slot,
					storeVal:    "%p" + strconv.Itoa(pp.LLVMStart),
					storeTy:     tyStr,
					tyStr:       tyStr,
					align:       lirAlign,
					needsReload: true,
					exprStr:     "!DIExpression()",
				}
			}
			continue
		}

		// Non-CABI Go-ABI parameter home.
		if pIdx >= 0 && pIdx < len(fs.fn.Spec.Sig.Params) && fs.fn.Spec.Sig.Params[pIdx].IsByVal() {
			slot := "%p" + strconv.Itoa(pIdx)
			fds.paramHomes[vid] = &paramHome{
				slot:        slot,
				tyStr:       tyStr,
				align:       lirAlign,
				needsReload: false,
				exprStr:     "!DIExpression()",
			}
			continue
		}
		slot := fmt.Sprintf("%%dbg.p.%d", pIdx)
		fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
			name:  slot,
			tyStr: tyStr,
			align: lirAlign,
		})
		fds.paramHomes[vid] = &paramHome{
			slot:        slot,
			storeVal:    "%p" + strconv.Itoa(pIdx),
			storeTy:     tyStr,
			tyStr:       tyStr,
			align:       lirAlign,
			needsReload: true,
			exprStr:     "!DIExpression()",
		}
	}

	// Find any OpPhi referencing a homed OpParam so predecessor blocks emit
	// the reload cleanly before their terminator.
	if len(fds.paramHomes) == 0 {
		return nil
	}
	fn := fs.fn
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) != lir.OpPhi || fs.isSkipEmitVal(vid) {
				continue
			}
			for k := range fn.NumValueArgs(vid) {
				argID := int(fn.ValueArg(vid, k))
				if h, ok := fds.paramHomes[argID]; ok && h.needsReload {
					pred := int(fn.BlockPred(bid, k))
					if fds.phiParamReloads == nil {
						fds.phiParamReloads = make(map[int][]int)
						fds.phiReloadName = make(map[uint64]string)
					}
					if !slices.Contains(fds.phiParamReloads[pred], argID) {
						fds.phiParamReloads[pred] = append(fds.phiParamReloads[pred], argID)
						key := (uint64(uint32(pred)) << 32) | uint64(uint32(argID))
						fds.phiReloadName[key] = fmt.Sprintf("%%dbg.phi.%d.%d", pred, argID)
					}
				}
			}
		}
	}
	for pred := range fds.phiParamReloads {
		slices.Sort(fds.phiParamReloads[pred])
	}
	return nil
}

func (e *emitter) setupO0LocalHomes(fs *funcState, fds *funcDebugState) error {
	for i, dv := range fds.sp.Vars {
		if fds.varMD[i] == 0 || dv.ArgIdx > 0 || dv.LocKind != lir.DebugLocValue || dv.ValueID == lir.NoValue || len(dv.Updates) > 0 {
			continue
		}
		vid := int(dv.ValueID)
		if vid >= fs.fn.NumValues() || fs.isHoistedAllocaVal(dv.ValueID) || fs.isInvokeCtrlVal(dv.ValueID) {
			continue
		}
		var lv lir.Value
		fs.fn.FillValue(dv.ValueID, &lv)
		kind := e.cgu.Type(lv.TypeID).Kind()
		if lv.Op == lir.OpParam || kind == lir.PhysVoid || e.cgu.Type(lv.TypeID).Size() == 0 {
			continue
		}
		if fs.isSkipEmitVal(dv.ValueID) && kind != lir.PhysStruct && kind != lir.PhysArray && lv.Op != lir.OpSymAddr {
			continue
		}
		if _, exists := fds.localHomes[vid]; exists {
			continue
		}
		tyStr, err := e.llvmType(lv.TypeID)
		if err != nil {
			return err
		}
		al := max(lv.Type().Align(), 1)
		slot := fmt.Sprintf("%%dbg.l.%d", vid)
		fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{name: slot, tyStr: tyStr, align: al})
		fds.localHomes[vid] = &localHome{slot: slot, tyStr: tyStr, align: al}
	}
	// Home non-hoisted DebugLocAddr pointers (e.g. heap-escaped gcAlloc results
	// or pointer params) in entry-block ptr allocas with DW_OP_deref so LLVM
	// never drops dbg.declare on non-alloca SSA registers.
	for i, dv := range fds.sp.Vars {
		if fds.varMD[i] == 0 || dv.LocKind != lir.DebugLocAddr || dv.ValueID == lir.NoValue {
			continue
		}
		vid := int(dv.ValueID)
		if vid >= fs.fn.NumValues() || fs.isHoistedAllocaVal(dv.ValueID) || fs.isInvokeCtrlVal(dv.ValueID) {
			continue
		}
		if _, exists := fds.addrHomes[vid]; exists {
			continue
		}
		slot := fmt.Sprintf("%%dbg.a.%d", vid)
		fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{name: slot, tyStr: "ptr", align: e.rt.addrSize})
		fds.addrHomes[vid] = slot
	}
	// Propagate -O0 debug homes across single-body coroutine resume merge OpPhis
	// (phi [coro_frame_load, %orig]) so a suspended goroutine resuming on a new
	// OS thread re-populates its stack debug home slot.
	if len(fds.addrHomes) > 0 || len(fds.localHomes) > 0 {
		e.propagateO0CoroResumePhiHomes(fs, fds)
	}
	return nil
}

func (e *emitter) collectCoroReloadBasePtrs(fs *funcState, fds *funcDebugState) map[lir.ValueID]bool {
	fn := fs.fn
	if fn.NumBlocks() == 0 {
		return nil
	}
	var bases map[lir.ValueID]bool
	addBase := func(id lir.ValueID) {
		if id == lir.NoValue {
			return
		}
		if bases == nil {
			bases = make(map[lir.ValueID]bool, 4)
		}
		bases[id] = true
	}

	b0 := lir.BlockID(0)
	if fds.sp.UsesCoroFrame && len(fn.Spec.Sig.Params) > 1 {
		for vi := range fn.BlockNumValues(b0) {
			vid := fn.BlockValueID(b0, vi)
			if fn.ValOp(vid) == lir.OpParam && fn.ValAuxInt(vid) == 1 {
				addBase(vid)
				break
			}
		}
	}

	// Single-body coroutine entry pattern in b0:
	//   tls := swiftself param | call runtime.tlsPtr | symaddr runtime.gTLS
	//   suspSlot := OpFieldPtr/OpPtrAdd(tls, addrSize)
	//   inFrame := OpLoad(suspSlot)  // synthetic (no SrcLoc)
	//   if inFrame != null -> bDisp
	tlsPtrs := make(map[lir.ValueID]bool, 2)
	suspSlots := make(map[lir.ValueID]bool, 2)
	inFrames := make(map[lir.ValueID]bool, 2)
	for vi := range fn.BlockNumValues(b0) {
		vid := fn.BlockValueID(b0, vi)
		op := fn.ValOp(vid)
		switch op {
		case lir.OpParam:
			idx := int(fn.ValAuxInt(vid))
			if idx >= 0 && idx < len(fn.Spec.Sig.Params) && fn.Spec.Sig.Params[idx].IsSwiftSelf() {
				tlsPtrs[vid] = true
			}
		case lir.OpCall:
			if fn.ValAuxSym(vid) == "runtime.tlsPtr" {
				tlsPtrs[vid] = true
			}
		case lir.OpSymAddr:
			if fn.ValAuxSym(vid) == "runtime.gTLS" {
				tlsPtrs[vid] = true
			}
		case lir.OpBitCast:
			if fn.NumValueArgs(vid) > 0 && tlsPtrs[fn.ValueArg(vid, 0)] {
				tlsPtrs[vid] = true
			}
		case lir.OpFieldPtr:
			if fn.NumValueArgs(vid) > 0 && tlsPtrs[fn.ValueArg(vid, 0)] && fn.ValAuxInt(vid) == e.rt.addrSize {
				suspSlots[vid] = true
			}
		case lir.OpLoad:
			if !fn.ValLoc(vid).IsValid() && fn.NumValueArgs(vid) > 0 && suspSlots[fn.ValueArg(vid, 0)] {
				inFrames[vid] = true
			}
		}
	}

	if len(inFrames) > 0 && fn.BlockKind(b0) == lir.BlockIf && fn.BlockNumControls(b0) == 1 && fn.BlockNumSuccs(b0) == 2 {
		ctrl := fn.BlockControl(b0, 0)
		if (fn.ValOp(ctrl) == lir.OpLLVMIntrinsic || fn.ValOp(ctrl) == lir.OpCall) && fn.ValAuxSym(ctrl) == "llvm.expect.i1" && fn.NumValueArgs(ctrl) >= 1 {
			ctrl = fn.ValueArg(ctrl, 0)
		}
		if fn.ValOp(ctrl) == lir.OpICmp && fn.NumValueArgs(ctrl) == 2 {
			pred := fn.ValAuxInt(ctrl)
			a0, a1 := fn.ValueArg(ctrl, 0), fn.ValueArg(ctrl, 1)
			isNull := func(id lir.ValueID) bool {
				op := fn.ValOp(id)
				return op == lir.OpConstNull || op == lir.OpConstZero
			}
			frameArg := lir.NoValue
			if inFrames[a0] && isNull(a1) {
				frameArg = a0
			} else if inFrames[a1] && isNull(a0) {
				frameArg = a1
			}
			if frameArg != lir.NoValue && (pred == lir.ICmpNE || pred == lir.ICmpEQ) {
				addBase(frameArg)
				bDisp := fn.BlockSucc(b0, 0)
				if pred == lir.ICmpEQ {
					bDisp = fn.BlockSucc(b0, 1)
				}
				// Hoisted child.ResumeFn(tls, child, retSlot) in bDisp writes
				// suspending-call results into retSlot allocas.
				for vi := range fn.BlockNumValues(bDisp) {
					vid := fn.BlockValueID(bDisp, vi)
					if fn.ValOp(vid) != lir.OpCallIndirect || fn.ValLoc(vid).IsValid() {
						continue
					}
					for ai := 1; ai < fn.NumValueArgs(vid); ai++ {
						arg := unwrapPtrOrigin(fn, fn.ValueArg(vid, ai))
						if arg != lir.NoValue && fn.ValOp(arg) == lir.OpStackAlloc && !fn.ValLoc(arg).IsValid() {
							addBase(arg)
						}
					}
				}
			}
		}
	}
	return bases
}

func unwrapPtrOrigin(fn *lir.Func, id lir.ValueID) lir.ValueID {
	for range 8 {
		if id == lir.NoValue || fn.ValLoc(id).IsValid() {
			return lir.NoValue
		}
		switch fn.ValOp(id) {
		case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast:
			if fn.NumValueArgs(id) == 0 {
				return lir.NoValue
			}
			id = fn.ValueArg(id, 0)
		default:
			return id
		}
	}
	return lir.NoValue
}

func isCoroFrameReloadLoad(fn *lir.Func, bases map[lir.ValueID]bool, vid lir.ValueID) bool {
	if fn.ValOp(vid) != lir.OpLoad || fn.ValLoc(vid).IsValid() || fn.NumValueArgs(vid) == 0 {
		return false
	}
	addr := fn.ValueArg(vid, 0)
	if bases[addr] {
		return true
	}
	origin := unwrapPtrOrigin(fn, addr)
	return origin != lir.NoValue && bases[origin]
}

func (e *emitter) propagateO0CoroResumePhiHomes(fs *funcState, fds *funcDebugState) {
	bases := e.collectCoroReloadBasePtrs(fs, fds)
	if len(bases) == 0 {
		return
	}
	fn := fs.fn
	changed := true
	for changed {
		changed = false
		for bi := range fn.NumBlocks() {
			bid := lir.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				if fn.ValOp(vid) != lir.OpPhi || fs.isSkipEmitVal(vid) {
					continue
				}
				ivid := int(vid)
				if len(fds.varsByVal[ivid]) > 0 || fds.addrHomes[ivid] != "" || fds.localHomes[ivid] != nil {
					continue
				}
				var matchedAddr string
				var matchedLocal *localHome
				valid := true
				nArgs := fn.NumValueArgs(vid)
				for k := range nArgs {
					argID := fn.ValueArg(vid, k)
					arg := int(argID)
					if slot := fds.addrHomes[arg]; slot != "" {
						if matchedAddr != "" && matchedAddr != slot {
							valid = false
							break
						}
						matchedAddr = slot
						continue
					}
					if lh := fds.localHomes[arg]; lh != nil && !fs.isSkipEmitVal(argID) {
						if matchedLocal != nil && matchedLocal.slot != lh.slot {
							valid = false
							break
						}
						matchedLocal = lh
						continue
					}
					// Non-homed incoming edges must be synthetic coroutine frame reloads.
					if !isCoroFrameReloadLoad(fn, bases, argID) {
						valid = false
						break
					}
				}
				if !valid || (matchedAddr != "" && matchedLocal != nil) {
					continue
				}
				if matchedAddr != "" && fn.ValType(vid).Kind() == lir.PhysPtr {
					fds.addrHomes[ivid] = matchedAddr
					changed = true
				} else if matchedLocal != nil {
					if tyStr, err := e.llvmType(fn.ValTypeID(vid)); err == nil && tyStr == matchedLocal.tyStr {
						fds.localHomes[ivid] = matchedLocal
						changed = true
					}
				}
			}
		}
	}
}

func (e *emitter) emitDebugStore(tyStr, valExpr, slot string, align int64, locID int) {
	e.out.WriteString("  store ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(valExpr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(slot)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(max(align, 1), 10))
	e.out.WriteString(", !dbg !")
	e.out.WriteString(strconv.Itoa(locID))
	e.out.WriteByte('\n')
}
