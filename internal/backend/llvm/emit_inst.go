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
		e.emitStackAlloc(fs, v)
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
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpLoad requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), v.Type().Align())
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = load ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStore(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpStore requires 2 args (dst, val), got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), val.Type().Align())
	e.out.WriteString("  store ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitGEPIndex(fs *funcState, v *lir.Value, argIdx int) (string, string, error) {
	idx := v.Arg(argIdx)
	idxTy, err := e.llvmType(idx.TypeID)
	if err != nil {
		return "", "", err
	}
	idxExpr := fs.valExpr[int(idx.ID)]
	if e.rt.addrSize == 4 && idxTy == "i64" {
		if idx.Op == lir.OpConstInt {
			return "i32", strconv.FormatInt(int64(int32(idx.AuxInt)), 10), nil
		}
		tmp := fmt.Sprintf("%s.gidx%d", fs.valExpr[int(v.ID)], argIdx)
		e.out.WriteString("  ")
		e.out.WriteString(tmp)
		e.out.WriteString(" = trunc i64 ")
		e.out.WriteString(idxExpr)
		e.out.WriteString(" to i32\n")
		return "i32", tmp, nil
	}
	return idxTy, idxExpr, nil
}

func (e *emitter) emitGEP(fs *funcState, v *lir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("llvm: %s %s OpGEP requires at least 1 arg, got 0", fs.fn.Spec.Sym, v)
	}

	base := v.Arg(0)
	if v.Flags&FlagTypedGEP != 0 {
		tid := lir.TypeID(v.AuxInt)
		if !e.cgu.ValidTypeID(tid) {
			return fmt.Errorf("llvm: %s %s FlagTypedGEP invalid TypeID %d", fs.fn.Spec.Sym, v, v.AuxInt)
		}
		baseTy, err := e.llvmType(tid)
		if err != nil {
			return err
		}
		type gepIdx struct{ ty, expr string }
		idxs := make([]gepIdx, 0, v.NumArgs()-1)
		for i := 1; i < v.NumArgs(); i++ {
			ty, expr, err := e.emitGEPIndex(fs, v, i)
			if err != nil {
				return err
			}
			idxs = append(idxs, gepIdx{ty: ty, expr: expr})
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = getelementptr ")
		if v.Flags&FlagInBounds != 0 {
			e.out.WriteString("inbounds ")
		}
		e.out.WriteString(baseTy)
		e.out.WriteString(", ptr ")
		e.out.WriteString(fs.valExpr[int(base.ID)])
		for _, idx := range idxs {
			e.out.WriteString(", ")
			e.out.WriteString(idx.ty)
			e.out.WriteByte(' ')
			e.out.WriteString(idx.expr)
		}
		e.out.WriteByte('\n')
		return nil
	}

	if v.NumArgs() == 1 {
		// Constant byte offset in AuxInt.
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = getelementptr ")
		if v.Flags&FlagInBounds != 0 {
			e.out.WriteString("inbounds ")
		}
		e.out.WriteString("i8, ptr ")
		e.out.WriteString(fs.valExpr[int(base.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}

	// Indexed GEP with byte stride in AuxInt (default stride 1).
	stride := v.AuxInt
	if stride <= 0 {
		stride = 1
	}
	type gepIdx struct{ ty, expr string }
	idxs := make([]gepIdx, 0, v.NumArgs()-1)
	for i := 1; i < v.NumArgs(); i++ {
		ty, expr, err := e.emitGEPIndex(fs, v, i)
		if err != nil {
			return err
		}
		idxs = append(idxs, gepIdx{ty: ty, expr: expr})
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}
	e.out.WriteString(strideType(stride))
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(base.ID)])
	for _, idx := range idxs {
		e.out.WriteString(", ")
		e.out.WriteString(idx.ty)
		e.out.WriteByte(' ')
		e.out.WriteString(idx.expr)
	}
	e.out.WriteByte('\n')
	return nil
}

func strideType(stride int64) string {
	switch stride {
	case 1:
		return "i8"
	case 2:
		return "i16"
	case 4:
		return "i32"
	case 8:
		return "i64"
	default:
		return fmt.Sprintf("[%d x i8]", stride)
	}
}

func (e *emitter) emitFieldPtr(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFieldPtr requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}
	e.out.WriteString("i8, ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitMemTransfer(fs *funcState, v *lir.Value, name string) error {
	if v.NumArgs() < 3 || v.NumArgs() > 4 {
		return fmt.Errorf("llvm: %s %s %s requires 3 or 4 args, got %d", fs.fn.Spec.Sym, v, name, v.NumArgs())
	}
	dst := v.Arg(0)
	src := v.Arg(1)
	n := v.Arg(2)
	lenTy, err := e.llvmType(n.TypeID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(n.TypeID)
	if err != nil {
		return err
	}
	volStr := "false"
	if v.NumArgs() == 4 {
		volStr = fs.valExpr[int(v.Arg(3).ID)]
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	if e.isNoRaceMemSafe(fs) {
		e.emitNoRaceMemTransfer(fs, name, dst, src, n, lenTy, lenSuf, volStr, align)
		return nil
	}
	sym := fmt.Sprintf("llvm.%s.p0.p0.%s", name, lenSuf)
	e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", lenTy, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(src.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitMemset(fs *funcState, v *lir.Value) error {
	if v.NumArgs() < 3 || v.NumArgs() > 4 {
		return fmt.Errorf("llvm: %s %s OpMemset requires 3 or 4 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	n := v.Arg(2)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	lenTy, err := e.llvmType(n.TypeID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(n.TypeID)
	if err != nil {
		return err
	}
	volStr := "false"
	if v.NumArgs() == 4 {
		volStr = fs.valExpr[int(v.Arg(3).ID)]
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	if e.isNoRaceMemSafe(fs) {
		e.emitNoRaceMemset(fs, dst, val, n, valTy, lenTy, lenSuf, volStr, align)
		return nil
	}
	sym := fmt.Sprintf("llvm.memset.p0.%s", lenSuf)
	e.registerIntrinsic(sym, "void", []string{"ptr", valTy, lenTy, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitBinOp(fs *funcState, v *lir.Value, mnem string) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s %s requires 2 args, got %d", fs.fn.Spec.Sym, v, mnem, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	if v.Flags&FlagContract != 0 && (v.Op == lir.OpFAdd || v.Op == lir.OpFSub || v.Op == lir.OpFMul) {
		e.out.WriteString(" contract")
	}
	e.out.WriteByte(' ')
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFNeg(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFNeg requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = fneg ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitICmp(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpICmp requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseICmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized ICmp predicate %q", fs.fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = icmpLLVMName(ICmpPred(v.AuxInt))
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	opTy, err := e.llvmType(v.Arg(0).TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = icmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFCmp(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpFCmp requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseFCmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized FCmp predicate %q", fs.fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = fcmpLLVMName(FCmpPred(v.AuxInt))
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	opTy, err := e.llvmType(v.Arg(0).TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = fcmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitCast(fs *funcState, v *lir.Value, mnem string) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s %s requires 1 arg, got %d", fs.fn.Spec.Sym, v, mnem, v.NumArgs())
	}
	arg := v.Arg(0)
	srcTy, err := e.llvmType(arg.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	e.out.WriteByte(' ')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(arg.ID)])
	e.out.WriteString(" to ")
	e.out.WriteString(dstTy)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSatFPToUI(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFPToUI requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	arg := v.Arg(0)
	srcTy, err := e.llvmType(arg.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	srcSuf, err := e.intrinsicTypeSuffix(arg.TypeID)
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
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = call ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(arg.ID)])
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitSelect(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 {
		return fmt.Errorf("llvm: %s %s OpSelect requires 3 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	cond := v.Arg(0)
	tVal := v.Arg(1)
	fVal := v.Arg(2)
	condTy, err := e.llvmType(cond.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = select ")
	e.out.WriteString(condTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(cond.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(tVal.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(fVal.ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSelectN(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpSelectN requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	agg := v.Arg(0)
	aggTy, err := e.llvmType(agg.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	if agg.Type().Kind() == lir.PhysVec {
		e.out.WriteString(" = extractelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(agg.ID)])
		e.out.WriteString(", i32 ")
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = extractvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(agg.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitInsertValue(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpInsertValue requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	agg := v.Arg(0)
	elem := v.Arg(1)
	aggTy, err := e.llvmType(agg.TypeID)
	if err != nil {
		return err
	}
	elemTy, err := e.llvmType(elem.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	if agg.Type().Kind() == lir.PhysVec {
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(agg.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", i32 ")
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = insertvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(agg.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(elemTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(elem.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}
