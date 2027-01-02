package llvm

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitFunc(fn *lir.Func) error {
	cabiPlan, err := e.cabiPlanForFunc(fn)
	if err != nil {
		return err
	}
	var retTy, cc string
	if cabiPlan != nil {
		retTy = cabiPlan.Ret.LLVMRetHeader()
		cc = cabiPlan.LLVMCallConv
	} else {
		retTy, err = e.funcReturnHeader(&fn.Spec)
		if err != nil {
			return err
		}
		cc, err = e.llvmCallConv(fn.Spec.Sig.CallConv)
		if err != nil {
			return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
		}
	}

	isDef := fn.NumBlocks() > 0

	vis, err := llvmVisibility(fn.Spec.Vis)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}

	if !isDef {
		attrID, err := e.internFuncAttrGroup(&fn.Spec, false, nil)
		if err != nil {
			return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
		}
		e.out.WriteString("declare ")
		if fn.Spec.Linkage == lir.LinkWeak || fn.Spec.Linkage == lir.LinkExternWeak {
			e.out.WriteString("extern_weak ")
		} else if _, err := llvmDefLinkage(fn.Spec.Linkage); err != nil {
			return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
		}
		if vis == "" && e.isHiddenExtFunc(fn.Spec.Sym) && fn.Spec.Linkage != lir.LinkWeak && fn.Spec.Linkage != lir.LinkExternWeak {
			vis = "hidden"
		}
		if vis != "" {
			e.out.WriteString(vis)
			e.out.WriteByte(' ')
		}
		if cc != "" {
			e.out.WriteString(cc)
			e.out.WriteByte(' ')
		}
		e.out.WriteString(retTy)
		e.out.WriteByte(' ')
		e.writeQuoteSym(fn.Spec.Sym)
		e.out.WriteByte('(')
		if cabiPlan != nil {
			e.emitCABIParamList(cabiPlan, false)
		} else if err := e.emitFuncParamList(fn.Spec.Sig, false); err != nil {
			return err
		}
		e.out.WriteByte(')')
		if attrID >= 0 {
			e.out.WriteString(" #")
			e.out.WriteInt(int64(attrID))
		}
		e.out.WriteByte('\n')
		return nil
	}

	fs, err := e.prepareFuncState(fn, cabiPlan)
	if err != nil {
		return err
	}
	e.initFuncOutlinePolicy(fs)
	defSpec := fn.Spec
	if fs.hasEH {
		// Functions using invoke/landingpad must not simultaneously carry nounwind.
		defSpec.Attr &^= lir.AttrNoUnwind
	} else if e.rt.isEmbedded {
		// Bare-metal targets have no unwind runtime (__aeabi_unwind_cpp_pr0);
		// mark every non-EH definition (including reflectdata thunks) nounwind.
		defSpec.Attr |= lir.AttrNoUnwind
	}
	attrID, err := e.internFuncAttrGroup(&defSpec, true, fs)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}

	// Definition header.
	e.out.WriteString("define ")
	link, err := llvmDefLinkage(fn.Spec.Linkage)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}
	if link != "" {
		e.out.WriteString(link)
		e.out.WriteByte(' ')
	}
	if vis != "" && !isLocalLinkage(fn.Spec.Linkage) {
		e.out.WriteString(vis)
		e.out.WriteByte(' ')
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.writeQuoteSym(fn.Spec.Sym)
	e.out.WriteByte('(')
	if cabiPlan != nil {
		e.emitCABIParamList(cabiPlan, true)
	} else if err := e.emitFuncParamList(fn.Spec.Sig, true); err != nil {
		return err
	}
	e.out.WriteByte(')')

	if attrID >= 0 {
		e.out.WriteString(" #")
		e.out.WriteInt(int64(attrID))
	}
	if sec := e.funcSection(fn.Spec.Section); sec != "" {
		e.out.WriteString(" section \"")
		e.writeEscapedLLVMString(sec)
		e.out.WriteByte('"')
	}
	if e.rt.isCOFF && needsCOFFComdat(fn.Spec.Linkage) {
		e.out.WriteString(" comdat")
	}
	if fs.hasEH {
		e.registerPersonality(fs.personality)
		e.out.WriteString(" personality ")
		e.out.WriteString(e.funcPtrType())
		e.out.WriteByte(' ')
		e.writeQuoteSym(fs.personality)
	}
	if fs.dbg != nil {
		e.out.WriteString(" !dbg !")
		e.out.WriteInt(int64(fs.dbg.spID))
	}
	e.out.WriteString(" {\n")
	if e.emitPCLNBoundsOverrideBody(fs) {
		e.out.WriteString("}\n")
		return nil
	}

	// Emit basic blocks.
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		if err := e.emitBlock(fs, bi, lir.BlockID(bi)); err != nil {
			return err
		}
	}
	if fs.unnamed && fs.emittedSlot != fs.totalSlots {
		return fmt.Errorf("llvm: %s unnamed SSA slot mismatch: emitted %d != planned %d",
			fn.Spec.Sym, fs.emittedSlot, fs.totalSlots)
	}

	e.out.WriteString("}\n")
	return nil
}

