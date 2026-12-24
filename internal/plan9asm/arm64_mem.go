package plan9asm

import (
	"fmt"
	"strings"
)

func (b *arm64Builder) translateAtomicLoad(op string, ops []Operand) (string, error) {
	if len(ops) != 2 {
		return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ops))
	}
	if ops[0].Kind != OpMem || ops[0].MemBase != MemReg || ops[0].Offset != 0 || ops[0].IndexReg != "" {
		return "", fmt.Errorf("%s requires register-indirect memory operand (Rn), got %q", op, ops[0].Raw)
	}
	mnem, w := arm64AtomicMnemonic(op)
	dst, err := b.formatScalar(ops[1], w)
	if err != nil {
		return "", err
	}
	b.clobberReg(dst)
	b.clobbers["~{memory}"] = true
	return fmt.Sprintf("%s %s, [%s]", mnem, dst, arm64RegName(ops[0].BaseReg, 64)), nil
}

func (b *arm64Builder) translateAtomicStore(op string, ops []Operand) (string, error) {
	isExcl := strings.Contains(op, "XR")
	want := 2
	if isExcl {
		want = 3
	}
	if len(ops) != want {
		return "", fmt.Errorf("%s expects %d operands, got %d", op, want, len(ops))
	}
	if ops[1].Kind != OpMem || ops[1].MemBase != MemReg || ops[1].Offset != 0 || ops[1].IndexReg != "" {
		return "", fmt.Errorf("%s requires register-indirect memory operand (Rn), got %q", op, ops[1].Raw)
	}
	mnem, w := arm64AtomicMnemonic(op)
	val, err := b.formatScalar(ops[0], w)
	if err != nil {
		return "", err
	}
	base := arm64RegName(ops[1].BaseReg, 64)
	b.clobbers["~{memory}"] = true
	if !isExcl {
		return fmt.Sprintf("%s %s, [%s]", mnem, val, base), nil
	}
	status, err := b.formatScalar(ops[2], 32)
	if err != nil {
		return "", err
	}
	b.clobberReg(status)
	return fmt.Sprintf("%s %s, %s, [%s]", mnem, status, val, base), nil
}

func arm64AtomicMnemonic(op string) (mnem string, width int) {
	switch {
	case strings.HasSuffix(op, "W"):
		return strings.ToLower(op[:len(op)-1]), 32
	case strings.HasSuffix(op, "H"), strings.HasSuffix(op, "B"):
		return strings.ToLower(op), 32
	default:
		return strings.ToLower(op), 64
	}
}

func splitARM64MovOp(op string) (base, mode string, ok bool) {
	base = op
	if strings.HasSuffix(op, ".P") {
		base, mode = strings.TrimSuffix(op, ".P"), "P"
	} else if strings.HasSuffix(op, ".W") {
		base, mode = strings.TrimSuffix(op, ".W"), "W"
	}
	switch base {
	case "MOVD", "MOVW", "MOVWU", "MOVH", "MOVHU", "MOVB", "MOVBU":
		return base, mode, true
	}
	return "", "", false
}

