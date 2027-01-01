package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) prepareCABICallValue(fs *funcState, bi int, bid lir.BlockID, v *lir.Value) error {
	plan, err := e.cabiPlanForCall(fs.fn, v)
	if err != nil {
		return err
	}
	if plan == nil {
		return nil
	}
	if fs.cabiCallPlans == nil {
		fs.cabiCallPlans = make(map[int]*cabi.Plan)
	}
	fs.cabiCallPlans[int(v.ID)] = plan

	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid && plan.Ret.Kind == cabi.RetVoid {
		fs.valKind[int(v.ID)] = (fs.valKind[int(v.ID)] &^ vkMask) | vkInlineZero | vfNoDefSlot
	}

	t := plan.Target
	if plan.Ret.HiddenSRet {
		fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{
			name:  fmt.Sprintf("%%cabi.call.%d.sret", v.ID),
			size:  max(plan.Ret.Size, 1),
			align: max(plan.Ret.Align, 1),
		})
	} else if plan.Ret.Kind == cabi.RetCoerce && e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		rp := plan.Ret
		bufSz, bufAl := cabi.CoerceBufferLayout(t, rp.Size, rp.Align, rp.CoerceTypes, rp.CoerceOffsets)
		fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{
			name:  fmt.Sprintf("%%cabi.call.%d.ret", v.ID),
			size:  bufSz,
			align: bufAl,
		})
	}

	argBase := 0
	if v.Op == lir.OpCallIndirect {
		argBase = 1
	}
	numActual := max(fs.fn.NumValueArgs(v.ID)-argBase, 0)
	for i := 0; i < len(plan.Params) && i < numActual; i++ {
		e.addCABICallArgAlloca(fs, int(v.ID), i, t, plan.Params[i])
	}
	for i := len(plan.Params); i < numActual; i++ {
		argTyID := fs.fn.ValTypeID(fs.fn.ValueArg(v.ID, argBase+i))
		vpp, err := cabi.ClassifyVariadicArgWithRegistry(e.cabiReg, t, plan.CallConv, e.cgu, argTyID, lir.SignUnknown)
		if err != nil {
			return err
		}
		e.addCABICallArgAlloca(fs, int(v.ID), i, t, vpp)
	}

	if fs.fn.BlockKind(bid) == lir.BlockInvoke && fs.fn.BlockNumControls(bid) > 0 && fs.fn.BlockControl(bid, 0) == v.ID {
		if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid && plan.Ret.NeedsPostCallUnmarshal() {
			if fs.invokeSplitLabel == nil {
				fs.invokeSplitLabel = make(map[int]string)
				fs.invokeSplitNorm = make(map[int]int)
			}
			fs.invokeSplitLabel[bi] = fmt.Sprintf("%s.cabi.%d", blockLabel(bi), v.ID)
			fs.invokeSplitNorm[bi] = int(fs.fn.BlockSucc(bid, 0))
		}
	}
	return nil
}

func (e *emitter) addCABICallArgAlloca(fs *funcState, vid, idx int, t cabi.Target, pp cabi.ParamPlan) {
	slot := fmt.Sprintf("%%cabi.call.%d.p%d", vid, idx)
	switch pp.Kind {
	case cabi.PassCoerce:
		bufSz, bufAl := cabi.CoerceBufferLayout(t, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
		fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{name: slot, size: bufSz, align: bufAl})
	case cabi.PassIndirect:
		fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{name: slot, size: max(pp.Size, 1), align: max(pp.Align, 1)})
	case cabi.PassByVal:
		if !pp.IsLIRPtr {
			fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{name: slot, size: max(pp.Size, 1), align: max(pp.Align, 1)})
		}
	}
}

