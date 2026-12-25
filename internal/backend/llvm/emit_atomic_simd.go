package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitAtomicLoad(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpAtomicLoad requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	ord, err := atomicOrderLLVMName(AtomicOrdering(v.AuxInt & 0xFF))
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), v.Type().Align())
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = load atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicStore(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicStore requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	ord, err := atomicOrderLLVMName(AtomicOrdering(v.AuxInt & 0xFF))
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), val.Type().Align())
	e.out.WriteString("  store atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicRMW(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicRMW requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}

	var rmwName string
	var ordEnum AtomicOrdering
	if v.AuxSym != "" {
		if n, ok := parseAtomicRMWSym(v.AuxSym); ok {
			rmwName = n
			ordEnum = AtomicOrdering(v.AuxInt & 0xFF)
		}
	}
	if rmwName == "" {
		var opEnum AtomicRMWOp
		opEnum, ordEnum = UnpackAtomicRMW(v.AuxInt)
		rmwName, err = atomicRMWLLVMName(opEnum)
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	ordName, err := atomicOrderLLVMName(ordEnum)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), val.Type().Align())

	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = atomicrmw ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(rmwName)
	e.out.WriteString(" ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ordName)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicCmpXchg(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 {
		return fmt.Errorf("llvm: %s %s OpAtomicCmpXchg requires 3 args (ptr, cmp, new), got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	cmpVal := v.Arg(1)
	newVal := v.Arg(2)
	valTy, err := e.llvmType(cmpVal.TypeID)
	if err != nil {
		return err
	}
	succOrd, failOrd := UnpackCmpXchgOrder(v.AuxInt)
	if err := ValidateCmpXchgOrder(succOrd, failOrd); err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	succName, err := atomicOrderLLVMName(succOrd)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	failName, err := atomicOrderLLVMName(failOrd)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), cmpVal.Type().Align())

	// LLVM cmpxchg always returns { T, i1 }. Support LIR result types:
	// - PhysVoid: discard result (emit only the cmpxchg instruction)
	// - PhysStruct ({ T, i1 }): emit directly into %vN
	// - PhysI1 (bool succeeded): extract field 1
	// - Scalar matching T (old value): extract field 0
	resKind := v.Type().Kind()
	extractIdx := -1
	rawName := fs.valExpr[int(v.ID)]
	switch resKind {
	case lir.PhysVoid:
		rawName = ""
	case lir.PhysStruct:
		// emit directly into %vN
	case lir.PhysI1:
		extractIdx = 1
		rawName = fs.nextTmp("cx")
	default:
		extractIdx = 0
		rawName = fs.nextTmp("cx")
	}

	e.out.WriteString("  ")
	if rawName != "" {
		e.out.WriteString(rawName)
		e.out.WriteString(" = ")
	}
	e.out.WriteString("cmpxchg ")
	if v.Flags&FlagWeakCmpXchg != 0 {
		e.out.WriteString("weak ")
	}
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString("ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(cmpVal.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(newVal.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(succName)
	e.out.WriteByte(' ')
	e.out.WriteString(failName)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')

	if extractIdx >= 0 {
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = extractvalue { ")
		e.out.WriteString(valTy)
		e.out.WriteString(", i1 } ")
		e.out.WriteString(rawName)
		e.out.WriteString(", ")
		e.out.WriteString(strconv.Itoa(extractIdx))
		e.out.WriteByte('\n')
	}
	return nil
}

func (e *emitter) emitFence(v *lir.Value) error {
	ord, err := atomicOrderLLVMName(AtomicOrdering(v.AuxInt & 0xFF))
	if err != nil {
		return fmt.Errorf("llvm: OpFence %s: %w", v, err)
	}
	e.out.WriteString("  fence ")
	e.out.WriteString(ord)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSIMD(fs *funcState, v *lir.Value) error {
	if v.AuxSym != "" {
		return e.emitLLVMIntrinsic(fs, v)
	}
	switch SIMDOp(v.AuxInt) {
	case SIMDAdd:
		return e.emitBinOp(fs, v, "add")
	case SIMDSub:
		return e.emitBinOp(fs, v, "sub")
	case SIMDMul:
		return e.emitBinOp(fs, v, "mul")
	case SIMDFAdd:
		return e.emitBinOp(fs, v, "fadd")
	case SIMDFSub:
		return e.emitBinOp(fs, v, "fsub")
	case SIMDFMul:
		return e.emitBinOp(fs, v, "fmul")
	case SIMDFDiv:
		return e.emitBinOp(fs, v, "fdiv")
	case SIMDAnd:
		return e.emitBinOp(fs, v, "and")
	case SIMDOr:
		return e.emitBinOp(fs, v, "or")
	case SIMDXor:
		return e.emitBinOp(fs, v, "xor")
	case SIMDShl:
		return e.emitBinOp(fs, v, "shl")
	case SIMDLShr:
		return e.emitBinOp(fs, v, "lshr")
	case SIMDAShr:
		return e.emitBinOp(fs, v, "ashr")
	case SIMDExtract:
		if v.NumArgs() != 2 {
			return fmt.Errorf("llvm: %s %s SIMDExtract requires 2 args", fs.fn.Spec.Sym, v)
		}
		vec := v.Arg(0)
		idx := v.Arg(1)
		vecTy, err := e.llvmType(vec.TypeID)
		if err != nil {
			return err
		}
		idxTy, err := e.llvmType(idx.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = extractelement ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(vec.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(idxTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(idx.ID)])
		e.out.WriteByte('\n')
		return nil
	case SIMDInsert:
		if v.NumArgs() != 3 {
			return fmt.Errorf("llvm: %s %s SIMDInsert requires 3 args", fs.fn.Spec.Sym, v)
		}
		vec := v.Arg(0)
		elem := v.Arg(1)
		idx := v.Arg(2)
		vecTy, err := e.llvmType(vec.TypeID)
		if err != nil {
			return err
		}
		elemTy, err := e.llvmType(elem.TypeID)
		if err != nil {
			return err
		}
		idxTy, err := e.llvmType(idx.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(vec.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(idxTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(idx.ID)])
		e.out.WriteByte('\n')
		return nil
	case SIMDSplat:
		if v.NumArgs() != 1 || v.Type().Kind() != lir.PhysVec {
			return fmt.Errorf("llvm: %s %s SIMDSplat requires 1 scalar arg and PhysVec result", fs.fn.Spec.Sym, v)
		}
		elem := v.Arg(0)
		vecTy, err := e.llvmType(v.TypeID)
		if err != nil {
			return err
		}
		elemTy, err := e.llvmType(elem.TypeID)
		if err != nil {
			return err
		}
		nLanes := v.Type().ArrayLen()
		insTmp := fs.nextTmp("splat")
		e.out.WriteString("  ")
		e.out.WriteString(insTmp)
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(vecTy)
		e.out.WriteString(" poison, ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", i32 0\n")
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = shufflevector ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(insTmp)
		e.out.WriteString(", ")
		e.out.WriteString(vecTy)
		e.out.WriteString(fmt.Sprintf(" poison, <%d x i32> zeroinitializer\n", nLanes))
		return nil
	default:
		return fmt.Errorf("llvm: %s %s unknown SIMDOp %d", fs.fn.Spec.Sym, v, v.AuxInt)
	}
}

func (e *emitter) emitHWIntrinsic(fs *funcState, v *lir.Value) error {
	base := strings.TrimPrefix(v.AuxSym, "llvm.")
	if base == "" {
		var err error
		base, err = hwIntrinsicBaseName(HWIntrinsic(v.AuxInt))
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}

	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}

	var sym string
	var paramTys []string
	var argStrs []string
	var immArgs []bool

	appendArgs := func() error {
		for i := 0; i < v.NumArgs(); i++ {
			a := v.Arg(i)
			at, err := e.llvmType(a.TypeID)
			if err != nil {
				return err
			}
			paramTys = append(paramTys, at)
			argStrs = append(argStrs, at+" "+fs.valExpr[int(a.ID)])
			immArgs = append(immArgs, false)
		}
		return nil
	}

	switch base {
	case "umul.full":
		return e.emitUMulFull(fs, v, retTy)
	case "trap", "debugtrap":
		sym = "llvm." + base
		if err := appendArgs(); err != nil {
			return err
		}
	case "ctlz", "cttz", "abs":
		suf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + suf
		if err := appendArgs(); err != nil {
			return err
		}
		if v.NumArgs() == 1 {
			paramTys = append(paramTys, "i1")
			argStrs = append(argStrs, "i1 false")
			immArgs = append(immArgs, true)
		} else if len(immArgs) >= 2 {
			immArgs[1] = true
		}
	case "fptoui.sat", "fptosi.sat":
		if v.NumArgs() != 1 {
			return fmt.Errorf("llvm: %s %s %s requires 1 arg", fs.fn.Spec.Sym, v, base)
		}
		dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		srcSuf, err := e.intrinsicTypeSuffix(v.Arg(0).TypeID)
		if err != nil {
			return err
		}
		sym = fmt.Sprintf("llvm.%s.%s.%s", base, dstSuf, srcSuf)
		if err := appendArgs(); err != nil {
			return err
		}
	case "sadd.with.overflow", "uadd.with.overflow",
		"ssub.with.overflow", "usub.with.overflow",
		"smul.with.overflow", "umul.with.overflow":
		if v.NumArgs() != 2 {
			return fmt.Errorf("llvm: %s %s %s requires 2 args", fs.fn.Spec.Sym, v, base)
		}
		argSuf, err := e.intrinsicTypeSuffix(v.Arg(0).TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + argSuf
		if err := appendArgs(); err != nil {
			return err
		}
	default:
		suf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + suf
		if err := appendArgs(); err != nil {
			return err
		}
	}

	e.registerIntrinsic(sym, retTy, paramTys, immArgs)

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(argStrs, ", "))
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitLLVMIntrinsic(fs *funcState, v *lir.Value) error {
	sym := strings.TrimSpace(v.AuxSym)
	if sym == "" {
		return fmt.Errorf("llvm: %s %s OpLLVMIntrinsic requires non-empty AuxSym", fs.fn.Spec.Sym, v)
	}
	if !strings.HasPrefix(sym, "llvm.") {
		sym = "llvm." + sym
	}
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	paramTys := make([]string, v.NumArgs())
	argStrs := make([]string, v.NumArgs())
	for i := 0; i < v.NumArgs(); i++ {
		a := v.Arg(i)
		at, err := e.llvmType(a.TypeID)
		if err != nil {
			return err
		}
		paramTys[i] = at
		argStrs[i] = at + " " + fs.valExpr[int(a.ID)]
	}
	e.registerIntrinsic(sym, retTy, paramTys, nil)

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(argStrs, ", "))
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitUMulFull(fs *funcState, v *lir.Value, retTy string) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s umul.full requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	a, b := v.Arg(0), v.Arg(1)
	if a.TypeID != b.TypeID {
		return fmt.Errorf("llvm: %s %s umul.full operand type mismatch", fs.fn.Spec.Sym, v)
	}
	var opTy, wideTy string
	var shiftBits int
	switch a.Type().Kind() {
	case lir.PhysI32:
		opTy, wideTy, shiftBits = "i32", "i64", 32
	case lir.PhysI64:
		opTy, wideTy, shiftBits = "i64", "i128", 64
	default:
		return fmt.Errorf("llvm: %s %s umul.full unsupported operand kind %s", fs.fn.Spec.Sym, v, a.Type().Kind())
	}
	aWide := fs.nextTmp("umul.a")
	bWide := fs.nextTmp("umul.b")
	prod := fs.nextTmp("umul.p")
	hiWide := fs.nextTmp("umul.hiw")
	hiVal := fs.nextTmp("umul.hi")
	loVal := fs.nextTmp("umul.lo")
	s0 := fs.nextTmp("umul.s0")

	fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", aWide, opTy, fs.valExpr[int(a.ID)], wideTy)
	fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", bWide, opTy, fs.valExpr[int(b.ID)], wideTy)
	fmt.Fprintf(&e.out, "  %s = mul nuw %s %s, %s\n", prod, wideTy, aWide, bWide)
	fmt.Fprintf(&e.out, "  %s = lshr %s %s, %d\n", hiWide, wideTy, prod, shiftBits)
	fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", hiVal, wideTy, hiWide, opTy)
	fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", loVal, wideTy, prod, opTy)
	fmt.Fprintf(&e.out, "  %s = insertvalue %s poison, %s %s, 0\n", s0, retTy, opTy, hiVal)
	fmt.Fprintf(&e.out, "  %s = insertvalue %s %s, %s %s, 1\n", fs.valExpr[int(v.ID)], retTy, s0, opTy, loVal)
	return nil
}
