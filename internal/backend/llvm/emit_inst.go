package llvm

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/lir"
)

// emitInst emits one physical SSA instruction and returns terminated=true if
// the emitted LLVM instruction itself terminates the basic block (OpResume).
func (e *emitter) emitInst(fs *funcState, v *lir.Value) (bool, error) {
	switch v.Op {
	case lir.OpStackAlloc:
		e.emitStackAlloc(fs, v.ID)
		return false, nil

	case lir.OpLoad:
		return false, e.emitLoad(fs, v)
	case lir.OpStore:
		return false, e.emitStore(fs, v)
	case lir.OpGEP:
		return false, e.emitGEP(fs, v)
	case lir.OpFieldPtr:
		return false, e.emitFieldPtr(fs, v)
	case lir.OpMemcpy:
		return false, e.emitMemTransfer(fs, v, "memcpy")
	case lir.OpMemmove:
		return false, e.emitMemTransfer(fs, v, "memmove")
	case lir.OpMemset:
		return false, e.emitMemset(fs, v)

	case lir.OpIAdd:
		return false, e.emitBinOp(fs, v, "add")
	case lir.OpISub:
		return false, e.emitBinOp(fs, v, "sub")
	case lir.OpIMul:
		return false, e.emitBinOp(fs, v, "mul")
	case lir.OpSDiv:
		return false, e.emitBinOp(fs, v, "sdiv")
	case lir.OpUDiv:
		return false, e.emitBinOp(fs, v, "udiv")
	case lir.OpSRem:
		return false, e.emitBinOp(fs, v, "srem")
	case lir.OpURem:
		return false, e.emitBinOp(fs, v, "urem")
	case lir.OpFAdd:
		return false, e.emitBinOp(fs, v, "fadd")
	case lir.OpFSub:
		return false, e.emitBinOp(fs, v, "fsub")
	case lir.OpFMul:
		return false, e.emitBinOp(fs, v, "fmul")
	case lir.OpFDiv:
		return false, e.emitBinOp(fs, v, "fdiv")
	case lir.OpFNeg:
		return false, e.emitFNeg(fs, v)
	case lir.OpAnd:
		return false, e.emitBinOp(fs, v, "and")
	case lir.OpOr:
		return false, e.emitBinOp(fs, v, "or")
	case lir.OpXor:
		return false, e.emitBinOp(fs, v, "xor")
	case lir.OpShl:
		return false, e.emitBinOp(fs, v, "shl")
	case lir.OpLShr:
		return false, e.emitBinOp(fs, v, "lshr")
	case lir.OpAShr:
		return false, e.emitBinOp(fs, v, "ashr")

	case lir.OpICmp:
		return false, e.emitICmp(fs, v)
	case lir.OpFCmp:
		return false, e.emitFCmp(fs, v)

	case lir.OpZExt:
		return false, e.emitCast(fs, v, "zext")
	case lir.OpSExt:
		return false, e.emitCast(fs, v, "sext")
	case lir.OpTrunc:
		return false, e.emitCast(fs, v, "trunc")
	case lir.OpFPToSI:
		return false, e.emitCast(fs, v, "fptosi")
	case lir.OpFPToUI:
		if e.opts.FloatToUint32Sat {
			return false, e.emitSatFPToUI(fs, v)
		}
		return false, e.emitCast(fs, v, "fptoui")
	case lir.OpSIToFP:
		return false, e.emitCast(fs, v, "sitofp")
	case lir.OpUIToFP:
		return false, e.emitCast(fs, v, "uitofp")
	case lir.OpFPExt:
		return false, e.emitCast(fs, v, "fpext")
	case lir.OpFPTrunc:
		if xfID, ok := fs.expF32Arg[v.ID]; ok {
			e.emitExpF32Call(fs, v, xfID)
			return false, nil
		}
		return false, e.emitCast(fs, v, "fptrunc")
	case lir.OpPtrToInt:
		return false, e.emitCast(fs, v, "ptrtoint")
	case lir.OpIntToPtr:
		return false, e.emitCast(fs, v, "inttoptr")
	case lir.OpBitCast:
		return false, e.emitCast(fs, v, "bitcast")

	case lir.OpSelect:
		return false, e.emitSelect(fs, v)
	case lir.OpSelectN:
		return false, e.emitSelectN(fs, v)
	case lir.OpInsertValue:
		return false, e.emitInsertValue(fs, v)

	case lir.OpAtomicLoad:
		return false, e.emitAtomicLoad(fs, v)
	case lir.OpAtomicStore:
		return false, e.emitAtomicStore(fs, v)
	case lir.OpAtomicRMW:
		return false, e.emitAtomicRMW(fs, v)
	case lir.OpAtomicCmpXchg:
		return false, e.emitAtomicCmpXchg(fs, v)
	case lir.OpFence:
		return false, e.emitFence(v)

	case lir.OpSIMD:
		return false, e.emitSIMD(fs, v)
	case lir.OpHWIntrinsic:
		return false, e.emitHWIntrinsic(fs, v)
	case lir.OpLLVMIntrinsic:
		return false, e.emitLLVMIntrinsic(fs, v)

	case lir.OpCall:
		return false, e.emitCall(fs, v, false, 0, 0)
	case lir.OpCallIndirect:
		return false, e.emitCallIndirect(fs, v, false, 0, 0)
	case lir.OpInlineAsm:
		return false, e.emitInlineAsm(fs, v)
	case lir.OpLandingPad:
		return false, e.emitLandingPad(fs, v)
	case lir.OpResume:
		return true, e.emitResume(fs, v)

	default:
		return false, fmt.Errorf("llvm: %s %s unsupported lir.Op %d", fs.fn.Spec.Sym, v, v.Op)
	}
}