func (e *emitter) marshalCABIArg(fs *funcState, vid, argIdx int, t cabi.Target, pp cabi.ParamPlan, llvmAttrs string, argVal *lir.Value, callArgs *[]string, usesAlloca *bool) error {
	valStr := e.valExprString(fs, argVal.ID)
	switch pp.Kind {
	case cabi.PassIgnore:
		return nil

	case cabi.PassDirect:
		if pp.PromotedTo == cabi.CoerceF64 {
			tmp := fs.nextTmp("cabi.va")
			e.out.WriteString("  ")
			e.out.WriteString(tmp)
			e.out.WriteString(" = fpext float ")
			e.out.WriteString(valStr)
			e.out.WriteString(" to double\n")
			*callArgs = append(*callArgs, "double "+tmp)
			return nil
		}
		if pp.PromotedTo == cabi.CoerceI16 {
			tmp := fs.nextTmp("cabi.va")
			e.out.WriteString("  ")
			e.out.WriteString(tmp)
			e.out.WriteString(" = zext i1 ")
			e.out.WriteString(valStr)
			e.out.WriteString(" to i16\n")
			if ext := pp.Ext.LLVMString(); ext != "" {
				*callArgs = append(*callArgs, "i16 "+ext+" "+tmp)
			} else {
				*callArgs = append(*callArgs, "i16 "+tmp)
			}
			return nil
		}
		if pp.PromotedTo == cabi.CoerceI32 {
			tmp := fs.nextTmp("cabi.va")
			e.out.WriteString("  ")
			e.out.WriteString(tmp)
			e.out.WriteString(" = zext i1 ")
			e.out.WriteString(valStr)
			e.out.WriteString(" to i32\n")
			if ext := pp.Ext.LLVMString(); ext != "" {
				*callArgs = append(*callArgs, "i32 "+ext+" "+tmp)
			} else {
				*callArgs = append(*callArgs, "i32 "+tmp)
			}
			return nil
		}
		at, err := e.llvmType(argVal.TypeID)
		if err != nil {
			return err
		}
		attrs := llvmAttrs
		if attrs == "" {
			if ext := pp.Ext.LLVMString(); ext != "" {
				attrs = ext
			}
		}
		if attrs != "" {
			*callArgs = append(*callArgs, at+" "+attrs+" "+valStr)
		} else {
			*callArgs = append(*callArgs, at+" "+valStr)
		}
		return nil

	case cabi.PassByVal:
		attrs := llvmAttrs
		if attrs == "" {
			sz := max(pp.Size, 1)
			if pp.Align > 1 {
				attrs = fmt.Sprintf("byval([%d x i8]) align %d", sz, pp.Align)
			} else {
				attrs = fmt.Sprintf("byval([%d x i8])", sz)
			}
		}
		if pp.IsLIRPtr {
			*callArgs = append(*callArgs, "ptr "+attrs+" "+valStr)
			return nil
		}
		*usesAlloca = true
		slot := fmt.Sprintf("%%cabi.call.%d.p%d", vid, argIdx)
		at, err := e.llvmType(argVal.TypeID)
		if err != nil {
			return err
		}
		al := min(max(pp.Align, 1), max(argVal.Type().Align(), 1))
		e.out.WriteString("  store ")
		e.out.WriteString(at)
		e.out.WriteByte(' ')
		e.out.WriteString(valStr)
		e.out.WriteString(", ptr ")
		e.out.WriteString(slot)
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(max(al, 1), 10))
		e.out.WriteByte('\n')
		*callArgs = append(*callArgs, "ptr "+attrs+" "+slot)
		return nil

	case cabi.PassIndirect:
		*usesAlloca = true
		slot := fmt.Sprintf("%%cabi.call.%d.p%d", vid, argIdx)
		al := max(pp.Align, 1)
		if pp.IsLIRPtr {
			e.emitCABIMemcpy(fs, slot, valStr, max(pp.Size, 1), al, 1)
		} else {
			at, err := e.llvmType(argVal.TypeID)
			if err != nil {
				return err
			}
			storeAl := min(al, max(argVal.Type().Align(), 1))
			e.out.WriteString("  store ")
			e.out.WriteString(at)
			e.out.WriteByte(' ')
			e.out.WriteString(valStr)
			e.out.WriteString(", ptr ")
			e.out.WriteString(slot)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(max(storeAl, 1), 10))
			e.out.WriteByte('\n')
		}
		if llvmAttrs != "" {
			*callArgs = append(*callArgs, "ptr "+llvmAttrs+" "+slot)
		} else {
			*callArgs = append(*callArgs, "ptr "+slot)
		}
		return nil

	case cabi.PassCoerce:
		*usesAlloca = true
		slot := fmt.Sprintf("%%cabi.call.%d.p%d", vid, argIdx)
		bufSz, bufAl := cabi.CoerceBufferLayout(t, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
		e.emitCABIMemsetZero(fs, slot, bufSz, bufAl)
		if pp.IsLIRPtr {
			e.emitCABIMemcpy(fs, slot, valStr, max(pp.Size, 1), bufAl, 1)
		} else {
			at, err := e.llvmType(argVal.TypeID)
			if err != nil {
				return err
			}
			storeAl := min(bufAl, max(argVal.Type().Align(), 1))
			e.out.WriteString("  store ")
			e.out.WriteString(at)
			e.out.WriteByte(' ')
			e.out.WriteString(valStr)
			e.out.WriteString(", ptr ")
			e.out.WriteString(slot)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(max(storeAl, 1), 10))
			e.out.WriteByte('\n')
		}
		for ci, ct := range pp.CoerceTypes {
			off := pp.CoerceOffsets[ci]
			p := e.emitCABIByteGEP(fs, slot, off)
			al := cabi.OffsetSafeAlign(bufAl, off, ct.Align(t))
			tmp := fs.nextTmp("cabi.pc")
			e.out.WriteString("  ")
			e.out.WriteString(tmp)
			e.out.WriteString(" = load ")
			e.out.WriteString(ct.LLVMString())
			e.out.WriteString(", ptr ")
			e.out.WriteString(p)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(al, 10))
			e.out.WriteByte('\n')
			if ci == 0 && len(pp.CoerceTypes) == 1 && llvmAttrs != "" {
				*callArgs = append(*callArgs, ct.LLVMString()+" "+llvmAttrs+" "+tmp)
			} else {
				*callArgs = append(*callArgs, ct.LLVMString()+" "+tmp)
			}
		}
		return nil

	default:
		return fmt.Errorf("llvm: unsupported C ABI PassKind %d", pp.Kind)
	}
}

