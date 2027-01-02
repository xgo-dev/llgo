package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitAtomicLoad(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 1 {
		return fmt.Errorf("llvm: %s %s OpAtomicLoad requires 1 arg, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	ord, err := atomicOrderLLVMName(AtomicOrdering(v.AuxInt & 0xFF))
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), e.cgu.Type(v.TypeID).Align())
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = load atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicStore(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicStore requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	dstID := fn.ValueArg(v.ID, 0)
	valID := fn.ValueArg(v.ID, 1)
	valTyID := fn.ValTypeID(valID)
	valTy, err := e.llvmType(valTyID)
	if err != nil {
		return err
	}
	ord, err := atomicOrderLLVMName(AtomicOrdering(v.AuxInt & 0xFF))
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), e.cgu.Type(valTyID).Align())
	e.out.WriteString("  store atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, valID)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, dstID)
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicRMW(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicRMW requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	dstID := fn.ValueArg(v.ID, 0)
	valID := fn.ValueArg(v.ID, 1)
	valTyID := fn.ValTypeID(valID)
	valTy, err := e.llvmType(valTyID)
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
			return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
		}
	}
	ordName, err := atomicOrderLLVMName(ordEnum)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), e.cgu.Type(valTyID).Align())

	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = atomicrmw ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(rmwName)
	e.out.WriteString(" ptr ")
	e.writeVal(fs, dstID)
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, valID)
	e.out.WriteByte(' ')
	e.out.WriteString(ordName)
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicCmpXchg(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 3 {
		return fmt.Errorf("llvm: %s %s OpAtomicCmpXchg requires 3 args (ptr, cmp, new), got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	dstID := fn.ValueArg(v.ID, 0)
	cmpID := fn.ValueArg(v.ID, 1)
	newID := fn.ValueArg(v.ID, 2)
	cmpTyID := fn.ValTypeID(cmpID)
	valTy, err := e.llvmType(cmpTyID)
	if err != nil {
		return err
	}
	succOrd, failOrd := UnpackCmpXchgOrder(v.AuxInt)
	if err := ValidateCmpXchgOrder(succOrd, failOrd); err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	succName, err := atomicOrderLLVMName(succOrd)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	failName, err := atomicOrderLLVMName(failOrd)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), e.cgu.Type(cmpTyID).Align())

	// LLVM cmpxchg always returns { T, i1 }. Support LIR result types:
	// - PhysVoid: discard result (emit only the cmpxchg instruction)
	// - PhysStruct ({ T, i1 }): emit directly into v.ID
	// - PhysI1 (bool succeeded): extract field 1
	// - Scalar matching T (old value): extract field 0
	resKind := e.cgu.Type(v.TypeID).Kind()
	extractIdx := -1
	var rawName string
	switch resKind {
	case lir.PhysVoid:
		rawName = ""
		if fs.unnamed {
			// LLVM cmpxchg returns { T, i1 } and implicitly consumes an unnamed slot even when discarded.
			fs.emittedSlot++
		}
	case lir.PhysStruct:
		rawName = e.valDefString(fs, v.ID)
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
	e.writeVal(fs, dstID)
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, cmpID)
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, newID)
	e.out.WriteByte(' ')
	e.out.WriteString(succName)
	e.out.WriteByte(' ')
	e.out.WriteString(failName)
	e.out.WriteString(", align ")
	e.out.WriteInt(align)
	e.out.WriteByte('\n')

	if extractIdx >= 0 {
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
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
	if v.Flags&lir.FlagSingleThread != 0 {
		e.out.WriteString(`syncscope("singlethread") `)
	}
	e.out.WriteString(ord)
	e.out.WriteByte('\n')
	return nil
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
		fn := fs.fn
		nArgs := fn.NumValueArgs(v.ID)
		for i := 0; i < nArgs; i++ {
			aID := fn.ValueArg(v.ID, i)
			at, err := e.llvmType(fn.ValTypeID(aID))
			if err != nil {
				return err
			}
			paramTys = append(paramTys, at)
			argStrs = append(argStrs, at+" "+e.valExprString(fs, aID))
			immArgs = append(immArgs, false)
		}
		return nil
	}

	switch base {
	case "umul.full":
		return e.emitUMulFull(fs, v, retTy)
	case "udivrem.full":
		return e.emitUDivRemFull(fs, v, retTy)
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
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.writeQuoteSym(sym)
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(argStrs, ", "))
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitLLVMIntrinsic(fs *funcState, v *lir.Value) error {
	if fs.splitFMulAdd[v.ID] {
		return e.emitSplitFMulAdd(fs, v)
	}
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
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	paramTys := make([]string, nArgs)
	for i := 0; i < nArgs; i++ {
		at, err := e.llvmType(fn.ValTypeID(fn.ValueArg(v.ID, i)))
		if err != nil {
			return err
		}
		paramTys[i] = at
	}
	e.registerIntrinsic(sym, retTy, paramTys, nil)

	e.out.WriteString("  ")
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.writeQuoteSym(sym)
	e.out.WriteByte('(')
	for i := 0; i < nArgs; i++ {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(paramTys[i])
		e.out.WriteByte(' ')
		e.writeVal(fs, fn.ValueArg(v.ID, i))
	}
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitUMulFull(fs *funcState, v *lir.Value, retTy string) error {
	fn := fs.fn
	if fn.NumValueArgs(v.ID) != 2 {
		return fmt.Errorf("llvm: %s %s umul.full requires 2 args, got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	aID, bID := fn.ValueArg(v.ID, 0), fn.ValueArg(v.ID, 1)
	if fn.ValTypeID(aID) != fn.ValTypeID(bID) {
		return fmt.Errorf("llvm: %s %s umul.full operand type mismatch", fn.Spec.Sym, v)
	}
	var opTy, wideTy string
	var shiftBits int
	switch fn.ValType(aID).Kind() {
	case lir.PhysI32:
		opTy, wideTy, shiftBits = "i32", "i64", 32
	case lir.PhysI64:
		opTy, wideTy, shiftBits = "i64", "i128", 64
	default:
		return fmt.Errorf("llvm: %s %s umul.full unsupported operand kind %s", fn.Spec.Sym, v, fn.ValType(aID).Kind())
	}
	aWide := fs.nextTmp("umul.a")
	bWide := fs.nextTmp("umul.b")
	prod := fs.nextTmp("umul.p")
	hiWide := fs.nextTmp("umul.hiw")
	hiVal := fs.nextTmp("umul.hi")
	loVal := fs.nextTmp("umul.lo")
	s0 := fs.nextTmp("umul.s0")

	fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", aWide, opTy, e.valExprString(fs, aID), wideTy)
	fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", bWide, opTy, e.valExprString(fs, bID), wideTy)
	fmt.Fprintf(&e.out, "  %s = mul nuw %s %s, %s\n", prod, wideTy, aWide, bWide)
	fmt.Fprintf(&e.out, "  %s = lshr %s %s, %d\n", hiWide, wideTy, prod, shiftBits)
	fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", hiVal, wideTy, hiWide, opTy)
	fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", loVal, wideTy, prod, opTy)
	fmt.Fprintf(&e.out, "  %s = insertvalue %s poison, %s %s, 0\n", s0, retTy, opTy, hiVal)
	fmt.Fprintf(&e.out, "  %s = insertvalue %s %s, %s %s, 1\n", e.valDefString(fs, v.ID), retTy, s0, opTy, loVal)
	return nil
}

// emitUDivRemFull lowers HWUDivRemFull(hi, lo, y) -> { quo, rem } to a single
// x86-64 hardware 128-by-64 unsigned `divq` instruction. Callers in Stage 6
// guarantee y != 0 and hi < y before reaching this op so `divq` cannot #DE.
func (e *emitter) emitUDivRemFull(fs *funcState, v *lir.Value, retTy string) error {
	fn := fs.fn
	if !e.rt.isX86_64 {
		return fmt.Errorf("llvm: %s %s udivrem.full requires x86_64 target (triple=%s)", fn.Spec.Sym, v, e.rt.triple)
	}
	if fn.NumValueArgs(v.ID) != 3 {
		return fmt.Errorf("llvm: %s %s udivrem.full requires 3 args (hi, lo, y), got %d", fn.Spec.Sym, v, fn.NumValueArgs(v.ID))
	}
	hiID, loID, yID := fn.ValueArg(v.ID, 0), fn.ValueArg(v.ID, 1), fn.ValueArg(v.ID, 2)
	if fn.ValType(hiID).Kind() != lir.PhysI64 || fn.ValType(loID).Kind() != lir.PhysI64 || fn.ValType(yID).Kind() != lir.PhysI64 {
		return fmt.Errorf("llvm: %s %s udivrem.full requires i64 operands", fn.Spec.Sym, v)
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = call ")
	e.out.WriteString(retTy)
	e.out.WriteString(` asm "divq $4", "={ax},={dx},{ax},{dx},r,~{cc},~{dirflag},~{fpsr},~{flags}"(i64 `)
	e.writeVal(fs, loID)
	e.out.WriteString(", i64 ")
	e.writeVal(fs, hiID)
	e.out.WriteString(", i64 ")
	e.writeVal(fs, yID)
	e.out.WriteString(") nounwind memory(none)\n")
	return nil
}