func (b *arm64Builder) translateMov(baseOp, idxMode string, ops []Operand) (string, error) {
	if len(ops) != 2 {
		return "", fmt.Errorf("%s expects 2 operands, got %d", baseOp, len(ops))
	}
	src, dst := ops[0], ops[1]
	regW := 64
	if baseOp != "MOVD" {
		regW = 32
	}
	if src.Kind == OpSymAddr {
		dstStr, err := b.formatScalar(dst, 64)
		if err != nil {
			return "", err
		}
		b.clobberReg(dstStr)
		if src.MemBase == MemFP {
			slot, ok := b.sig.byOffset[src.Offset]
			if !ok {
				return "", fmt.Errorf("unknown FP slot offset %d in %s", src.Offset, b.tf.Sym)
			}
			if b.addrOutSet[slot.index] {
				b.clobbers["~{memory}"] = true
				return fmt.Sprintf("mov %s, $%d", dstStr, b.inAddrOp[slot.index]), nil
			}
			return "", fmt.Errorf("cannot take address of non-result FP slot offset %d in %s", src.Offset, b.tf.Sym)
		}
		inIdx := b.bindSymInput(src.Sym)
		if src.Offset == 0 {
			return fmt.Sprintf("mov %s, $%d", dstStr, inIdx), nil
		}
		return fmt.Sprintf("add %s, $%d, #%d", dstStr, inIdx, src.Offset), nil
	}
	if src.Kind == OpMem && src.MemBase == MemFP {
		slot, ok := b.sig.byOffset[src.Offset]
		if !ok {
			return "", fmt.Errorf("unknown FP slot offset %d in %s", src.Offset, b.tf.Sym)
		}
		if slot.isOut {
			return "", fmt.Errorf("unexpected read of result FP slot offset %d in %s", src.Offset, b.tf.Sym)
		}
		dstStr, err := b.formatScalar(dst, regW)
		if err != nil {
			return "", err
		}
		b.clobberReg(dstStr)
		return fmt.Sprintf("mov %s, $%d", dstStr, b.bindParamInput(slot)), nil
	}
	if dst.Kind == OpMem && dst.MemBase == MemFP {
		slot, ok := b.sig.byOffset[dst.Offset]
		if !ok {
			return "", fmt.Errorf("unknown FP slot offset %d in %s", dst.Offset, b.tf.Sym)
		}
		if !slot.isOut {
			return "", fmt.Errorf("unexpected write to non-result FP slot offset %d in %s", dst.Offset, b.tf.Sym)
		}
		srcStr, err := b.formatScalar(src, regW)
		if err != nil {
			return "", err
		}
		if outIdx, ok := b.outOperand[slot.index]; ok {
			return fmt.Sprintf("mov $%d, %s", outIdx, srcStr), nil
		}
		if inIdx, ok := b.inAddrOp[slot.index]; ok {
			b.clobbers["~{memory}"] = true
			str := map[string]string{"MOVD": "str", "MOVW": "str", "MOVWU": "str", "MOVH": "strh", "MOVHU": "strh", "MOVB": "strb", "MOVBU": "strb"}[baseOp]
			return fmt.Sprintf("%s %s, [$%d]", str, srcStr, inIdx), nil
		}
		return "", fmt.Errorf("unbound result FP slot offset %d in %s", dst.Offset, b.tf.Sym)
	}
	if src.Kind == OpMem {
		loadW := regW
		if baseOp == "MOVW" || baseOp == "MOVH" || baseOp == "MOVB" {
			loadW = 64
		}
		dstStr, err := b.formatScalar(dst, loadW)
		if err != nil {
			return "", err
		}
		memStr, err := b.formatARM64Mem(src, idxMode)
		if err != nil {
			return "", err
		}
		b.clobberReg(dstStr)
		ldr := map[string]string{"MOVD": "ldr", "MOVW": "ldrsw", "MOVWU": "ldr", "MOVH": "ldrsh", "MOVHU": "ldrh", "MOVB": "ldrsb", "MOVBU": "ldrb"}[baseOp]
		return fmt.Sprintf("%s %s, %s", ldr, dstStr, memStr), nil
	}
	if dst.Kind == OpMem {
		srcStr, err := b.formatScalar(src, regW)
		if err != nil {
			return "", err
		}
		memStr, err := b.formatARM64Mem(dst, idxMode)
		if err != nil {
			return "", err
		}
		b.clobbers["~{memory}"] = true
		str := map[string]string{"MOVD": "str", "MOVW": "str", "MOVWU": "str", "MOVH": "strh", "MOVHU": "strh", "MOVB": "strb", "MOVBU": "strb"}[baseOp]
		return fmt.Sprintf("%s %s, %s", str, srcStr, memStr), nil
	}
	dstStr, err := b.formatScalar(dst, regW)
	if err != nil {
		return "", err
	}
	srcStr, err := b.formatScalar(src, regW)
	if err != nil {
		return "", err
	}
	b.clobberReg(dstStr)
	return fmt.Sprintf("mov %s, %s", dstStr, srcStr), nil
}

