package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitSIMD(fs *funcState, v *lir.Value) error {
	op := SIMDOp(v.AuxInt)
	switch op {
	case SIMDShuffle:
		return e.emitSIMDShuffle(fs, v)
	case SIMDConstIntVec:
		return e.emitSIMDConstIntVec(fs, v)
	case SIMDMaskToBits:
		return e.emitSIMDMaskToBits(fs, v)
	case SIMDMaskFromBits:
		return e.emitSIMDMaskFromBits(fs, v)
	case SIMDMaskedLoad:
		return e.emitSIMDMaskedLoad(fs, v)
	case SIMDMaskedStore:
		return e.emitSIMDMaskedStore(fs, v)
	case SIMDMaskedExpandLoad:
		return e.emitSIMDMaskedExpandLoad(fs, v)
	case SIMDCompress:
		return e.emitSIMDCompress(fs, v)
	case SIMDReduceAdd:
		return e.emitSIMDReduce(fs, v, "add")
	case SIMDReduceSMin:
		return e.emitSIMDReduce(fs, v, "smin")
	case SIMDReduceSMax:
		return e.emitSIMDReduce(fs, v, "smax")
	case SIMDReduceUMin:
		return e.emitSIMDReduce(fs, v, "umin")
	case SIMDReduceUMax:
		return e.emitSIMDReduce(fs, v, "umax")
	case SIMDReduceFMin:
		return e.emitSIMDReduce(fs, v, "fminimum")
	case SIMDReduceFMax:
		return e.emitSIMDReduce(fs, v, "fmaximum")
	case SIMDReduceOr:
		return e.emitSIMDReduce(fs, v, "or")
	case SIMDReduceAnd:
		return e.emitSIMDReduce(fs, v, "and")
	case SIMDClmul:
		return e.emitSIMDClmul(fs, v)
	case SIMDExtractSubvec:
		return e.emitSIMDExtractSubvec(fs, v)
	case SIMDInsertSubvec:
		return e.emitSIMDInsertSubvec(fs, v)
	}
	if v.AuxSym != "" {
		return e.emitLLVMIntrinsic(fs, v)
	}
	switch op {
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
		fmt.Fprintf(&e.out, "  %s = extractelement %s %s, %s %s\n",
			e.valDefString(fs, v.ID), vecTy, e.valExprString(fs, vec.ID), idxTy, e.valExprString(fs, idx.ID))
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
		fmt.Fprintf(&e.out, "  %s = insertelement %s %s, %s %s, %s %s\n",
			e.valDefString(fs, v.ID), vecTy, e.valExprString(fs, vec.ID), elemTy, e.valExprString(fs, elem.ID), idxTy, e.valExprString(fs, idx.ID))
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
		fmt.Fprintf(&e.out, "  %s = insertelement %s poison, %s %s, i32 0\n",
			insTmp, vecTy, elemTy, e.valExprString(fs, elem.ID))
		fmt.Fprintf(&e.out, "  %s = shufflevector %s %s, %s poison, <%d x i32> zeroinitializer\n",
			e.valDefString(fs, v.ID), vecTy, insTmp, vecTy, nLanes)
		return nil
	default:
		return fmt.Errorf("llvm: %s %s unknown SIMDOp %d", fs.fn.Spec.Sym, v, v.AuxInt)
	}
}

func (e *emitter) emitSIMDShuffle(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 || v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDShuffle requires 2 vector args and PhysVec result", fs.fn.Spec.Sym, v)
	}
	a, b := v.Arg(0), v.Arg(1)
	if a.TypeID != b.TypeID || a.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDShuffle operands must have matching PhysVec type", fs.fn.Spec.Sym, v)
	}
	srcTy, err := e.llvmType(a.TypeID)
	if err != nil {
		return err
	}
	parts := strings.Split(strings.TrimSpace(v.AuxSym), ",")
	nLanes := int(v.Type().ArrayLen())
	if len(parts) != nLanes {
		return fmt.Errorf("llvm: %s %s SIMDShuffle mask len %d != result lanes %d", fs.fn.Spec.Sym, v, len(parts), nLanes)
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = shufflevector ")
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, a.ID)
	e.out.WriteString(", ")
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, b.ID)
	e.out.WriteString(fmt.Sprintf(", <%d x i32> <", nLanes))
	for i, p := range parts {
		if i > 0 {
			e.out.WriteString(", ")
		}
		tok := strings.TrimSpace(p)
		if tok == "poison" || tok == "undef" {
			e.out.WriteString("i32 poison")
		} else {
			idx, err := strconv.Atoi(tok)
			if err != nil {
				return fmt.Errorf("llvm: %s %s invalid shuffle index %q", fs.fn.Spec.Sym, v, tok)
			}
			e.out.WriteString("i32 ")
			e.out.WriteString(strconv.Itoa(idx))
		}
	}
	e.out.WriteString(">\n")
	return nil
}