func (e *emitter) emitCABIPostCallUnmarshal(fs *funcState, v *lir.Value, plan *cabi.Plan, rawRes string) error {
	if v.Type().Kind() == lir.PhysVoid {
		return nil
	}
	vTyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	vAlign := max(v.Type().Align(), 1)
	rp := plan.Ret
	t := plan.Target

	if rp.HiddenSRet {
		slot := fmt.Sprintf("%%cabi.call.%d.sret", v.ID)
		al := min(max(rp.Align, 1), vAlign)
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = load ")
		e.out.WriteString(vTyStr)
		e.out.WriteString(", ptr ")
		e.out.WriteString(slot)
		e.out.WriteString(", align ")
		e.out.WriteInt(max(al, 1))
		e.out.WriteByte('\n')
		return nil
	}

	if rp.Kind == cabi.RetCoerce {
		slot := fmt.Sprintf("%%cabi.call.%d.ret", v.ID)
		_, bufAl := cabi.CoerceBufferLayout(t, rp.Size, rp.Align, rp.CoerceTypes, rp.CoerceOffsets)
		if len(rp.CoerceTypes) == 1 {
			ct := rp.CoerceTypes[0]
			off := rp.CoerceOffsets[0]
			p := e.emitCABIByteGEP(fs, slot, off)
			al := cabi.OffsetSafeAlign(bufAl, off, ct.Align(t))
			e.out.WriteString("  store ")
			e.out.WriteString(ct.LLVMString())
			e.out.WriteByte(' ')
			e.out.WriteString(rawRes)
			e.out.WriteString(", ptr ")
			e.out.WriteString(p)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(al, 10))
			e.out.WriteByte('\n')
		} else {
			for ci, ct := range rp.CoerceTypes {
				piece := fs.nextTmp("cabi.re")
				e.out.WriteString("  ")
				e.out.WriteString(piece)
				e.out.WriteString(" = extractvalue ")
				e.out.WriteString(rp.LLVMRetTypeStr)
				e.out.WriteByte(' ')
				e.out.WriteString(rawRes)
				e.out.WriteString(", ")
				e.out.WriteString(strconv.Itoa(ci))
				e.out.WriteByte('\n')
				off := rp.CoerceOffsets[ci]
				p := e.emitCABIByteGEP(fs, slot, off)
				al := cabi.OffsetSafeAlign(bufAl, off, ct.Align(t))
				e.out.WriteString("  store ")
				e.out.WriteString(ct.LLVMString())
				e.out.WriteByte(' ')
				e.out.WriteString(piece)
				e.out.WriteString(", ptr ")
				e.out.WriteString(p)
				e.out.WriteString(", align ")
				e.out.WriteString(strconv.FormatInt(al, 10))
				e.out.WriteByte('\n')
			}
		}
		al := min(bufAl, vAlign)
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = load ")
		e.out.WriteString(vTyStr)
		e.out.WriteString(", ptr ")
		e.out.WriteString(slot)
		e.out.WriteString(", align ")
		e.out.WriteInt(max(al, 1))
		e.out.WriteByte('\n')
	}
	return nil
}