func (b *arm64Builder) formatARM64Mem(op Operand, idxMode string) (string, error) {
	if op.MemBase == MemFP || op.MemBase == MemPC {
		return "", fmt.Errorf("unsupported arm64 memory base in %q", op.Raw)
	}
	base := arm64RegName(op.BaseReg, 64)
	if op.MemBase == MemSB {
		base = fmt.Sprintf("$%d", b.bindSymInput(op.Sym))
	} else if op.MemBase == MemSP {
		base = "sp"
	}
	if op.IndexReg != "" {
		if idxMode != "" {
			return "", fmt.Errorf("unsupported arm64 %s indexing with index register in %q", idxMode, op.Raw)
		}
		if op.Offset != 0 {
			return "", fmt.Errorf("unsupported arm64 combined offset and index register in %q", op.Raw)
		}
		idx := arm64RegName(op.IndexReg, 64)
		switch op.Scale {
		case 0, 1:
			return fmt.Sprintf("[%s, %s]", base, idx), nil
		case 2:
			return fmt.Sprintf("[%s, %s, lsl #1]", base, idx), nil
		case 4:
			return fmt.Sprintf("[%s, %s, lsl #2]", base, idx), nil
		case 8:
			return fmt.Sprintf("[%s, %s, lsl #3]", base, idx), nil
		default:
			return "", fmt.Errorf("unsupported arm64 index scale %d in %q", op.Scale, op.Raw)
		}
	}
	switch idxMode {
	case "P":
		b.clobberReg(base)
		return fmt.Sprintf("[%s], #%d", base, op.Offset), nil
	case "W":
		b.clobberReg(base)
		return fmt.Sprintf("[%s, #%d]!", base, op.Offset), nil
	}
	if op.Offset != 0 {
		return fmt.Sprintf("[%s, #%d]", base, op.Offset), nil
	}
	return fmt.Sprintf("[%s]", base), nil
}

func (b *arm64Builder) translateLDPSTP(op string, ops []Operand) (string, error) {
	if len(ops) != 2 {
		return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ops))
	}
	baseOp, mode := op, ""
	if strings.HasSuffix(op, ".P") {
		baseOp, mode = strings.TrimSuffix(op, ".P"), "P"
	} else if strings.HasSuffix(op, ".W") {
		baseOp, mode = strings.TrimSuffix(op, ".W"), "W"
	}
	isLoad := strings.HasPrefix(baseOp, "LDP")
	regW := 64
	if strings.HasSuffix(baseOp, "W") {
		regW = 32
	}
	memOp, pairOp := ops[0], ops[1]
	if !isLoad {
		pairOp, memOp = ops[0], ops[1]
		b.clobbers["~{memory}"] = true
	}
	if pairOp.Kind != OpRegPair || len(pairOp.RegList) != 2 {
		return "", fmt.Errorf("%s expects register pair (Ra, Rb), got %q", op, pairOp.Raw)
	}
	if memOp.Kind != OpMem {
		return "", fmt.Errorf("%s expects memory operand, got %q", op, memOp.Raw)
	}
	r0, r1 := arm64RegName(pairOp.RegList[0], regW), arm64RegName(pairOp.RegList[1], regW)
	if isLoad {
		b.clobberReg(r0)
		b.clobberReg(r1)
	}
	memStr, err := b.formatARM64Mem(memOp, mode)
	if err != nil {
		return "", err
	}
	mnem := "ldp"
	if !isLoad {
		mnem = "stp"
	}
	return fmt.Sprintf("%s %s, %s, %s", mnem, r0, r1, memStr), nil
}