func (e *emitter) emitFuncParamList(sig lir.FuncSig, withNames bool) error {
	emitted := 0
	for i, p := range sig.Params {
		if e.omitZeroSizedGoParam(sig.CallConv, sig.Params, i, p.TypeID) {
			continue
		}
		if emitted > 0 {
			e.out.WriteString(", ")
		}
		tyStr, err := e.llvmType(p.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(tyStr)
		if pa := e.formatParamAttrs(p); pa != "" {
			e.out.WriteByte(' ')
			e.out.WriteString(pa)
		}
		if withNames {
			e.out.WriteString(" %p")
			e.out.WriteInt(int64(i))
		}
		emitted++
	}
	if sig.Variadic {
		if emitted > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("...")
	}
	return nil
}

func (e *emitter) prepareFuncState(fn *lir.Func, cabiPlan *cabi.Plan) (*funcState, error) {
	nVals := fn.NumValues()
	fs := &funcState{
		fn:       fn,
		cabiPlan: cabiPlan,
		valKind:  make([]uint8, nVals),
		unnamed:  e.unnamedSSA,
	}
	e.prepareCABIFuncHeader(fs)

	var valBuf lir.Value
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		bid := lir.BlockID(bi)
		if fn.BlockKind(bid) == lir.BlockInvoke {
			fs.hasEH = true
			if fn.BlockNumControls(bid) > 0 {
				ctrlID := fn.BlockControl(bid, 0)
				fs.valKind[int(ctrlID)] |= vfInvokeCtrl
			}
		}
		nBVals := fn.BlockNumValues(bid)
		for vi := 0; vi < nBVals; vi++ {
			vid := fn.BlockValueID(bid, vi)
			idx := int(vid)
			op := fn.ValOp(vid)
			switch op {
			case lir.OpPhi:
				if fn.NumValueArgs(vid) == 0 {
					fs.valKind[idx] |= vkInlinePoison | vfSkipEmit
				}
			case lir.OpParam:
				pIdx := int(fn.ValAuxInt(vid))
				if fs.cabiPlan != nil {
					pp, ok := fs.cabiPlan.ParamForLIRIndex(pIdx)
					if !ok {
						return nil, fmt.Errorf("llvm: %s %s OpParam index %d out of range", fn.Spec.Sym, vid, pIdx)
					}
					switch pp.Kind {
					case cabi.PassIgnore:
						fs.valKind[idx] |= vkInlineZero | vfSkipEmit
					case cabi.PassDirect:
						fs.valKind[idx] |= vkInlineParam | vfSkipEmit
					case cabi.PassByVal, cabi.PassIndirect:
						if pp.IsLIRPtr {
							fs.valKind[idx] |= vkInlineParam | vfSkipEmit
						} else {
							fs.setCABIValExpr(vid, "%cabi.param."+strconv.Itoa(pIdx))
							fs.valKind[idx] |= vfSkipEmit
						}
					case cabi.PassCoerce:
						if pp.IsLIRPtr {
							fs.setCABIValExpr(vid, "%cabi.parg."+strconv.Itoa(pIdx))
						} else {
							fs.setCABIValExpr(vid, "%cabi.param."+strconv.Itoa(pIdx))
						}
						fs.valKind[idx] |= vfSkipEmit
					}
				} else {
					if e.omitZeroSizedGoParam(fn.Spec.Sig.CallConv, fn.Spec.Sig.Params, pIdx, fn.ValTypeID(vid)) {
						fs.valKind[idx] |= vkInlineZero | vfSkipEmit
					} else {
						fs.valKind[idx] |= vkInlineParam | vfSkipEmit
					}
				}
			case lir.OpConstInt:
				k := fn.ValType(vid).Kind()
				if k < lir.PhysI1 || k > lir.PhysI64 {
					return nil, fmt.Errorf("llvm: %s %s: OpConstInt invalid non-integer type %s", fn.Spec.Sym, vid, k)
				}
				fs.valKind[idx] |= vkInlineConstInt | vfSkipEmit
			case lir.OpConstFloat:
				k := fn.ValType(vid).Kind()
				if k != lir.PhysF32 && k != lir.PhysF64 {
					return nil, fmt.Errorf("llvm: %s %s: OpConstFloat invalid non-float type %s", fn.Spec.Sym, vid, k)
				}
				fs.valKind[idx] |= vkInlineConstFloat | vfSkipEmit
			case lir.OpConstNull, lir.OpConstZero:
				fs.valKind[idx] |= vkInlineZero | vfSkipEmit
			case lir.OpUndef:
				fs.valKind[idx] |= vkInlineUndef | vfSkipEmit
			case lir.OpSymAddr:
				sym := fn.ValAuxSym(vid)
				if sym == "" {
					return nil, fmt.Errorf("llvm: %s %s OpSymAddr has empty symbol", fn.Spec.Sym, vid)
				}
				e.refExtGlobals[sym] = true
				if e.tlsGlobals[sym] {
					break
				}
				fs.valKind[idx] |= vkInlineSymAddr | vfSkipEmit
			case lir.OpStackAlloc:
				if fn.NumValueArgs(vid) == 0 {
					fs.valKind[idx] |= vfHoistedAlloca
					fs.hoistedAllocas = append(fs.hoistedAllocas, vid)
				}
			case lir.OpLandingPad:
				fs.hasEH = true
				if sym := fn.ValAuxSym(vid); sym != "" && fs.personality == "" {
					fs.personality = sym
				}
				if fn.ValType(vid).Kind() == lir.PhysPtr {
					if fs.lpadRawName == nil {
						fs.lpadRawName = make(map[int]string, 2)
					}
					fs.lpadRawName[idx] = fmt.Sprintf("%%v%d.lp", idx)
				}
			case lir.OpResume:
				fs.hasEH = true
			case lir.OpCall, lir.OpCallIndirect:
				fn.FillValue(vid, &valBuf)
				if err := e.prepareCABICallValue(fs, bi, bid, &valBuf); err != nil {
					return nil, err
				}
			}
		}
	}

	if fs.hasEH && fs.personality == "" {
		fs.personality = e.rt.defaultPersonality
	}
	if err := e.prepareFuncDebug(fs); err != nil {
		return nil, err
	}
	if fs.dbg != nil && len(fs.dbg.paramHomes) > 0 {
		// Allocate sparse override table only when -O0 -g param homed reloads
		// (emit_debug_loc.go) actively read/write fs.valExpr[id].
		fs.valExpr = make([]string, nVals)
	}
	if fs.unnamed {
		e.assignUnnamedSlots(fs)
	}
	return fs, nil
}