func (e *emitter) emitLoad(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpLoad requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), e.cgu.Type(v.TypeID).Align())
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = load ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStore(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpStore requires 2 args (dst, val), got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	dstID := fn.ValueArg(v.ID, 0)
	valID := fn.ValueArg(v.ID, 1)
	valTyID := fn.ValTypeID(valID)
	valTy, err := e.llvmType(valTyID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), e.cgu.Type(valTyID).Align())
	e.out.WriteString("  store ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, valID)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, dstID)
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
	return nil
}

type gepIdxSpec struct {
	ty   string
	id   lir.ValueID // When expr == "", stream via e.writeVal(fs, id)
	expr string
}

func (e *emitter) emitGEPIndex(fs *funcState, v *lir.Value, argIdx int) (gepIdxSpec, error) {
	fn := fs.fn
	idxID := fn.ValueArg(v.ID, argIdx)
	idxTy, err := e.llvmType(fn.ValTypeID(idxID))
	if err != nil {
		return gepIdxSpec{}, err
	}
	if e.rt.addrSize == 4 && idxTy == "i64" {
		if fn.ValOp(idxID) == lir.OpConstInt {
			return gepIdxSpec{ty: "i32", expr: strconv.FormatInt(int64(int32(fn.ValAuxInt(idxID))), 10)}, nil
		}
		var tmp string
		if fs.unnamed {
			tmp = fs.nextTmp("gidx")
		} else {
			tmp = fmt.Sprintf("%%v%d.gidx%d", v.ID, argIdx)
		}
		e.out.WriteString("  ")
		e.out.WriteString(tmp)
		e.out.WriteString(" = trunc i64 ")
		e.writeVal(fs, idxID)
		e.out.WriteString(" to i32\n")
		return gepIdxSpec{ty: "i32", expr: tmp}, nil
	}
	return gepIdxSpec{ty: idxTy, id: idxID}, nil
}

