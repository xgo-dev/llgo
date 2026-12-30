package llvm

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

type funcState struct {
	fn               *lir.Func
	cabiPlan         *cabi.Plan
	cabiCallPlans    map[int]*cabi.Plan
	cabiAllocas      []cabiAlloca
	cabiArrayElems   map[int][]string
	invokeSplitLabel map[int]string
	invokeSplitNorm  map[int]int
	curBlockIdx      int
	valExpr          []string
	isInlineVal      []bool
	isHoistedAlloca  []bool
	isInvokeCtrl     []bool
	lpadRawName      []string
	hoistedAllocas   []*lir.Value
	tlsGlobals       map[string]bool
	hasEH            bool
	personality      string
	tmpCounter       int
	dbg              *funcDebugState
}

func (fs *funcState) nextTmp(prefix string) string {
	fs.tmpCounter++
	return fmt.Sprintf("%%%s.%d", prefix, fs.tmpCounter)
}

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
		retTy, err = e.funcReturnType(fn.Spec.Sig)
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
		e.out.WriteString(quoteSym(fn.Spec.Sym))
		e.out.WriteByte('(')
		if cabiPlan != nil {
			e.emitCABIParamList(cabiPlan, false)
		} else if err := e.emitFuncParamList(fn.Spec.Sig, false); err != nil {
			return err
		}
		e.out.WriteByte(')')
		if attrID >= 0 {
			e.out.WriteString(" #")
			e.out.WriteString(strconv.Itoa(attrID))
		}
		e.out.WriteByte('\n')
		return nil
	}

	fs, err := e.prepareFuncState(fn, cabiPlan)
	if err != nil {
		return err
	}
	defSpec := fn.Spec
	if fs.hasEH {
		// Functions using invoke/landingpad must not simultaneously carry nounwind.
		defSpec.Attr &^= lir.AttrNoUnwind
	} else if e.rt.isEmbedded {
		// Bare-metal targets have no unwind runtime (__aeabi_unwind_cpp_pr0);
		// mark every non-EH definition (including reflectdata thunks) nounwind.
		defSpec.Attr |= lir.AttrNoUnwind
	}
	attrID, err := e.internFuncAttrGroup(&defSpec, true, fn)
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
	e.out.WriteString(quoteSym(fn.Spec.Sym))
	e.out.WriteByte('(')
	if cabiPlan != nil {
		e.emitCABIParamList(cabiPlan, true)
	} else if err := e.emitFuncParamList(fn.Spec.Sig, true); err != nil {
		return err
	}
	e.out.WriteByte(')')

	if attrID >= 0 {
		e.out.WriteString(" #")
		e.out.WriteString(strconv.Itoa(attrID))
	}
	if sec := e.funcSection(fn.Spec.Section); sec != "" {
		e.out.WriteString(" section \"")
		e.out.WriteString(escapeLLVMString(sec))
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
		e.out.WriteString(quoteSym(fs.personality))
	}
	if fs.dbg != nil {
		e.out.WriteString(" !dbg !")
		e.out.WriteString(strconv.Itoa(fs.dbg.spID))
	}
	e.out.WriteString(" {\n")
	if e.emitPCLNBoundsOverrideBody(fs) {
		e.out.WriteString("}\n")
		return nil
	}

	// Emit basic blocks.
	bid := fn.EntryBlock()
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		b := fn.Block(bid)
		if err := e.emitBlock(fs, bi, b); err != nil {
			return err
		}
		bid++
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
			e.out.WriteString(strconv.Itoa(i))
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
		fn:              fn,
		cabiPlan:        cabiPlan,
		valExpr:         make([]string, nVals),
		isInlineVal:     make([]bool, nVals),
		isHoistedAlloca: make([]bool, nVals),
		isInvokeCtrl:    make([]bool, nVals),
		lpadRawName:     make([]string, nVals),
	}
	e.prepareCABIFuncHeader(fs)
	for i := range e.cgu.Globals {
		if e.cgu.Globals[i].TLSModel != lir.TLSNone {
			if fs.tlsGlobals == nil {
				fs.tlsGlobals = make(map[string]bool, 4)
			}
			fs.tlsGlobals[e.cgu.Globals[i].Sym] = true
		}
	}

	bid := fn.EntryBlock()
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		b := fn.Block(bid)
		if b.Kind() == lir.BlockInvoke {
			fs.hasEH = true
			if b.NumControls() > 0 {
				ctrl := fn.Value(b.Control(0))
				fs.isInvokeCtrl[int(ctrl.ID)] = true
			}
		}
		for vi := 0; vi < b.NumValues(); vi++ {
			v := fn.Value(b.ValueID(vi))
			idx := int(v.ID)
			switch v.Op {
			case lir.OpPhi:
				if v.NumArgs() == 0 {
					fs.valExpr[idx] = "poison"
					fs.isInlineVal[idx] = true
				} else {
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				}
			case lir.OpParam:
				if fs.cabiPlan != nil {
					pIdx := int(v.AuxInt)
					pp, ok := fs.cabiPlan.ParamForLIRIndex(pIdx)
					if !ok {
						return nil, fmt.Errorf("llvm: %s %s OpParam index %d out of range", fn.Spec.Sym, v, pIdx)
					}
					switch pp.Kind {
					case cabi.PassIgnore:
						fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
					case cabi.PassDirect:
						fs.valExpr[idx] = "%p" + strconv.Itoa(pp.LLVMStart)
					case cabi.PassByVal, cabi.PassIndirect:
						if pp.IsLIRPtr {
							fs.valExpr[idx] = "%p" + strconv.Itoa(pp.LLVMStart)
						} else {
							fs.valExpr[idx] = "%cabi.param." + strconv.Itoa(pIdx)
						}
					case cabi.PassCoerce:
						if pp.IsLIRPtr {
							fs.valExpr[idx] = "%cabi.parg." + strconv.Itoa(pIdx)
						} else {
							fs.valExpr[idx] = "%cabi.param." + strconv.Itoa(pIdx)
						}
					}
				} else {
					pIdx := int(v.AuxInt)
					if e.omitZeroSizedGoParam(fn.Spec.Sig.CallConv, fn.Spec.Sig.Params, pIdx, v.TypeID) {
						fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
					} else {
						fs.valExpr[idx] = "%p" + strconv.FormatInt(v.AuxInt, 10)
					}
				}
				fs.isInlineVal[idx] = true
			case lir.OpConstInt:
				lit, err := formatConstInt(v.Type().Kind(), v.AuxInt)
				if err != nil {
					return nil, fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
				}
				fs.valExpr[idx] = lit
				fs.isInlineVal[idx] = true
			case lir.OpConstFloat:
				lit, err := formatConstFloat(v.Type().Kind(), v.AuxInt)
				if err != nil {
					return nil, fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
				}
				fs.valExpr[idx] = lit
				fs.isInlineVal[idx] = true
			case lir.OpConstNull:
				fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
				fs.isInlineVal[idx] = true
			case lir.OpConstZero:
				fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
				fs.isInlineVal[idx] = true
			case lir.OpUndef:
				fs.valExpr[idx] = "undef"
				fs.isInlineVal[idx] = true
			case lir.OpSymAddr:
				if v.AuxSym == "" {
					return nil, fmt.Errorf("llvm: %s %s OpSymAddr has empty symbol", fn.Spec.Sym, v)
				}
				e.refExtGlobals[v.AuxSym] = true
				if fs.tlsGlobals[v.AuxSym] {
					// Materialize thread-local global addresses via @llvm.threadlocal.address.p0
					// as a hoisted SSA value so LLVM CSEs and keeps the TLS base pointer in a
					// register across calls instead of rematerializing _tlv_get_addr on Darwin.
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
					break
				}
				expr := e.symDataPtrExpr(v.AuxSym)
				if v.AuxInt != 0 {
					expr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", expr, e.rt.addrIntType, v.AuxInt)
				}
				fs.valExpr[idx] = expr
				fs.isInlineVal[idx] = true
			case lir.OpStackAlloc:
				fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				if v.NumArgs() == 0 {
					fs.isHoistedAlloca[idx] = true
					fs.hoistedAllocas = append(fs.hoistedAllocas, v)
				}
			case lir.OpLandingPad:
				fs.hasEH = true
				if v.AuxSym != "" && fs.personality == "" {
					fs.personality = v.AuxSym
				}
				fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				if v.Type().Kind() == lir.PhysPtr {
					fs.lpadRawName[idx] = fmt.Sprintf("%%v%d.lp", idx)
				}
			case lir.OpResume:
				fs.hasEH = true
			case lir.OpCall, lir.OpCallIndirect:
				if v.Type().Kind() != lir.PhysVoid {
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				}
				if err := e.prepareCABICallValue(fs, bi, b, v); err != nil {
					return nil, err
				}
			default:
				if v.Type().Kind() != lir.PhysVoid {
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				}
			}
		}
		bid++
	}

	if fs.hasEH && fs.personality == "" {
		fs.personality = e.rt.defaultPersonality
	}
	if err := e.prepareFuncDebug(fs); err != nil {
		return nil, err
	}
	return fs, nil
}