func (e *emitter) emitSIMDConstIntVec(fs *funcState, v *lir.Value) error {
	if v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDConstIntVec requires PhysVec result", fs.fn.Spec.Sym, v)
	}
	vecTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	elem := v.Type().Elem()
	elemTy, err := e.llvmType(elem.ID())
	if err != nil {
		return err
	}
	parts := strings.Split(strings.TrimSpace(v.AuxSym), ",")
	nLanes := int(v.Type().ArrayLen())
	if len(parts) != nLanes {
		return fmt.Errorf("llvm: %s %s SIMDConstIntVec len %d != %d", fs.fn.Spec.Sym, v, len(parts), nLanes)
	}
	var lit strings.Builder
	lit.WriteByte('<')
	for i, p := range parts {
		if i > 0 {
			lit.WriteString(", ")
		}
		val, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			return fmt.Errorf("llvm: %s %s invalid SIMDConstIntVec lane %q", fs.fn.Spec.Sym, v, p)
		}
		formatted, err := formatConstInt(elem.Kind(), val)
		if err != nil {
			return err
		}
		lit.WriteString(elemTy)
		lit.WriteByte(' ')
		lit.WriteString(formatted)
	}
	lit.WriteByte('>')
	fmt.Fprintf(&e.out, "  %s = bitcast %s %s to %s\n", e.valDefString(fs, v.ID), vecTy, lit.String(), vecTy)
	return nil
}

func (e *emitter) emitSIMDMaskToBits(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 || v.Arg(0).Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDMaskToBits requires 1 PhysVec arg", fs.fn.Spec.Sym, v)
	}
	src := v.Arg(0)
	srcTy, err := e.llvmType(src.TypeID)
	if err != nil {
		return err
	}
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	nLanes := int(src.Type().ArrayLen())
	retBits := int(v.Type().Size() * 8)
	var cmpTmp string
	if src.Type().Elem().Kind() == lir.PhysI1 {
		cmpTmp = e.valExprString(fs, src.ID)
	} else {
		cmpTmp = fs.nextTmp("m2b.cmp")
		fmt.Fprintf(&e.out, "  %s = icmp slt %s %s, zeroinitializer\n", cmpTmp, srcTy, e.valExprString(fs, src.ID))
	}
	bitTy := fmt.Sprintf("i%d", nLanes)
	if nLanes == retBits {
		fmt.Fprintf(&e.out, "  %s = bitcast <%d x i1> %s to %s\n", e.valDefString(fs, v.ID), nLanes, cmpTmp, retTy)
		return nil
	}
	rawTmp := fs.nextTmp("m2b.raw")
	fmt.Fprintf(&e.out, "  %s = bitcast <%d x i1> %s to %s\n", rawTmp, nLanes, cmpTmp, bitTy)
	if nLanes < retBits {
		fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", e.valDefString(fs, v.ID), bitTy, rawTmp, retTy)
	} else {
		fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", e.valDefString(fs, v.ID), bitTy, rawTmp, retTy)
	}
	return nil
}

