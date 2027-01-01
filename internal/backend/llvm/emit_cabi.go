package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

type cabiAlloca struct {
	name  string
	size  int64
	align int64
}

func resolveCABITarget(spec *target.Spec, rt resolvedTarget) cabi.Target {
	if spec == nil {
		return cabi.ResolveTarget(&target.Spec{Triple: rt.triple}, rt.addrSize)
	}
	eff := *spec
	if strings.TrimSpace(eff.Triple) == "" {
		eff.Triple = rt.triple
	}
	return cabi.ResolveTarget(&eff, rt.addrSize)
}

func (e *emitter) resolveCallConv(v *lir.Value, callSig lir.FuncSig, hasCallSig, checkAutoDecl bool) lir.CallConv {
	cc := lir.CallConv(v.AuxInt)
	if hasCallSig && callSig.CallConv != lir.CCGo {
		return callSig.CallConv
	}
	if checkAutoDecl && cc == lir.CCGo {
		if decl := e.autoFuncs[v.AuxSym]; decl != nil {
			return decl.callConv
		}
	}
	return cc
}

func (e *emitter) cabiPlanForFunc(fn *lir.Func) (*cabi.Plan, error) {
	if fn == nil || !e.cabiReg.NeedsCABI(fn.Spec.Sig.CallConv) {
		return nil, nil
	}
	if plan, ok := e.funcCABIPlans[fn.Spec.Sym]; ok {
		return plan, nil
	}
	plan, err := cabi.ComputePlanWithRegistry(e.cabiReg, e.cabiTarget, e.cgu, fn.Spec.Sig, e.compat.legacyNoCapture)
	if err != nil {
		return nil, fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}
	e.funcCABIPlans[fn.Spec.Sym] = plan
	return plan, nil
}

func (e *emitter) buildCallCABISig(v *lir.Value, cc lir.CallConv, callSig lir.FuncSig, hasCallSig, isIndirect bool) lir.FuncSig {
	if hasCallSig {
		sig := callSig
		if sig.CallConv == lir.CCGo {
			sig.CallConv = cc
		}
		hasLIRSRet := len(sig.Params) > 0 && sig.Params[0].IsSRet()
		if !hasLIRSRet && len(sig.Results) == 0 && v.Type().Kind() != lir.PhysVoid {
			sig.Results = []lir.TypeID{v.TypeID}
		}
		return sig
	}
	argBase := 0
	if isIndirect {
		argBase = 1
	}
	nArgs := max(v.NumArgs()-argBase, 0)
	params := make([]lir.ParamSpec, nArgs)
	for i := range nArgs {
		params[i] = lir.ParamSpec{TypeID: v.Arg(argBase + i).TypeID}
	}
	var results []lir.TypeID
	if v.Type().Kind() != lir.PhysVoid {
		results = []lir.TypeID{v.TypeID}
	}
	return lir.FuncSig{
		CallConv: cc,
		Params:   params,
		Results:  results,
	}
}

func sameCABIPlanParams(a, b *cabi.Plan) bool {
	if a == nil || b == nil || a.Variadic != b.Variadic || len(a.LLVMParams) != len(b.LLVMParams) {
		return false
	}
	for i := range a.LLVMParams {
		if a.LLVMParams[i].TypeStr != b.LLVMParams[i].TypeStr || a.LLVMParams[i].Attrs != b.LLVMParams[i].Attrs {
			return false
		}
	}
	return true
}

func (e *emitter) cabiPlanForCall(fn *lir.Func, v *lir.Value) (*cabi.Plan, error) {
	switch v.Op {
	case lir.OpCall:
		if callee := e.definedFuncs[v.AuxSym]; callee != nil {
			return e.cabiPlanForFunc(callee)
		}
		callSig, hasCallSig := fn.CallSig(v.ID)
		cc := e.resolveCallConv(v, callSig, hasCallSig, true)
		if !e.cabiReg.NeedsCABI(cc) {
			return nil, nil
		}
		if decl := e.autoFuncs[v.AuxSym]; decl != nil {
			if decl.cabiPlan != nil {
				return decl.cabiPlan, nil
			}
			if decl.variadic {
				return nil, nil
			}
		}
		sig := e.buildCallCABISig(v, cc, callSig, hasCallSig, false)
		return cabi.ComputePlanWithRegistry(e.cabiReg, e.cabiTarget, e.cgu, sig, e.compat.legacyNoCapture)

	case lir.OpCallIndirect:
		callSig, hasCallSig := fn.CallSig(v.ID)
		cc := e.resolveCallConv(v, callSig, hasCallSig, false)
		if !e.cabiReg.NeedsCABI(cc) {
			return nil, nil
		}
		sig := e.buildCallCABISig(v, cc, callSig, hasCallSig, true)
		return cabi.ComputePlanWithRegistry(e.cabiReg, e.cabiTarget, e.cgu, sig, e.compat.legacyNoCapture)
	}
	return nil, nil
}