func (e *emitter) emitGEP(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	if nArgs < 1 {
		return fmt.Errorf("llvm: %s %s OpGEP requires at least 1 arg, got 0", fn.Spec.Sym, v)
	}

	baseID := fn.ValueArg(v.ID, 0)
	if v.Flags&FlagTypedGEP != 0 {
		tid := lir.TypeID(v.AuxInt)
		if !e.cgu.ValidTypeID(tid) {
			return fmt.Errorf("llvm: %s %s FlagTypedGEP invalid TypeID %d", fn.Spec.Sym, v, v.AuxInt)
		}
		baseTy, err := e.llvmType(tid)
		if err != nil {
			return err
		}
		var stackIdxs [4]gepIdxSpec
		idxs := stackIdxs[:0]
		if nArgs-1 > len(stackIdxs) {
			idxs = make([]gepIdxSpec, 0, nArgs-1)
		}
		for i := 1; i < nArgs; i++ {
			spec, err := e.emitGEPIndex(fs, v, i)
			if err != nil {
				return err
			}
			idxs = append(idxs, spec)
		}
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = getelementptr ")
		if v.Flags&FlagInBounds != 0 {
			e.out.WriteString("inbounds ")
		}
		e.out.WriteString(baseTy)
		e.out.WriteString(", ptr ")
		e.writeVal(fs, baseID)
		for _, idx := range idxs {
			e.out.WriteString(", ")
			e.out.WriteString(idx.ty)
			e.out.WriteByte(' ')
			if idx.expr != "" {
				e.out.WriteString(idx.expr)
			} else {
				e.writeVal(fs, idx.id)
			}
		}
		e.out.WriteByte('\n')
		return nil
	}

	if nArgs == 1 {
		// Constant byte offset in AuxInt.
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = getelementptr ")
		if v.Flags&FlagInBounds != 0 {
			e.out.WriteString("inbounds ")
		}
		e.out.WriteString("i8, ptr ")
		e.writeVal(fs, baseID)
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteInt(v.AuxInt)
		e.out.WriteByte('\n')
		return nil
	}

	// Indexed GEP with byte stride in AuxInt (default stride 1).
	stride := v.AuxInt
	if stride <= 0 {
		stride = 1
	}
	var stackIdxs [4]gepIdxSpec
	idxs := stackIdxs[:0]
	if nArgs-1 > len(stackIdxs) {
		idxs = make([]gepIdxSpec, 0, nArgs-1)
	}
	for i := 1; i < nArgs; i++ {
		spec, err := e.emitGEPIndex(fs, v, i)
		if err != nil {
			return err
		}
		idxs = append(idxs, spec)
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}
	e.writeStrideType(stride)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, baseID)
	for _, idx := range idxs {
		e.out.WriteString(", ")
		e.out.WriteString(idx.ty)
		e.out.WriteByte(' ')
		if idx.expr != "" {
			e.out.WriteString(idx.expr)
		} else {
			e.writeVal(fs, idx.id)
		}
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) writeStrideType(stride int64) {
	switch stride {
	case 1:
		e.out.WriteString("i8")
	case 2:
		e.out.WriteString("i16")
	case 4:
		e.out.WriteString("i32")
	case 8:
		e.out.WriteString("i64")
	default:
		e.out.WriteByte('[')
		e.out.WriteInt(stride)
		e.out.WriteString(" x i8]")
	}
}