func (e *emitter) emitBlock(fs *funcState, bi int, b *lir.Block) error {
	fs.curBlockIdx = bi
	e.out.WriteString(blockLabel(bi))
	e.out.WriteString(":\n")

	// 1. Emit all OpPhi instructions strictly at block start.
	var phiVals []*lir.Value
	for vi := 0; vi < b.NumValues(); vi++ {
		v := fs.fn.Value(b.ValueID(vi))
		if v.Op != lir.OpPhi || fs.isInlineVal[int(v.ID)] {
			continue
		}
		if err := e.emitPhi(fs, b, v); err != nil {
			return err
		}
		if fs.dbg != nil {
			phiVals = append(phiVals, v)
		}
	}
	for _, pv := range phiVals {
		if err := e.emitPostDefDebug(fs, pv); err != nil {
			return err
		}
	}

	// 2. Emit hoisted static stack allocations, C ABI entry unmarshaling, and debug prologue.
	if bi == 0 {
		for _, alloc := range fs.hoistedAllocas {
			e.emitStackAlloc(fs, alloc)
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
	for vi := 0; vi < b.NumValues(); vi++ {
		v := fs.fn.Value(b.ValueID(vi))
		idx := int(v.ID)
		if v.Op == lir.OpPhi || fs.isInlineVal[idx] || fs.isHoistedAlloca[idx] || fs.isInvokeCtrl[idx] {
			continue
		}
		locID := e.debugLocForValue(fs, v)
		var restore func()
		if fs.dbg != nil && len(fs.dbg.paramHomes) > 0 && v.NumArgs() > 0 {
			argIDs := make([]int, v.NumArgs())
			for ai := 0; ai < v.NumArgs(); ai++ {
				argIDs[ai] = int(v.ArgID(ai))
			}
			restore = e.reloadHomedParamArgs(fs, argIDs, locID)
		}
		var term bool
		err := e.emitWithDbgLoc(locID, func() error {
			if v.Op == lir.OpSymAddr {
				return e.emitTLSSymAddr(fs, v)
			}
			var ierr error
			term, ierr = e.emitInst(fs, v)
			return ierr
		})
		if restore != nil {
			restore()
		}
		if err != nil {
			return err
		}
		if !term {
			if err := e.emitPostDefDebug(fs, v); err != nil {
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
		termLoc := e.debugLocForBlock(fs, b)
		if fs.dbg != nil {
			e.emitPhiParamReloadsForBlock(fs, bi, termLoc)
		}
		var restore func()
		if fs.dbg != nil && len(fs.dbg.paramHomes) > 0 {
			var argIDs []int
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				cv := fs.fn.Value(b.Control(0))
				argIDs = make([]int, cv.NumArgs())
				for ai := 0; ai < cv.NumArgs(); ai++ {
					argIDs[ai] = int(cv.ArgID(ai))
				}
			} else if b.NumControls() > 0 {
				argIDs = make([]int, b.NumControls())
				for ci := 0; ci < b.NumControls(); ci++ {
					argIDs[ci] = int(b.Control(ci))
				}
			}
			restore = e.reloadHomedParamArgs(fs, argIDs, termLoc)
		}
		err := e.emitWithDbgLoc(termLoc, func() error {
			return e.emitTerminator(fs, b)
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

func (e *emitter) emitPhi(fs *funcState, b *lir.Block, v *lir.Value) error {
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = phi ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	for k := 0; k < v.NumArgs(); k++ {
		if k > 0 {
			e.out.WriteString(", ")
		}
		arg := v.Arg(k)
		pred := int(b.Pred(k))
		argExpr := fs.valExpr[int(arg.ID)]
		if fs.dbg != nil && len(fs.dbg.phiReloadName) > 0 {
			key := (uint64(uint32(pred)) << 32) | uint64(uint32(arg.ID))
			if name, ok := fs.dbg.phiReloadName[key]; ok {
				argExpr = name
			}
		}
		e.out.WriteString("[ ")
		e.out.WriteString(argExpr)
		e.out.WriteString(", %")
		if split := fs.invokeSplitLabel[pred]; split != "" && fs.invokeSplitNorm[pred] == fs.curBlockIdx {
			e.out.WriteString(split)
		} else {
			e.out.WriteString(blockLabel(pred))
		}
		e.out.WriteString(" ]")
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStackAlloc(fs *funcState, v *lir.Value) {
	align := DecodeAlignFlag(v.Flags)
	if align == 0 {
		size := v.AuxInt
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
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = alloca ")
	if v.NumArgs() == 1 {
		arg := v.Arg(0)
		argTy, _ := e.llvmType(arg.TypeID)
		e.out.WriteString("i8, ")
		e.out.WriteString(argTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(arg.ID)])
	} else if v.AuxInt > 0 {
		e.out.WriteByte('[')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteString(" x i8]")
	} else {
		e.out.WriteString("i8")
	}
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
}
func (e *emitter) emitTerminator(fs *funcState, b *lir.Block) error {
	switch b.Kind() {
	case lir.BlockPlain:
		e.out.WriteString("  br label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteByte('\n')
		return nil

	case lir.BlockIf:
		cond := fs.fn.Value(b.Control(0))
		condExpr := fs.valExpr[int(cond.ID)]
		likely := cond.Flags&FlagLikely != 0
		unlikely := cond.Flags&FlagUnlikely != 0
		isExpect := cond.Op == lir.OpLLVMIntrinsic && cond.AuxSym == "llvm.expect.i1"
		if isExpect && cond.NumArgs() == 2 {
			if wantV := cond.Arg(1); wantV.Op == lir.OpConstInt {
				likely, unlikely = wantV.AuxInt != 0, wantV.AuxInt == 0
			}
		}
		if likely != unlikely && !isExpect {
			const expectSym = "llvm.expect.i1"
			e.registerIntrinsic(expectSym, "i1", []string{"i1", "i1"}, nil)
			expTmp := fs.nextTmp("expect")
			want := "false"
			if likely {
				want = "true"
			}
			e.out.WriteString("  ")
			e.out.WriteString(expTmp)
			e.out.WriteString(" = call i1 ")
			e.out.WriteString(quoteSym(expectSym))
			e.out.WriteString("(i1 ")
			e.out.WriteString(condExpr)
			e.out.WriteString(", i1 ")
			e.out.WriteString(want)
			e.out.WriteString(")\n")
			condExpr = expTmp
		}
		e.out.WriteString("  br i1 ")
		e.out.WriteString(condExpr)
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(1))))
		if likely != unlikely {
			e.out.WriteString(", !prof !")
			e.out.WriteString(strconv.Itoa(e.internBranchWeightsMD(likely)))
		}
		e.out.WriteByte('\n')
		return nil

	case lir.BlockSwitch:
		tag := fs.fn.Value(b.Control(0))
		tagTy, err := e.llvmType(tag.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  switch ")
		e.out.WriteString(tagTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(tag.ID)])
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteString(" [\n")
		for i := 0; i < b.NumSwitchCases(); i++ {
			lit, err := formatConstInt(tag.Type().Kind(), b.SwitchCase(i))
			if err != nil {
				return err
			}
			e.out.WriteString("    ")
			e.out.WriteString(tagTy)
			e.out.WriteByte(' ')
			e.out.WriteString(lit)
			e.out.WriteString(", label %")
			e.out.WriteString(blockLabel(int(b.Succ(1 + i))))
			e.out.WriteByte('\n')
		}
		e.out.WriteString("  ]\n")
		return nil

	case lir.BlockInvoke:
		callVal := fs.fn.Value(b.Control(0))
		normBlk := int(b.Succ(0))
		unwBlk := int(b.Succ(1))
		switch callVal.Op {
		case lir.OpCall:
			return e.emitCall(fs, callVal, true, normBlk, unwBlk)
		case lir.OpCallIndirect:
			return e.emitCallIndirect(fs, callVal, true, normBlk, unwBlk)
		default:
			return fmt.Errorf("llvm: %s BlockInvoke unexpected control op %d", fs.fn.Spec.Sym, callVal.Op)
		}

	case lir.BlockRet:
		if fs.cabiPlan != nil {
			return e.emitCABIRet(fs, b)
		}
		n := b.NumControls()
		switch n {
		case 0:
			e.out.WriteString("  ret void\n")
			return nil
		case 1:
			rv := fs.fn.Value(b.Control(0))
			rTy, err := e.llvmType(rv.TypeID)
			if err != nil {
				return err
			}
			e.out.WriteString("  ret ")
			e.out.WriteString(rTy)
			e.out.WriteByte(' ')
			e.out.WriteString(fs.valExpr[int(rv.ID)])
			e.out.WriteByte('\n')
			return nil
		default:
			retTy, err := e.funcReturnType(fs.fn.Spec.Sig)
			if err != nil {
				return err
			}
			agg := "poison"
			for i := 0; i < n; i++ {
				rv := fs.fn.Value(b.Control(i))
				rTy, err := e.llvmType(rv.TypeID)
				if err != nil {
					return err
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
				e.out.WriteString(fs.valExpr[int(rv.ID)])
				e.out.WriteString(", ")
				e.out.WriteString(strconv.Itoa(i))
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
		return fmt.Errorf("llvm: %s unsupported BlockKind %s", fs.fn.Spec.Sym, b.Kind())
	}
}

func blockLabel(bi int) string {
	if bi == 0 {
		return "entry"
	}
	return "b" + strconv.Itoa(bi)
}