func (e *emitter) emitCABIParamList(plan *cabi.Plan, withNames bool) {
	for i, lp := range plan.LLVMParams {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(lp.TypeStr)
		if lp.Attrs != "" {
			e.out.WriteByte(' ')
			e.out.WriteString(lp.Attrs)
		}
		if withNames {
			e.out.WriteString(" %p")
			e.out.WriteString(strconv.Itoa(i))
		}
	}
	if plan.Variadic {
		if len(plan.LLVMParams) > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("...")
	}
}

func (e *emitter) emitCABIAutoFuncDecl(sym string, plan *cabi.Plan) {
	e.out.WriteString("declare ")
	if e.isHiddenExtFunc(sym) {
		e.out.WriteString("hidden ")
	}
	if plan.LLVMCallConv != "" {
		e.out.WriteString(plan.LLVMCallConv)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(plan.Ret.LLVMRetHeader())
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.emitCABIParamList(plan, false)
	e.out.WriteString(")\n")
}

func (e *emitter) prepareCABIFuncHeader(fs *funcState) {
	if fs.cabiPlan == nil {
		return
	}
	t := fs.cabiPlan.Target
	for _, pp := range fs.cabiPlan.Params {
		if pp.Kind == cabi.PassCoerce {
			bufSz, bufAl := cabi.CoerceBufferLayout(t, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
			fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{
				name:  fmt.Sprintf("%%cabi.parg.%d", pp.LIRParamIdx),
				size:  bufSz,
				align: bufAl,
			})
		}
	}
	if fs.cabiPlan.Ret.Kind == cabi.RetCoerce {
		rp := fs.cabiPlan.Ret
		bufSz, bufAl := cabi.CoerceBufferLayout(t, rp.Size, rp.Align, rp.CoerceTypes, rp.CoerceOffsets)
		fs.cabiAllocas = append(fs.cabiAllocas, cabiAlloca{
			name:  "%cabi.ret",
			size:  bufSz,
			align: bufAl,
		})
	}
}

func (e *emitter) emitCABIAllocas(fs *funcState) {
	for _, a := range fs.cabiAllocas {
		e.out.WriteString("  ")
		e.out.WriteString(a.name)
		e.out.WriteString(" = alloca [")
		e.out.WriteString(strconv.FormatInt(max(a.size, 1), 10))
		e.out.WriteString(" x i8], align ")
		e.out.WriteString(strconv.FormatInt(max(a.align, 1), 10))
		e.out.WriteByte('\n')
	}
}

func (e *emitter) emitCABIByteGEP(fs *funcState, basePtr string, off int64) string {
	if off == 0 {
		return basePtr
	}
	tmp := fs.nextTmp("cabi.gep")
	e.out.WriteString("  ")
	e.out.WriteString(tmp)
	e.out.WriteString(" = getelementptr inbounds i8, ptr ")
	e.out.WriteString(basePtr)
	e.out.WriteString(", ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteString(strconv.FormatInt(off, 10))
	e.out.WriteByte('\n')
	return tmp
}

func (e *emitter) emitCABIMemsetZero(fs *funcState, dstPtr string, size, align int64) {
	if e.isNoRaceMemSafe(fs) {
		if size >= 0 && size <= noRaceMemInlineLimit {
			sym := "llvm.memset.inline.p0." + e.rt.addrIntType
			e.registerIntrinsic(sym, "void", []string{"ptr", "i8", e.rt.addrIntType, "i1"}, []bool{false, false, true, true})
			e.out.WriteString("  call void ")
			e.out.WriteString(quoteSym(sym))
			e.out.WriteString("(ptr align ")
			e.out.WriteString(strconv.FormatInt(max(align, 1), 10))
			e.out.WriteByte(' ')
			e.out.WriteString(dstPtr)
			e.out.WriteString(", i8 0, ")
			e.out.WriteString(e.rt.addrIntType)
			e.out.WriteByte(' ')
			e.out.WriteString(strconv.FormatInt(size, 10))
			e.out.WriteString(", i1 false)\n")
			return
		}
		sym := e.registerNoRaceMemHelper("memset", e.rt.addrIntType, e.rt.addrIntType, false)
		e.out.WriteString("  call void ")
		e.out.WriteString(quoteSym(sym))
		e.out.WriteString("(ptr ")
		e.out.WriteString(dstPtr)
		e.out.WriteString(", i8 0, ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(size, 10))
		e.out.WriteString(")\n")
		return
	}
	sym := "llvm.memset.p0." + e.rt.addrIntType
	e.registerIntrinsic(sym, "void", []string{"ptr", "i8", e.rt.addrIntType, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr align ")
	e.out.WriteString(strconv.FormatInt(max(align, 1), 10))
	e.out.WriteByte(' ')
	e.out.WriteString(dstPtr)
	e.out.WriteString(", i8 0, ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteString(strconv.FormatInt(size, 10))
	e.out.WriteString(", i1 false)\n")
}

func (e *emitter) emitCABIMemcpy(fs *funcState, dstPtr, srcPtr string, size, dstAlign, srcAlign int64) {
	if e.isNoRaceMemSafe(fs) {
		if size >= 0 && size <= noRaceMemInlineLimit {
			sym := "llvm.memcpy.inline.p0.p0." + e.rt.addrIntType
			e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", e.rt.addrIntType, "i1"}, []bool{false, false, true, true})
			e.out.WriteString("  call void ")
			e.out.WriteString(quoteSym(sym))
			e.out.WriteString("(ptr align ")
			e.out.WriteString(strconv.FormatInt(max(dstAlign, 1), 10))
			e.out.WriteByte(' ')
			e.out.WriteString(dstPtr)
			e.out.WriteString(", ptr align ")
			e.out.WriteString(strconv.FormatInt(max(srcAlign, 1), 10))
			e.out.WriteByte(' ')
			e.out.WriteString(srcPtr)
			e.out.WriteString(", ")
			e.out.WriteString(e.rt.addrIntType)
			e.out.WriteByte(' ')
			e.out.WriteString(strconv.FormatInt(size, 10))
			e.out.WriteString(", i1 false)\n")
			return
		}
		sym := e.registerNoRaceMemHelper("memcpy", e.rt.addrIntType, e.rt.addrIntType, false)
		e.out.WriteString("  call void ")
		e.out.WriteString(quoteSym(sym))
		e.out.WriteString("(ptr ")
		e.out.WriteString(dstPtr)
		e.out.WriteString(", ptr ")
		e.out.WriteString(srcPtr)
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(size, 10))
		e.out.WriteString(")\n")
		return
	}
	sym := "llvm.memcpy.p0.p0." + e.rt.addrIntType
	e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", e.rt.addrIntType, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr align ")
	e.out.WriteString(strconv.FormatInt(max(dstAlign, 1), 10))
	e.out.WriteByte(' ')
	e.out.WriteString(dstPtr)
	e.out.WriteString(", ptr align ")
	e.out.WriteString(strconv.FormatInt(max(srcAlign, 1), 10))
	e.out.WriteByte(' ')
	e.out.WriteString(srcPtr)
	e.out.WriteString(", ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteString(strconv.FormatInt(size, 10))
	e.out.WriteString(", i1 false)\n")
}

func (e *emitter) emitCABIPrologue(fs *funcState) error {
	if fs.cabiPlan == nil {
		return nil
	}
	t := fs.cabiPlan.Target
	sig := fs.fn.Spec.Sig
	for _, pp := range fs.cabiPlan.Params {
		skipLoad := fs.dbg != nil && fs.dbg.skipCABIParamLoad[pp.LIRParamIdx]
		switch pp.Kind {
		case cabi.PassByVal, cabi.PassIndirect:
			if pp.IsLIRPtr || skipLoad {
				continue
			}
			lirTyID := sig.Params[pp.LIRParamIdx].TypeID
			lirTyStr, err := e.llvmType(lirTyID)
			if err != nil {
				return err
			}
			al := min(max(pp.Align, 1), max(e.cgu.Type(lirTyID).Align(), 1))
			e.out.WriteString("  %cabi.param.")
			e.out.WriteString(strconv.Itoa(pp.LIRParamIdx))
			e.out.WriteString(" = load ")
			e.out.WriteString(lirTyStr)
			e.out.WriteString(", ptr %p")
			e.out.WriteString(strconv.Itoa(pp.LLVMStart))
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(max(al, 1), 10))
			e.out.WriteByte('\n')

		case cabi.PassCoerce:
			slot := fmt.Sprintf("%%cabi.parg.%d", pp.LIRParamIdx)
			_, bufAl := cabi.CoerceBufferLayout(t, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
			for ci, ct := range pp.CoerceTypes {
				off := pp.CoerceOffsets[ci]
				llvmIdx := pp.LLVMStart + ci
				if fs.dbg != nil && ct.Kind == cabi.CoerceArray && ct.Count > 1 {
					// Store element-wise when emitting debug info so the extracted
					// scalar pieces have real executable uses and survive LLVM -O2 DCE
					// for DW_OP_LLVM_fragment dbg.value tracking.
					elemCT := ct.ElemType()
					elemTy := elemCT.LLVMString()
					elemSz := elemCT.Size(e.rt.addrSize)
					elemAl := elemCT.Align(t)
					arrTy := ct.LLVMString()
					elems := make([]string, ct.Count)
					for ei := int64(0); ei < ct.Count; ei++ {
						tmp := fs.nextTmp("cabi.ae")
						e.out.WriteString("  ")
						e.out.WriteString(tmp)
						e.out.WriteString(" = extractvalue ")
						e.out.WriteString(arrTy)
						e.out.WriteString(" %p")
						e.out.WriteString(strconv.Itoa(llvmIdx))
						e.out.WriteString(", ")
						e.out.WriteString(strconv.FormatInt(ei, 10))
						e.out.WriteByte('\n')
						eOff := off + ei*elemSz
						p := e.emitCABIByteGEP(fs, slot, eOff)
						al := cabi.OffsetSafeAlign(bufAl, eOff, elemAl)
						e.out.WriteString("  store ")
						e.out.WriteString(elemTy)
						e.out.WriteByte(' ')
						e.out.WriteString(tmp)
						e.out.WriteString(", ptr ")
						e.out.WriteString(p)
						e.out.WriteString(", align ")
						e.out.WriteString(strconv.FormatInt(al, 10))
						e.out.WriteByte('\n')
						elems[ei] = tmp
					}
					if fs.cabiArrayElems == nil {
						fs.cabiArrayElems = make(map[int][]string)
					}
					fs.cabiArrayElems[llvmIdx] = elems
					continue
				}
				p := e.emitCABIByteGEP(fs, slot, off)
				al := cabi.OffsetSafeAlign(bufAl, off, ct.Align(t))
				e.out.WriteString("  store ")
				e.out.WriteString(ct.LLVMString())
				e.out.WriteString(" %p")
				e.out.WriteString(strconv.Itoa(llvmIdx))
				e.out.WriteString(", ptr ")
				e.out.WriteString(p)
				e.out.WriteString(", align ")
				e.out.WriteString(strconv.FormatInt(al, 10))
				e.out.WriteByte('\n')
			}
			if !pp.IsLIRPtr && !skipLoad {
				lirTyID := sig.Params[pp.LIRParamIdx].TypeID
				lirTyStr, err := e.llvmType(lirTyID)
				if err != nil {
					return err
				}
				al := min(bufAl, max(e.cgu.Type(lirTyID).Align(), 1))
				e.out.WriteString("  %cabi.param.")
				e.out.WriteString(strconv.Itoa(pp.LIRParamIdx))
				e.out.WriteString(" = load ")
				e.out.WriteString(lirTyStr)
				e.out.WriteString(", ptr ")
				e.out.WriteString(slot)
				e.out.WriteString(", align ")
				e.out.WriteString(strconv.FormatInt(max(al, 1), 10))
				e.out.WriteByte('\n')
			}
		}
	}
	return nil
}

func (e *emitter) emitCABIRet(fs *funcState, bid lir.BlockID) error {
	fn := fs.fn
	rp := fs.cabiPlan.Ret
	t := fs.cabiPlan.Target
	switch rp.Kind {
	case cabi.RetVoid:
		e.out.WriteString("  ret void\n")
		return nil

	case cabi.RetDirect:
		if fn.BlockNumControls(bid) != 1 {
			return fmt.Errorf("llvm: %s C ABI RetDirect expects 1 control, got %d", fn.Spec.Sym, fn.BlockNumControls(bid))
		}
		rvID := fn.BlockControl(bid, 0)
		e.out.WriteString("  ret ")
		e.out.WriteString(rp.LLVMRetTypeStr)
		e.out.WriteByte(' ')
		e.writeVal(fs, rvID)
		e.out.WriteByte('\n')
		return nil

	case cabi.RetSRet:
		if !rp.LIRHasSRet {
			nCtrl := fn.BlockNumControls(bid)
			for i := 0; i < nCtrl; i++ {
				rvID := fn.BlockControl(bid, i)
				rvTy := fn.ValType(rvID)
				if rvTy.Size() == 0 {
					continue
				}
				rTy, err := e.llvmType(fn.ValTypeID(rvID))
				if err != nil {
					return err
				}
				off := int64(0)
				if i < len(rp.ResultOffsets) {
					off = rp.ResultOffsets[i]
				}
				p := e.emitCABIByteGEP(fs, "%p0", off)
				al := cabi.OffsetSafeAlign(rp.Align, off, rvTy.Align())
				e.out.WriteString("  store ")
				e.out.WriteString(rTy)
				e.out.WriteByte(' ')
				e.writeVal(fs, rvID)
				e.out.WriteString(", ptr ")
				e.out.WriteString(p)
				e.out.WriteString(", align ")
				e.out.WriteInt(al)
				e.out.WriteByte('\n')
			}
		}
		e.out.WriteString("  ret void\n")
		return nil

	case cabi.RetCoerce:
		bufSz, bufAl := cabi.CoerceBufferLayout(t, rp.Size, rp.Align, rp.CoerceTypes, rp.CoerceOffsets)
		e.emitCABIMemsetZero(fs, "%cabi.ret", bufSz, bufAl)
		nCtrl := fn.BlockNumControls(bid)
		for i := 0; i < nCtrl; i++ {
			rvID := fn.BlockControl(bid, i)
			rvTy := fn.ValType(rvID)
			if rvTy.Size() == 0 {
				continue
			}
			rTy, err := e.llvmType(fn.ValTypeID(rvID))
			if err != nil {
				return err
			}
			off := int64(0)
			if i < len(rp.ResultOffsets) {
				off = rp.ResultOffsets[i]
			}
			p := e.emitCABIByteGEP(fs, "%cabi.ret", off)
			al := cabi.OffsetSafeAlign(bufAl, off, rvTy.Align())
			e.out.WriteString("  store ")
			e.out.WriteString(rTy)
			e.out.WriteByte(' ')
			e.writeVal(fs, rvID)
			e.out.WriteString(", ptr ")
			e.out.WriteString(p)
			e.out.WriteString(", align ")
			e.out.WriteInt(al)
			e.out.WriteByte('\n')
		}
		chunks := make([]string, len(rp.CoerceTypes))
		for ci, ct := range rp.CoerceTypes {
			off := rp.CoerceOffsets[ci]
			p := e.emitCABIByteGEP(fs, "%cabi.ret", off)
			al := cabi.OffsetSafeAlign(bufAl, off, ct.Align(t))
			tmp := fs.nextTmp("cabi.rc")
			e.out.WriteString("  ")
			e.out.WriteString(tmp)
			e.out.WriteString(" = load ")
			e.out.WriteString(ct.LLVMString())
			e.out.WriteString(", ptr ")
			e.out.WriteString(p)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(al, 10))
			e.out.WriteByte('\n')
			chunks[ci] = tmp
		}
		if len(chunks) == 1 {
			e.out.WriteString("  ret ")
			e.out.WriteString(rp.LLVMRetTypeStr)
			e.out.WriteByte(' ')
			e.out.WriteString(chunks[0])
			e.out.WriteByte('\n')
			return nil
		}
		agg := "poison"
		for ci, ct := range rp.CoerceTypes {
			next := fs.nextTmp("cabi.ragg")
			e.out.WriteString("  ")
			e.out.WriteString(next)
			e.out.WriteString(" = insertvalue ")
			e.out.WriteString(rp.LLVMRetTypeStr)
			e.out.WriteByte(' ')
			e.out.WriteString(agg)
			e.out.WriteString(", ")
			e.out.WriteString(ct.LLVMString())
			e.out.WriteByte(' ')
			e.out.WriteString(chunks[ci])
			e.out.WriteString(", ")
			e.out.WriteString(strconv.Itoa(ci))
			e.out.WriteByte('\n')
			agg = next
		}
		e.out.WriteString("  ret ")
		e.out.WriteString(rp.LLVMRetTypeStr)
		e.out.WriteByte(' ')
		e.out.WriteString(agg)
		e.out.WriteByte('\n')
		return nil

	default:
		return fmt.Errorf("llvm: %s unsupported C ABI RetKind %d", fs.fn.Spec.Sym, rp.Kind)
	}
}