func (e *emitter) emitSIMDMaskFromBits(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 || v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDMaskFromBits requires 1 scalar arg and PhysVec result", fs.fn.Spec.Sym, v)
	}
	src := v.Arg(0)
	srcTy, err := e.llvmType(src.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	nLanes := int(v.Type().ArrayLen())
	srcBits := int(src.Type().Size() * 8)
	bitTy := fmt.Sprintf("i%d", nLanes)
	bitsVal := e.valExprString(fs, src.ID)
	if srcBits > nLanes {
		tTmp := fs.nextTmp("b2m.tr")
		fmt.Fprintf(&e.out, "  %s = trunc %s %s to %s\n", tTmp, srcTy, bitsVal, bitTy)
		bitsVal = tTmp
	} else if srcBits < nLanes {
		zTmp := fs.nextTmp("b2m.zx")
		fmt.Fprintf(&e.out, "  %s = zext %s %s to %s\n", zTmp, srcTy, bitsVal, bitTy)
		bitsVal = zTmp
	}
	if v.Type().Elem().Kind() == lir.PhysI1 {
		fmt.Fprintf(&e.out, "  %s = bitcast %s %s to <%d x i1>\n", e.valDefString(fs, v.ID), bitTy, bitsVal, nLanes)
		return nil
	}
	bvTmp := fs.nextTmp("b2m.bv")
	fmt.Fprintf(&e.out, "  %s = bitcast %s %s to <%d x i1>\n", bvTmp, bitTy, bitsVal, nLanes)
	fmt.Fprintf(&e.out, "  %s = sext <%d x i1> %s to %s\n", e.valDefString(fs, v.ID), nLanes, bvTmp, dstTy)
	return nil
}

func (e *emitter) emitSIMDMaskedLoad(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDMaskedLoad requires 3 args (ptr, mask, passthru)", fs.fn.Spec.Sym, v)
	}
	vecTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	maskTy, err := e.llvmType(v.Arg(1).TypeID)
	if err != nil {
		return err
	}
	suf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	sym := "llvm.masked.load." + suf + ".p0"
	e.registerIntrinsic(sym, vecTy, []string{"ptr", maskTy, vecTy}, nil)
	align := validAlign(0, DecodeAlignFlag(v.Flags), v.Type().Elem().Align())
	fmt.Fprintf(&e.out, "  %s = call %s %s(ptr align %d %s, %s %s, %s %s)\n",
		e.valDefString(fs, v.ID), vecTy, quoteSym(sym), align,
		e.valExprString(fs, v.ArgID(0)), maskTy, e.valExprString(fs, v.ArgID(1)), vecTy, e.valExprString(fs, v.ArgID(2)))
	return nil
}

func (e *emitter) emitSIMDMaskedStore(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Arg(0).Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDMaskedStore requires 3 args (val, ptr, mask)", fs.fn.Spec.Sym, v)
	}
	val := v.Arg(0)
	vecTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	maskTy, err := e.llvmType(v.Arg(2).TypeID)
	if err != nil {
		return err
	}
	suf, err := e.intrinsicTypeSuffix(val.TypeID)
	if err != nil {
		return err
	}
	sym := "llvm.masked.store." + suf + ".p0"
	e.registerIntrinsic(sym, "void", []string{vecTy, "ptr", maskTy}, nil)
	align := validAlign(0, DecodeAlignFlag(v.Flags), val.Type().Elem().Align())
	fmt.Fprintf(&e.out, "  call void %s(%s %s, ptr align %d %s, %s %s)\n",
		quoteSym(sym), vecTy, e.valExprString(fs, val.ID), align,
		e.valExprString(fs, v.ArgID(1)), maskTy, e.valExprString(fs, v.ArgID(2)))
	return nil
}

func (e *emitter) emitSIMDMaskedExpandLoad(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDMaskedExpandLoad requires 3 args (ptr, mask, passthru)", fs.fn.Spec.Sym, v)
	}
	vecTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	maskTy, err := e.llvmType(v.Arg(1).TypeID)
	if err != nil {
		return err
	}
	suf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	sym := "llvm.masked.expandload." + suf
	e.registerIntrinsic(sym, vecTy, []string{"ptr", maskTy, vecTy}, nil)
	fmt.Fprintf(&e.out, "  %s = call %s %s(ptr %s, %s %s, %s %s)\n",
		e.valDefString(fs, v.ID), vecTy, quoteSym(sym),
		e.valExprString(fs, v.ArgID(0)), maskTy, e.valExprString(fs, v.ArgID(1)), vecTy, e.valExprString(fs, v.ArgID(2)))
	return nil
}