func (b *arm64Builder) translateVLDST1(op string, ops []Operand) (string, error) {
	if len(ops) != 2 {
		return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ops))
	}
	isPost, isLoad := strings.HasSuffix(op, ".P"), strings.HasPrefix(op, "VLD1")
	memOp, listOp := ops[0], ops[1]
	if !isLoad {
		listOp, memOp = ops[0], ops[1]
		b.clobbers["~{memory}"] = true
	}
	if memOp.Kind != OpMem || memOp.MemBase == MemFP || memOp.MemBase == MemPC {
		return "", fmt.Errorf("unsupported %s memory operand %q", op, memOp.Raw)
	}
	listStr, listRegs := formatARM64VecList(listOp)
	if isLoad {
		for _, r := range listRegs {
			b.clobberReg(r)
		}
	}
	base := arm64RegName(memOp.BaseReg, 64)
	if memOp.MemBase == MemSB {
		base = fmt.Sprintf("$%d", b.bindSymInput(memOp.Sym))
	} else if memOp.MemBase == MemSP {
		base = "sp"
	}
	mnem := "ld1"
	if !isLoad {
		mnem = "st1"
	}
	if memOp.IndexReg != "" {
		if !isPost {
			return "", fmt.Errorf("unsupported non-post-index register offset in %s %q", op, memOp.Raw)
		}
		if memOp.Offset != 0 || (memOp.Scale != 0 && memOp.Scale != 1) {
			return "", fmt.Errorf("unsupported scaled/displaced register post-index in %s %q", op, memOp.Raw)
		}
		b.clobberReg(base)
		return fmt.Sprintf("%s %s, [%s], %s", mnem, listStr, base, arm64RegName(memOp.IndexReg, 64)), nil
	}
	if isPost {
		inc := memOp.Offset
		if inc == 0 {
			inc = int64(len(listRegs)) * 16
		}
		b.clobberReg(base)
		return fmt.Sprintf("%s %s, [%s], #%d", mnem, listStr, base, inc), nil
	}
	if memOp.Offset != 0 {
		return "", fmt.Errorf("unsupported immediate offset without .P in %s %q", op, memOp.Raw)
	}
	return fmt.Sprintf("%s %s, [%s]", mnem, listStr, base), nil
}

func (b *arm64Builder) translateVMOV(ops []Operand) (string, error) {
	if len(ops) != 2 {
		return "", fmt.Errorf("VMOV expects 2 operands, got %d", len(ops))
	}
	src, dst := ops[0], ops[1]
	sVec, dVec := isARM64VecReg(src.Reg), isARM64VecReg(dst.Reg)
	switch {
	case sVec && dVec:
		d := arm64VecName(dst.Reg)
		b.clobberReg(d)
		return fmt.Sprintf("mov %s, %s", d, arm64VecName(src.Reg)), nil
	case !sVec && dVec:
		d := arm64VecName(dst.Reg)
		b.clobberReg(d)
		w := 32
		if strings.HasSuffix(d, ".2d") || strings.Contains(d, ".d[") {
			w = 64
		}
		s, err := b.formatScalar(src, w)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("dup %s, %s", d, s), nil
	case sVec && !dVec:
		s := arm64VecName(src.Reg)
		w := 64
		if !strings.Contains(s, ".d[") {
			w = 32
		}
		d, err := b.formatScalar(dst, w)
		if err != nil {
			return "", err
		}
		b.clobberReg(d)
		return fmt.Sprintf("umov %s, %s", d, s), nil
	default:
		d, err := b.formatScalar(dst, 64)
		if err != nil {
			return "", err
		}
		s, err := b.formatScalar(src, 64)
		if err != nil {
			return "", err
		}
		b.clobberReg(d)
		return fmt.Sprintf("mov %s, %s", d, s), nil
	}
}