func (e *emitter) emitBlock(fs *funcState, bi int, bid lir.BlockID) error {
	fn := fs.fn
	fs.curBlockIdx = bi
	e.writeBlockDef(fs, bi)

	nBVals := fn.BlockNumValues(bid)
	var curVal lir.Value

	// 1. Emit all OpPhi instructions strictly at block start.
	var phiVals []lir.ValueID
	for vi := 0; vi < nBVals; vi++ {
		vid := fn.BlockValueID(bid, vi)
		if fn.ValOp(vid) != lir.OpPhi || fs.isSkipEmitVal(vid) {
			continue
		}
		if err := e.emitPhi(fs, bid, vid); err != nil {
			return err
		}
		if fs.dbg != nil {
			phiVals = append(phiVals, vid)
		}
	}
	for _, pvid := range phiVals {
		fn.FillValue(pvid, &curVal)
		if err := e.emitPostDefDebug(fs, &curVal); err != nil {
			return err
		}
	}

	// 2. Emit hoisted static stack allocations, C ABI entry unmarshaling, and debug prologue.
	if bi == 0 {
		for _, allocID := range fs.hoistedAllocas {
			e.emitStackAlloc(fs, allocID)
		}
		e.emitCABIAllocas(fs)
		e.emitDebugAllocas(fs)
		prolLoc := -1
		if fs.dbg != nil {
			prolLoc = fs.dbg.line0LocID
		}
		if err := e.emitWithDbgLoc(prolLoc, func() error {
			return e.emitCABIPrologue(fs)
		}); err != nil {
			return err
		}
		if err := e.emitDebugPrologue(fs); err != nil {
			return err
		}
	}

	// 3. Emit remaining instructions in block order.
	terminated := false
	lastInstLoc := -1
	for vi := 0; vi < nBVals; vi++ {
		vid := fn.BlockValueID(bid, vi)
		op := fn.ValOp(vid)
		if op == lir.OpPhi || fs.isSkipEmitVal(vid) || fs.isHoistedAllocaVal(vid) || fs.isInvokeCtrlVal(vid) {
			continue
		}
		fn.FillValue(vid, &curVal)
		locID := -1
		if fs.dbg != nil {
			locID = e.debugLocForValue(fs, &curVal)
		}
		var restore func()
		if fs.dbg != nil && len(fs.dbg.paramHomes) > 0 {
			if nArgs := fn.NumValueArgs(vid); nArgs > 0 {
				argIDs := make([]int, nArgs)
				for ai := 0; ai < nArgs; ai++ {
					argIDs[ai] = int(fn.ValueArg(vid, ai))
				}
				restore = e.reloadHomedParamArgs(fs, argIDs, locID)
			}
		}
		anchorCall := fs.outlineLocAnchors && locID >= 0 && curVal.Op != lir.OpInlineAsm &&
			valueNeedsLineTableDebugLoc(&curVal, false)
		if anchorCall && locID != lastInstLoc {
			e.emitOutlineLocAnchor(locID)
		}
		var term bool
		err := e.emitWithDbgLoc(locID, func() error {
			if curVal.Op == lir.OpSymAddr {
				return e.emitTLSSymAddr(fs, &curVal)
			}
			var ierr error
			term, ierr = e.emitInst(fs, &curVal)
			return ierr
		})
		lastInstLoc = locID
		if err == nil && anchorCall && curVal.InlSite > 0 && !term && curVal.Flags&FlagMustTail == 0 {
			// Skip the trailing inlined-range anchor when the next instruction is
			// a BlockRet terminator so sibling/tail-call optimization stays intact.
			if fn.BlockKind(bid) != lir.BlockRet || fs.hasLaterEmittedVal(bid, vi) {
				e.emitOutlineLocAnchor(locID)
			}
		}
		if restore != nil {
			restore()
		}
		if err != nil {
			return err
		}
		if !term && fs.dbg != nil {
			if err := e.emitPostDefDebug(fs, &curVal); err != nil {
				return err
			}
		}
		if term {
			terminated = true
			break
		}
	}

	// 4. Emit block terminator unless already terminated (e.g. OpResume).
	if !terminated {
		termLoc := -1
		if fs.dbg != nil {
			termLoc = e.debugLocForBlock(fs, fn.Block(bid))
			e.emitPhiParamReloadsForBlock(fs, bi, termLoc)
		}
		var restore func()
		if fs.dbg != nil && len(fs.dbg.paramHomes) > 0 {
			var argIDs []int
			if fn.BlockKind(bid) == lir.BlockInvoke && fn.BlockNumControls(bid) > 0 {
				ctrlID := fn.BlockControl(bid, 0)
				nArgs := fn.NumValueArgs(ctrlID)
				argIDs = make([]int, nArgs)
				for ai := 0; ai < nArgs; ai++ {
					argIDs[ai] = int(fn.ValueArg(ctrlID, ai))
				}
			} else if nCtrl := fn.BlockNumControls(bid); nCtrl > 0 {
				argIDs = make([]int, nCtrl)
				for ci := 0; ci < nCtrl; ci++ {
					argIDs[ci] = int(fn.BlockControl(bid, ci))
				}
			}
			restore = e.reloadHomedParamArgs(fs, argIDs, termLoc)
		}
		if fs.outlineLocAnchors && termLoc >= 0 && termLoc != lastInstLoc {
			e.emitOutlineLocAnchor(termLoc)
		}
		err := e.emitWithDbgLoc(termLoc, func() error {
			return e.emitTerminator(fs, bid)
		})
		if restore != nil {
			restore()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *emitter) emitPhi(fs *funcState, bid lir.BlockID, vid lir.ValueID) error {
	fn := fs.fn
	tyStr, err := e.llvmType(fn.ValTypeID(vid))
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, vid)
	e.out.WriteString(" = phi ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	nArgs := fn.NumValueArgs(vid)
	for k := 0; k < nArgs; k++ {
		if k > 0 {
			e.out.WriteString(", ")
		}
		argID := fn.ValueArg(vid, k)
		pred := int(fn.BlockPred(bid, k))
		e.out.WriteString("[ ")
		reloaded := ""
		if fs.dbg != nil && len(fs.dbg.phiReloadName) > 0 {
			key := (uint64(uint32(pred)) << 32) | uint64(uint32(argID))
			reloaded = fs.dbg.phiReloadName[key]
		}
		if reloaded != "" {
			e.out.WriteString(reloaded)
		} else {
			e.writeVal(fs, argID)
		}
		e.out.WriteString(", ")
		if split := fs.invokeSplitLabel[pred]; split != "" && fs.invokeSplitNorm[pred] == fs.curBlockIdx {
			e.out.WriteByte('%')
			e.out.WriteString(split)
		} else {
			e.writeBlockRef(fs, pred)
		}
		e.out.WriteString(" ]")
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStackAlloc(fs *funcState, vid lir.ValueID) {
	fn := fs.fn
	flags := fn.ValFlags(vid)
	auxInt := fn.ValAuxInt(vid)
	align := DecodeAlignFlag(flags)
	if align == 0 {
		size := auxInt
		switch {
		case e.rt.isWasm && size >= 8:
			// Wasm32 has 4-byte addresses but 8-byte Go words. Lowering
			// leaves word alignment implicit, including for WASI timestamps.
			align = 8
		case size >= e.rt.addrSize || size <= 0:
			align = e.rt.addrSize
		case size >= 4:
			align = 4
		case size >= 2:
			align = 2
		default:
			align = 1
		}
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, vid)
	e.out.WriteString(" = alloca ")
	if fn.NumValueArgs(vid) == 1 {
		argID := fn.ValueArg(vid, 0)
		argTy, _ := e.llvmType(fn.ValTypeID(argID))
		e.out.WriteString("i8, ")
		e.out.WriteString(argTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, argID)
	} else if auxInt > 0 {
		e.out.WriteByte('[')
		e.out.WriteInt(auxInt)
		e.out.WriteString(" x i8]")
	} else {
		e.out.WriteString("i8")
	}
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
}

func (e *emitter) emitTerminator(fs *funcState, bid lir.BlockID) error {
	fn := fs.fn
	switch fn.BlockKind(bid) {
	case lir.BlockPlain:
		e.out.WriteString("  br label ")
		e.writeBlockRef(fs, int(fn.BlockSucc(bid, 0)))
		e.out.WriteByte('\n')
		return nil

	case lir.BlockIf:
		condID := fn.BlockControl(bid, 0)
		condFlags := fn.ValFlags(condID)
		likely := condFlags&FlagLikely != 0
		unlikely := condFlags&FlagUnlikely != 0
		isExpect := fn.ValOp(condID) == lir.OpLLVMIntrinsic && fn.ValAuxSym(condID) == "llvm.expect.i1"
		if isExpect && fn.NumValueArgs(condID) == 2 {
			wantID := fn.ValueArg(condID, 1)
			if fn.ValOp(wantID) == lir.OpConstInt {
				wantInt := fn.ValAuxInt(wantID)
				likely, unlikely = wantInt != 0, wantInt == 0
			}
		}
		var expTmp string
		if likely != unlikely && !isExpect {
			const expectSym = "llvm.expect.i1"
			e.registerIntrinsic(expectSym, "i1", []string{"i1", "i1"}, nil)
			expTmp = fs.nextTmp("expect")
			want := "false"
			if likely {
				want = "true"
			}
			e.out.WriteString("  ")
			e.out.WriteString(expTmp)
			e.out.WriteString(" = call i1 ")
			e.writeQuoteSym(expectSym)
			e.out.WriteString("(i1 ")
			e.writeVal(fs, condID)
			e.out.WriteString(", i1 ")
			e.out.WriteString(want)
			e.out.WriteString(")\n")
		}
		e.out.WriteString("  br i1 ")
		if expTmp != "" {
			e.out.WriteString(expTmp)
		} else {
			e.writeVal(fs, condID)
		}
		e.out.WriteString(", label ")
		e.writeBlockRef(fs, int(fn.BlockSucc(bid, 0)))
		e.out.WriteString(", label ")
		e.writeBlockRef(fs, int(fn.BlockSucc(bid, 1)))
		if likely != unlikely {
			e.out.WriteString(", !prof !")
			e.out.WriteInt(int64(e.internBranchWeightsMD(likely)))
		}
		e.out.WriteByte('\n')
		return nil

	case lir.BlockSwitch:
		tagID := fn.BlockControl(bid, 0)
		tagTyID := fn.ValTypeID(tagID)
		tagTy, err := e.llvmType(tagTyID)
		if err != nil {
			return err
		}
		tagKind := fn.ValType(tagID).Kind()
		e.out.WriteString("  switch ")
		e.out.WriteString(tagTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, tagID)
		e.out.WriteString(", label ")
		e.writeBlockRef(fs, int(fn.BlockSucc(bid, 0)))
		e.out.WriteString(" [\n")
		nCases := fn.BlockNumSwitchCases(bid)
		for i := 0; i < nCases; i++ {
			if tagKind < lir.PhysI1 || tagKind > lir.PhysI64 {
				return fmt.Errorf("llvm: %s switch tag non-integer type %s", fn.Spec.Sym, tagKind)
			}
			e.out.WriteString("    ")
			e.out.WriteString(tagTy)
			e.out.WriteByte(' ')
			e.writeConstIntVal(tagKind, fn.BlockSwitchCase(bid, i))
			e.out.WriteString(", label ")
			e.writeBlockRef(fs, int(fn.BlockSucc(bid, 1+i)))
			e.out.WriteByte('\n')
		}
		e.out.WriteString("  ]\n")
		return nil

	case lir.BlockInvoke:
		ctrlID := fn.BlockControl(bid, 0)
		var callVal lir.Value
		fn.FillValue(ctrlID, &callVal)
		normBlk := int(fn.BlockSucc(bid, 0))
		unwBlk := int(fn.BlockSucc(bid, 1))
		switch callVal.Op {
		case lir.OpCall:
			return e.emitCall(fs, &callVal, true, normBlk, unwBlk)
		case lir.OpCallIndirect:
			return e.emitCallIndirect(fs, &callVal, true, normBlk, unwBlk)
		default:
			return fmt.Errorf("llvm: %s BlockInvoke unexpected control op %d", fn.Spec.Sym, callVal.Op)
		}

	case lir.BlockRet:
		if fs.cabiPlan != nil {
			return e.emitCABIRet(fs, bid)
		}
		n := fn.BlockNumControls(bid)
		switch n {
		case 0:
			e.out.WriteString("  ret void\n")
			return nil
		case 1:
			rvID := fn.BlockControl(bid, 0)
			rTy, err := e.llvmType(fn.ValTypeID(rvID))
			if err != nil {
				return err
			}
			e.out.WriteString("  ret ")
			e.out.WriteString(rTy)
			e.out.WriteByte(' ')
			e.writeVal(fs, rvID)
			e.out.WriteByte('\n')
			return nil
		default:
			retTy, err := e.funcReturnType(fn.Spec.Sig)
			if err != nil {
				return err
			}
			plan := e.cgu.PlanGoResultTuple(fs.fn.Spec.Sig.Results)
			agg := "poison"
			for i := 0; i < n; i++ {
				rvID := fn.BlockControl(bid, i)
				rTy, err := e.llvmType(fn.ValTypeID(rvID))
				if err != nil {
					return err
				}
				idx := i
				if i < len(plan.PhysIdx) {
					idx = plan.PhysIdx[i]
				}
				next := fs.nextTmp("ret")
				e.out.WriteString("  ")
				e.out.WriteString(next)
				e.out.WriteString(" = insertvalue ")
				e.out.WriteString(retTy)
				e.out.WriteByte(' ')
				e.out.WriteString(agg)
				e.out.WriteString(", ")
				e.out.WriteString(rTy)
				e.out.WriteByte(' ')
				e.writeVal(fs, rvID)
				e.out.WriteString(", ")
				e.out.WriteInt(int64(idx))
				e.out.WriteByte('\n')
				agg = next
			}
			e.out.WriteString("  ret ")
			e.out.WriteString(retTy)
			e.out.WriteByte(' ')
			e.out.WriteString(agg)
			e.out.WriteByte('\n')
			return nil
		}

	case lir.BlockUnreachable:
		e.out.WriteString("  unreachable\n")
		return nil

	default:
		return fmt.Errorf("llvm: %s unsupported BlockKind %s", fn.Spec.Sym, fn.BlockKind(bid))
	}
}