func (e *emitter) emitSIMDCompress(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDCompress requires 3 args (val, mask, passthru)", fs.fn.Spec.Sym, v)
	}
	vecTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	maskTy, err := e.llvmType(v.Arg(1).TypeID)
	if err != nil {
		return err
	}
	suf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	sym := "llvm.experimental.vector.compress." + suf
	e.registerIntrinsic(sym, vecTy, []string{vecTy, maskTy, vecTy}, nil)
	fmt.Fprintf(&e.out, "  %s = call %s %s(%s %s, %s %s, %s %s)\n",
		e.valDefString(fs, v.ID), vecTy, quoteSym(sym),
		vecTy, e.valExprString(fs, v.ArgID(0)), maskTy, e.valExprString(fs, v.ArgID(1)), vecTy, e.valExprString(fs, v.ArgID(2)))
	return nil
}

func (e *emitter) emitSIMDReduce(fs *funcState, v *lir.Value, kind string) error {
	if v.NumArgs() != 1 || v.Arg(0).Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDReduce(%s) requires 1 PhysVec arg", fs.fn.Spec.Sym, v, kind)
	}
	src := v.Arg(0)
	srcTy, err := e.llvmType(src.TypeID)
	if err != nil {
		return err
	}
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	suf, err := e.intrinsicTypeSuffix(src.TypeID)
	if err != nil {
		return err
	}
	sym := "llvm.vector.reduce." + kind + "." + suf
	e.registerIntrinsic(sym, retTy, []string{srcTy}, nil)
	fmt.Fprintf(&e.out, "  %s = call %s %s(%s %s)\n",
		e.valDefString(fs, v.ID), retTy, quoteSym(sym), srcTy, e.valExprString(fs, src.ID))
	return nil
}

func (e *emitter) emitSIMDClmul(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Type().Kind() != lir.PhysVec || v.Type().Elem().Kind() != lir.PhysI64 {
		return fmt.Errorf("llvm: %s %s SIMDClmul requires 3 args (x, y, selector) with <N x i64> result", fs.fn.Spec.Sym, v)
	}
	x, y, sel := v.Arg(0), v.Arg(1), v.Arg(2)
	vecTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	selTy, err := e.llvmType(sel.TypeID)
	if err != nil {
		return err
	}
	nLanes := int(v.Type().ArrayLen())
	if nLanes%2 != 0 {
		return fmt.Errorf("llvm: %s %s SIMDClmul requires even lane count, got %d", fs.fn.Spec.Sym, v, nLanes)
	}
	e.registerIntrinsic("llvm.clmul.i128", "i128", []string{"i128", "i128"}, nil)

	selI32 := e.valExprString(fs, sel.ID)
	if selTy != "i32" {
		tmp := fs.nextTmp("clm.sel")
		if sel.Type().Size() < 4 {
			fmt.Fprintf(&e.out, "  %s = zext %s %s to i32\n", tmp, selTy, selI32)
		} else {
			fmt.Fprintf(&e.out, "  %s = trunc %s %s to i32\n", tmp, selTy, selI32)
		}
		selI32 = tmp
	}
	xIdx := fs.nextTmp("clm.xidx")
	yShr := fs.nextTmp("clm.yshr")
	yIdx := fs.nextTmp("clm.yidx")
	fmt.Fprintf(&e.out, "  %s = and i32 %s, 1\n", xIdx, selI32)
	fmt.Fprintf(&e.out, "  %s = lshr i32 %s, 4\n", yShr, selI32)
	fmt.Fprintf(&e.out, "  %s = and i32 %s, 1\n", yIdx, yShr)

	xExpr := e.valExprString(fs, x.ID)
	yExpr := e.valExprString(fs, y.ID)
	curVec := "undef"
	for base := 0; base < nLanes; base += 2 {
		xl := xIdx
		yl := yIdx
		if base > 0 {
			xl = fs.nextTmp("clm.xl")
			yl = fs.nextTmp("clm.yl")
			fmt.Fprintf(&e.out, "  %s = add i32 %s, %d\n", xl, xIdx, base)
			fmt.Fprintf(&e.out, "  %s = add i32 %s, %d\n", yl, yIdx, base)
		}
		ax := fs.nextTmp("clm.ax")
		by := fs.nextTmp("clm.by")
		a128 := fs.nextTmp("clm.a128")
		b128 := fs.nextTmp("clm.b128")
		prod := fs.nextTmp("clm.prod")
		fmt.Fprintf(&e.out, "  %s = extractelement %s %s, i32 %s\n", ax, vecTy, xExpr, xl)
		fmt.Fprintf(&e.out, "  %s = extractelement %s %s, i32 %s\n", by, vecTy, yExpr, yl)
		fmt.Fprintf(&e.out, "  %s = zext i64 %s to i128\n", a128, ax)
		fmt.Fprintf(&e.out, "  %s = zext i64 %s to i128\n", b128, by)
		fmt.Fprintf(&e.out, "  %s = call i128 @llvm.clmul.i128(i128 %s, i128 %s)\n", prod, a128, b128)
		if nLanes == 2 {
			fmt.Fprintf(&e.out, "  %s = bitcast i128 %s to <2 x i64>\n", e.valDefString(fs, v.ID), prod)
			return nil
		}
		pair := fs.nextTmp("clm.pair")
		lo := fs.nextTmp("clm.lo")
		hi := fs.nextTmp("clm.hi")
		ins0 := fs.nextTmp("clm.ins0")
		var ins1 string
		if base+2 == nLanes {
			ins1 = e.valDefString(fs, v.ID)
		} else {
			ins1 = fs.nextTmp("clm.ins1")
		}
		fmt.Fprintf(&e.out, "  %s = bitcast i128 %s to <2 x i64>\n", pair, prod)
		fmt.Fprintf(&e.out, "  %s = extractelement <2 x i64> %s, i32 0\n", lo, pair)
		fmt.Fprintf(&e.out, "  %s = extractelement <2 x i64> %s, i32 1\n", hi, pair)
		fmt.Fprintf(&e.out, "  %s = insertelement %s %s, i64 %s, i32 %d\n", ins0, vecTy, curVec, lo, base)
		fmt.Fprintf(&e.out, "  %s = insertelement %s %s, i64 %s, i32 %d\n", ins1, vecTy, ins0, hi, base+1)
		curVec = ins1
	}
	return nil
}