func (e *emitter) emitCABICall(fs *funcState, bi int, v *lir.Value, plan *cabi.Plan, isIndirect, isInvoke bool, normBlk, unwBlk int) error {
	argBase := 0
	if isIndirect {
		if v.NumArgs() < 1 {
			return fmt.Errorf("llvm: %s %s OpCallIndirect requires callee pointer arg", fs.fn.Spec.Sym, v)
		}
		argBase = 1
	} else if v.AuxSym == "" {
		return fmt.Errorf("llvm: %s %s OpCall requires non-empty AuxSym", fs.fn.Spec.Sym, v)
	}

	t := plan.Target
	callArgs := make([]string, 0, len(plan.LLVMParams)+4)
	usesAlloca := false

	if plan.Ret.HiddenSRet {
		usesAlloca = true
		slot := fmt.Sprintf("%%cabi.call.%d.sret", v.ID)
		sretAttrs := plan.LLVMParams[0].Attrs
		callArgs = append(callArgs, "ptr "+sretAttrs+" "+slot)
	}

	numActual := v.NumArgs() - argBase
	for i := 0; i < len(plan.Params) && i < numActual; i++ {
		pp := plan.Params[i]
		llvmAttrs := ""
		if pp.LLVMCount == 1 && pp.LLVMStart < len(plan.LLVMParams) {
			llvmAttrs = plan.LLVMParams[pp.LLVMStart].Attrs
		}
		if err := e.marshalCABIArg(fs, int(v.ID), i, t, pp, llvmAttrs, v.Arg(argBase+i), &callArgs, &usesAlloca); err != nil {
			return err
		}
	}
	for i := len(plan.Params); i < numActual; i++ {
		argVal := v.Arg(argBase + i)
		vpp, err := cabi.ClassifyVariadicArgWithRegistry(e.cabiReg, t, plan.CallConv, e.cgu, argVal.TypeID, lir.SignUnknown)
		if err != nil {
			return err
		}
		if err := e.marshalCABIArg(fs, int(v.ID), i, t, vpp, "", argVal, &callArgs, &usesAlloca); err != nil {
			return err
		}
	}

	calleeExpr := ""
	if isIndirect {
		calleeExpr = e.valExprString(fs, fs.fn.ValueArg(v.ID, 0))
		if e.rt.progAddrSpace != 0 {
			castTmp := fs.nextTmp("cabi.fnptr")
			fmt.Fprintf(&e.out, "  %s = addrspacecast ptr %s to ptr addrspace(%d)\n", castTmp, calleeExpr, e.rt.progAddrSpace)
			calleeExpr = castTmp
		}
	}

	needsUnmarshal := e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid && plan.Ret.NeedsPostCallUnmarshal()
	rawRes := ""
	e.out.WriteString("  ")
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid && plan.Ret.Kind != cabi.RetVoid && !plan.Ret.HiddenSRet {
		if plan.Ret.Kind == cabi.RetCoerce {
			rawRes = fmt.Sprintf("%%cabi.call.%d.raw", v.ID)
			e.out.WriteString(rawRes)
		} else {
			e.writeValDef(fs, v.ID)
		}
		e.out.WriteString(" = ")
	} else if fs.unnamed && e.cgu.Type(v.TypeID).Kind() == lir.PhysVoid && plan.Ret.Kind != cabi.RetVoid && !plan.Ret.HiddenSRet {
		fs.emittedSlot++
	}
	if isInvoke {
		e.out.WriteString("invoke ")
	} else {
		allowTail := plan.CallConv.Spec().AllowTailCall && !usesAlloca && !needsUnmarshal
		switch {
		case v.Flags&FlagMustTail != 0 && allowTail:
			e.out.WriteString("musttail call ")
		case v.Flags&FlagTail != 0 && allowTail:
			e.out.WriteString("tail call ")
		default:
			e.out.WriteString("call ")
		}
	}
	if plan.LLVMCallConv != "" {
		e.out.WriteString(plan.LLVMCallConv)
		e.out.WriteByte(' ')
	}
	if isIndirect && e.rt.progAddrSpace != 0 {
		if ext := plan.Ret.Ext.LLVMString(); ext != "" {
			e.out.WriteString(ext)
			e.out.WriteByte(' ')
		}
		fmt.Fprintf(&e.out, "addrspace(%d) ", e.rt.progAddrSpace)
		e.out.WriteString(plan.Ret.LLVMRetTypeStr)
	} else {
		e.out.WriteString(plan.Ret.LLVMRetHeader())
	}
	e.out.WriteByte(' ')
	if isIndirect || plan.Variadic {
		e.out.WriteByte('(')
		e.out.WriteString(plan.LLVMParamTypeList())
		e.out.WriteString(") ")
	}
	if isIndirect {
		e.out.WriteString(calleeExpr)
	} else {
		e.out.WriteString(quoteSym(v.AuxSym))
	}
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(callArgs, ", "))
	e.out.WriteByte(')')
	if v.Flags&FlagCold != 0 {
		e.out.WriteString(" cold")
	}
	if v.Flags&FlagNoInline != 0 {
		e.out.WriteString(" noinline")
	}
	if v.Flags&FlagNoUnwind != 0 {
		e.out.WriteString(" nounwind")
	}
	if isInvoke {
		if needsUnmarshal {
			splitLabel := fs.invokeSplitLabel[bi]
			e.out.WriteString("\n          to label %")
			e.out.WriteString(splitLabel)
			e.out.WriteString(" unwind label ")
			e.writeBlockRef(fs, unwBlk)
			e.out.WriteByte('\n')
			e.out.WriteString(splitLabel)
			e.out.WriteString(":\n")
			if err := e.emitCABIPostCallUnmarshal(fs, v, plan, rawRes); err != nil {
				return err
			}
			e.out.WriteString("  br label ")
			e.writeBlockRef(fs, normBlk)
			e.out.WriteByte('\n')
			return nil
		}
		e.out.WriteString("\n          to label ")
		e.writeBlockRef(fs, normBlk)
		e.out.WriteString(" unwind label ")
		e.writeBlockRef(fs, unwBlk)
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteByte('\n')
	if needsUnmarshal {
		return e.emitCABIPostCallUnmarshal(fs, v, plan, rawRes)
	}
	return nil
}