func (b *arm64Builder) formatBranchTarget(op Operand, instrSeq int) (string, error) {
	switch op.Kind {
	case OpLabel:
		return b.localLabel(op.Sym), nil
	case OpMem:
		if op.MemBase == MemSB {
			return b.res.resolveRaw(b.tf.FileIdx, op.Sym), nil
		}
		if op.MemBase == MemPC {
			return fmt.Sprintf("%s%d_pc_%d", b.lblPrefix, b.fnIdx, instrSeq+int(op.Offset)), nil
		}
	case OpReg:
		return arm64RegName(op.Reg, 64), nil
	}
	return "", fmt.Errorf("unsupported arm64 branch target %q", op.Raw)
}

func (b *arm64Builder) formatScalar(op Operand, width int) (string, error) {
	switch op.Kind {
	case OpImm:
		if op.Imm >= 0 && op.UImm > 0xffff {
			return fmt.Sprintf("#0x%x", op.UImm), nil
		}
		return fmt.Sprintf("#%d", op.Imm), nil
	case OpReg:
		if isARM64VecReg(op.Reg) {
			return arm64VecName(op.Reg), nil
		}
		return arm64RegName(op.Reg, width), nil
	case OpShift:
		reg := arm64RegName(op.Reg, width)
		if op.ShiftReg != "" {
			return fmt.Sprintf("%s, %s %s", reg, strings.ToLower(op.ShiftOp), arm64RegName(op.ShiftReg, width)), nil
		}
		if op.ShiftAmt != 0 {
			return fmt.Sprintf("%s, %s #%d", reg, strings.ToLower(op.ShiftOp), op.ShiftAmt), nil
		}
		return fmt.Sprintf("%s, %s", reg, strings.ToLower(op.ShiftOp)), nil
	case OpLabel:
		return b.localLabel(op.Sym), nil
	default:
		return "", fmt.Errorf("unsupported arm64 scalar operand %q", op.Raw)
	}
}

func arm64RegName(reg string, width int) string {
	switch reg {
	case "ZR":
		if width == 32 {
			return "wzr"
		}
		return "xzr"
	case "RSP", "SP":
		return "sp"
	case "LR":
		return "x30"
	case "g":
		return "x28"
	}
	if len(reg) >= 2 && isAllDigits(reg[1:]) {
		if reg[0] == 'R' {
			if width == 32 {
				return "w" + reg[1:]
			}
			return "x" + reg[1:]
		}
		if reg[0] == 'F' {
			if width == 32 {
				return "s" + reg[1:]
			}
			return "d" + reg[1:]
		}
	}
	return strings.ToLower(reg)
}

func isARM64VecReg(reg string) bool {
	if len(reg) < 2 || (reg[0] != 'V' && reg[0] != 'Q') {
		return false
	}
	base, _, _ := strings.Cut(reg[1:], ".")
	return isAllDigits(base)
}

func arm64QName(reg string) string {
	base, _, _ := strings.Cut(reg, ".")
	if len(base) >= 2 && (base[0] == 'V' || base[0] == 'Q') && isAllDigits(base[1:]) {
		return "q" + base[1:]
	}
	return strings.ToLower(reg)
}

func arm64VecName(reg string) string {
	base, suffix, hasDot := strings.Cut(reg, ".")
	if !hasDot {
		if len(base) >= 2 && base[0] == 'V' && isAllDigits(base[1:]) {
			return "v" + base[1:] + ".16b"
		}
		return strings.ToLower(reg)
	}
	vBase := strings.ToLower(base)
	if strings.Contains(suffix, "[") {
		return vBase + "." + strings.ToLower(suffix)
	}
	if len(suffix) >= 2 && isAllDigits(suffix[1:]) {
		return vBase + "." + suffix[1:] + strings.ToLower(suffix[:1])
	}
	return vBase + "." + strings.ToLower(suffix)
}

func formatARM64VecList(op Operand) (string, []string) {
	if op.Kind == OpRegList {
		regs := make([]string, len(op.RegList))
		for i, r := range op.RegList {
			regs[i] = arm64VecName(r)
		}
		return "{" + strings.Join(regs, ", ") + "}", regs
	}
	r := arm64VecName(op.Reg)
	return "{" + r + "}", []string{r}
}