func (e *emitter) emitSIMDExtractSubvec(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 || v.Type().Kind() != lir.PhysVec || v.Arg(0).Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDExtractSubvec requires (srcVec, idx)", fs.fn.Spec.Sym, v)
	}
	src := v.Arg(0)
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	srcTy, err := e.llvmType(src.TypeID)
	if err != nil {
		return err
	}
	dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	srcSuf, err := e.intrinsicTypeSuffix(src.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.vector.extract.%s.%s", dstSuf, srcSuf)
	e.registerIntrinsic(sym, dstTy, []string{srcTy, "i64"}, []bool{false, true})
	fmt.Fprintf(&e.out, "  %s = call %s %s(%s %s, i64 %s)\n",
		e.valDefString(fs, v.ID), dstTy, quoteSym(sym), srcTy, e.valExprString(fs, src.ID), e.valExprString(fs, v.ArgID(1)))
	return nil
}

func (e *emitter) emitSIMDInsertSubvec(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 || v.Type().Kind() != lir.PhysVec || v.Arg(1).Type().Kind() != lir.PhysVec {
		return fmt.Errorf("llvm: %s %s SIMDInsertSubvec requires (dstVec, subVec, idx)", fs.fn.Spec.Sym, v)
	}
	dst, sub := v.Arg(0), v.Arg(1)
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	subTy, err := e.llvmType(sub.TypeID)
	if err != nil {
		return err
	}
	dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	subSuf, err := e.intrinsicTypeSuffix(sub.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.vector.insert.%s.%s", dstSuf, subSuf)
	e.registerIntrinsic(sym, dstTy, []string{dstTy, subTy, "i64"}, []bool{false, false, true})
	fmt.Fprintf(&e.out, "  %s = call %s %s(%s %s, %s %s, i64 %s)\n",
		e.valDefString(fs, v.ID), dstTy, quoteSym(sym),
		dstTy, e.valExprString(fs, dst.ID), subTy, e.valExprString(fs, sub.ID), e.valExprString(fs, v.ArgID(2)))
	return nil
}