func (e *emitter) emitFieldPtr(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpFieldPtr requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}
	e.out.WriteString("i8, ptr ")
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteString(", ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteInt(v.AuxInt)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitBinOp(fs *funcState, v *lir.Value, mnem string) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s %s requires 2 args, got %d", fn.Spec.Sym, v, mnem, fn.NumValueArgs(v.ID))
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	if v.Flags&FlagContract != 0 && !fs.noContractVals[v.ID] && (v.Op == lir.OpFAdd || v.Op == lir.OpFSub || v.Op == lir.OpFMul) {
		e.out.WriteString(" contract")
	}
	e.out.WriteByte(' ')
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteString(", ")
	e.writeVal(fs, fn.ValueArg(v.ID, 1))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFNeg(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpFNeg requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = fneg ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitICmp(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpICmp requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseICmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized ICmp predicate %q", fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = icmpLLVMName(ICmpPred(v.AuxInt))
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
		}
	}
	a0 := fn.ValueArg(v.ID, 0)
	opTy, err := e.llvmType(fn.ValTypeID(a0))
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = icmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, a0)
	e.out.WriteString(", ")
	e.writeVal(fs, fn.ValueArg(v.ID, 1))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFCmp(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpFCmp requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseFCmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized FCmp predicate %q", fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = fcmpLLVMName(FCmpPred(v.AuxInt))
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
		}
	}
	a0 := fn.ValueArg(v.ID, 0)
	opTy, err := e.llvmType(fn.ValTypeID(a0))
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = fcmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, a0)
	e.out.WriteString(", ")
	e.writeVal(fs, fn.ValueArg(v.ID, 1))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitCast(fs *funcState, v *lir.Value, mnem string) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s %s requires 1 arg, got %d", fn.Spec.Sym, v, mnem, fn.NumValueArgs(v.ID))
	}
	argID := fn.ValueArg(v.ID, 0)
	srcTy, err := e.llvmType(fn.ValTypeID(argID))
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	e.out.WriteByte(' ')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, argID)
	e.out.WriteString(" to ")
	e.out.WriteString(dstTy)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSatFPToUI(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpFPToUI requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	argID := fn.ValueArg(v.ID, 0)
	argTyID := fn.ValTypeID(argID)
	srcTy, err := e.llvmType(argTyID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	srcSuf, err := e.intrinsicTypeSuffix(argTyID)
	if err != nil {
		return err
	}
	dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.fptoui.sat.%s.%s", dstSuf, srcSuf)
	e.registerIntrinsic(sym, dstTy, []string{srcTy}, nil)
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = call ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.writeQuoteSym(sym)
	e.out.WriteByte('(')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, argID)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitSelect(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 3 {
		return fmt.Errorf("llvm: %s %s OpSelect requires 3 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	condID := fn.ValueArg(v.ID, 0)
	tID := fn.ValueArg(v.ID, 1)
	fID := fn.ValueArg(v.ID, 2)
	condTy, err := e.llvmType(fn.ValTypeID(condID))
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = select ")
	e.out.WriteString(condTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, condID)
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, tID)
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, fID)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSelectN(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpSelectN requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	aggID := fn.ValueArg(v.ID, 0)
	aggTyID := fn.ValTypeID(aggID)
	aggTy, err := e.llvmType(aggTyID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	if e.cgu.Type(aggTyID).Kind() == lir.PhysVec {
		e.out.WriteString(" = extractelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, aggID)
		e.out.WriteString(", i32 ")
		e.out.WriteInt(v.AuxInt)
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = extractvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, aggID)
	e.out.WriteString(", ")
	e.out.WriteInt(v.AuxInt)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitInsertValue(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpInsertValue requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	aggID := fn.ValueArg(v.ID, 0)
	elemID := fn.ValueArg(v.ID, 1)
	aggTyID := fn.ValTypeID(aggID)
	aggTy, err := e.llvmType(aggTyID)
	if err != nil {
		return err
	}
	elemTy, err := e.llvmType(fn.ValTypeID(elemID))
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	if e.cgu.Type(aggTyID).Kind() == lir.PhysVec {
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, aggID)
		e.out.WriteString(", ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, elemID)
		e.out.WriteString(", i32 ")
		e.out.WriteInt(v.AuxInt)
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = insertvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, aggID)
	e.out.WriteString(", ")
	e.out.WriteString(elemTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, elemID)
	e.out.WriteString(", ")
	e.out.WriteInt(v.AuxInt)
	e.out.WriteByte('\n')
	return nil
}
