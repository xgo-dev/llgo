package plan9asm

import (
	"fmt"
	"strings"
)

type arm64ALUSpec struct {
	mnem  string
	width int
	flags bool
}

var arm64BranchOps = map[string]string{
	"B": "b", "BL": "bl",
	"BEQ": "b.eq", "BNE": "b.ne", "BLT": "b.lt", "BLE": "b.le", "BGT": "b.gt", "BGE": "b.ge",
	"BLO": "b.lo", "BCC": "b.lo", "BLS": "b.ls", "BHI": "b.hi", "BHS": "b.hs", "BCS": "b.hs",
	"BMI": "b.mi", "BPL": "b.pl", "BVS": "b.vs", "BVC": "b.vc",
}

var arm64ALUOps = map[string]arm64ALUSpec{
	"ADD": {"add", 64, false}, "ADDW": {"add", 32, false},
	"ADDS": {"adds", 64, true}, "ADDSW": {"adds", 32, true},
	"ADC": {"adc", 64, false}, "ADCS": {"adcs", 64, true},
	"SUB": {"sub", 64, false}, "SUBW": {"sub", 32, false},
	"SUBS": {"subs", 64, true}, "SUBSW": {"subs", 32, true},
	"SBC": {"sbc", 64, false}, "SBCS": {"sbcs", 64, true},
	"EOR": {"eor", 64, false}, "EORW": {"eor", 32, false},
	"AND": {"and", 64, false}, "ANDW": {"and", 32, false},
	"ANDS": {"ands", 64, true}, "ANDSW": {"ands", 32, true},
	"ORR": {"orr", 64, false}, "ORRW": {"orr", 32, false},
	"BIC": {"bic", 64, false}, "BICS": {"bics", 64, true},
	"LSL": {"lsl", 64, false}, "LSLW": {"lsl", 32, false},
	"LSR": {"lsr", 64, false}, "LSRW": {"lsr", 32, false},
	"ASR": {"asr", 64, false}, "ASRW": {"asr", 32, false},
	"ROR": {"ror", 64, false}, "RORW": {"ror", 32, false},
	"MUL": {"mul", 64, false}, "MULW": {"mul", 32, false},
	"UDIV": {"udiv", 64, false}, "SDIV": {"sdiv", 64, false},
	"CRC32B": {"crc32b", 32, false}, "CRC32H": {"crc32h", 32, false},
	"CRC32W": {"crc32w", 32, false}, "CRC32X": {"crc32x", 64, false},
	"CRC32CB": {"crc32cb", 32, false}, "CRC32CH": {"crc32ch", 32, false},
	"CRC32CW": {"crc32cw", 32, false}, "CRC32CX": {"crc32cx", 64, false},
}

var arm64Vec3Ops = map[string]string{
	"VADD": "add", "VAND": "and", "VEOR": "eor", "VORR": "orr", "VCMEQ": "cmeq", "VADDP": "addp",
}

type arm64Builder struct {
	tf         *TextFunc
	fnIdx      int
	sig        resolvedSig
	res        *symResolver
	outputs    []asmOutput
	inputs     []asmInput
	outOperand map[int]int
	inParamOp  map[int]int
	inSymOp    map[string]int
	inAddrOp   map[int]int
	addrOutSet map[int]bool
	clobbers   map[string]bool
	pcLabels   map[int]string
	lblPrefix  string
	needExit   bool
}

func buildARM64InlineAsm(tf *TextFunc, fnIdx int, sig resolvedSig, res *symResolver, lblPrefix string) (asmPlan, error) {
	b := &arm64Builder{
		tf: tf, fnIdx: fnIdx, sig: sig, res: res,
		outOperand: make(map[int]int), inParamOp: make(map[int]int),
		inSymOp: make(map[string]int), inAddrOp: make(map[int]int),
		addrOutSet: make(map[int]bool), clobbers: make(map[string]bool),
		pcLabels: collectPCRelLabels(tf.Stmts, fnIdx, lblPrefix), lblPrefix: lblPrefix,
	}

	// Detect address-taken FP result slots (e.g. `MOVD $ret+32(FP), R8` or `ADR ret+32(FP), R8`).
	for _, st := range tf.Stmts {
		if st.Kind != StmtInstr || len(st.Instr.Operands) < 1 {
			continue
		}
		op0 := st.Instr.Operands[0]
		isFPAddr := (op0.Kind == OpSymAddr && op0.MemBase == MemFP) ||
			(st.Instr.Op == "ADR" && op0.Kind == OpMem && op0.MemBase == MemFP)
		if isFPAddr {
			if slot, ok := sig.byOffset[op0.Offset]; ok && slot.isOut {
				b.addrOutSet[slot.index] = true
			}
		}
	}

	for _, r := range sig.results {
		if b.addrOutSet[r.index] {
			continue
		}
		c := "=&r"
		if r.kind == SlotF32 || r.kind == SlotF64 {
			c = "=&w"
		}
		b.outOperand[r.index] = len(b.outputs)
		b.outputs = append(b.outputs, asmOutput{resultIdx: r.index, constraint: c})
	}
	for _, p := range sig.params {
		b.bindParamInput(p)
	}
	for _, r := range sig.results {
		if b.addrOutSet[r.index] {
			b.bindAddrResultInput(r.index)
		}
	}

	var lines []string
	exitLabel := fmt.Sprintf("%s%d_ret", lblPrefix, fnIdx)

	if sig.abi == ABIInternal && len(sig.params) > 0 {
		ii, fi := 0, 0
		for _, p := range sig.params {
			opIdx := b.inParamOp[p.index]
			if p.kind == SlotF32 || p.kind == SlotF64 {
				if fi < 16 {
					prefix := "d"
					if p.kind == SlotF32 {
						prefix = "s"
					}
					lines = append(lines, fmt.Sprintf("fmov %s%d, $%d", prefix, fi, opIdx))
					b.clobberReg(fmt.Sprintf("v%d", fi))
					fi++
				}
			} else if ii < 16 {
				reg := fmt.Sprintf("x%d", ii)
				lines = append(lines, fmt.Sprintf("mov %s, $%d", reg, opIdx))
				b.clobberReg(reg)
				ii++
			}
		}
	}

	lastInstrIdx := -1
	for i := len(tf.Stmts) - 1; i >= 0; i-- {
		if tf.Stmts[i].Kind == StmtInstr && !isIgnoredMetadataOp(tf.Stmts[i].Instr.Op) {
			lastInstrIdx = i
			break
		}
	}

	instrSeq := 0
	for si, st := range tf.Stmts {
		if pcLbl, ok := b.pcLabels[si]; ok {
			lines = append(lines, pcLbl+":")
		}
		if st.Kind == StmtLabel {
			lines = append(lines, b.localLabel(st.Label)+":")
			continue
		}
		curSeq := instrSeq
		instrSeq++
		if isIgnoredMetadataOp(st.Instr.Op) {
			continue
		}
		if st.Instr.Op == "RET" {
			if si != lastInstrIdx {
				b.needExit = true
				lines = append(lines, "b "+exitLabel)
			}
			continue
		}
		tr, err := b.translateInstr(st.Instr, curSeq)
		if err != nil {
			return asmPlan{}, fmt.Errorf("%s:%d: %w", st.Span.File, st.Span.Line, err)
		}
		if tr != "" {
			lines = append(lines, tr)
		}
	}
	if b.needExit {
		lines = append(lines, exitLabel+":")
	}

	if sig.abi == ABIInternal && len(b.outputs) > 0 {
		ii, fi := 0, 0
		for _, r := range sig.results {
			opIdx, ok := b.outOperand[r.index]
			if !ok {
				continue
			}
			if r.kind == SlotF32 || r.kind == SlotF64 {
				if fi < 16 {
					prefix := "d"
					if r.kind == SlotF32 {
						prefix = "s"
					}
					lines = append(lines, fmt.Sprintf("fmov $%d, %s%d", opIdx, prefix, fi))
					fi++
				}
			} else if ii < 16 {
				lines = append(lines, fmt.Sprintf("mov $%d, x%d", opIdx, ii))
				ii++
			}
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "nop")
	}

	clobbers := make([]string, 0, len(b.clobbers))
	for c := range b.clobbers {
		clobbers = append(clobbers, c)
	}
	return asmPlan{
		template: strings.Join(lines, "\n\t"), outputs: b.outputs, inputs: b.inputs,
		clobbers: clobbers, flags: InlineAsmSideEffects, addrOutSet: b.addrOutSet,
	}, nil
}

func (b *arm64Builder) localLabel(name string) string {
	return fmt.Sprintf("%s%d_%s", b.lblPrefix, b.fnIdx, name)
}

func (b *arm64Builder) bindParamInput(p resolvedSlot) int {
	if idx, ok := b.inParamOp[p.index]; ok {
		return idx
	}
	c := "r"
	if p.kind == SlotF32 || p.kind == SlotF64 {
		c = "w"
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputParam, paramIdx: p.index, constraint: c})
	b.inParamOp[p.index] = idx
	return idx
}

func (b *arm64Builder) bindAddrResultInput(resIdx int) int {
	if idx, ok := b.inAddrOp[resIdx]; ok {
		return idx
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputAddrOfResult, resultIdx: resIdx, constraint: "r"})
	b.inAddrOp[resIdx] = idx
	return idx
}

func (b *arm64Builder) bindSymInput(rawSym string) int {
	sym := b.res.resolveRaw(b.tf.FileIdx, rawSym)
	if idx, ok := b.inSymOp[sym]; ok {
		return idx
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputSymAddr, sym: sym, constraint: "r"})
	b.inSymOp[sym] = idx
	return idx
}

func (b *arm64Builder) clobberReg(ualReg string) {
	if ualReg == "" || strings.HasPrefix(ualReg, "$") || ualReg == "xzr" || ualReg == "wzr" || ualReg == "sp" {
		return
	}
	r, _, _ := strings.Cut(ualReg, ".")
	if len(r) >= 2 && isAllDigits(r[1:]) {
		switch r[0] {
		case 'x', 'w':
			if r[1:] != "29" && r[1:] != "30" && r[1:] != "31" {
				b.clobbers["~{x"+r[1:]+"}"] = true
			}
		case 'v', 'q', 'd', 's':
			b.clobbers["~{v"+r[1:]+"}"] = true
		}
	}
}

func (b *arm64Builder) translateInstr(ins Instr, instrSeq int) (string, error) {
	op := ins.Op
	if op == "PCALIGN" {
		if len(ins.Operands) == 1 && ins.Operands[0].Kind == OpImm && ins.Operands[0].Imm > 0 {
			return fmt.Sprintf(".balign %d", ins.Operands[0].Imm), nil
		}
		return "", nil
	}
	if br, ok := arm64BranchOps[op]; ok {
		if op == "BL" {
			b.clobberARM64Call()
		}
		if len(ins.Operands) != 1 {
			return "", fmt.Errorf("%s expects 1 operand, got %d", op, len(ins.Operands))
		}
		tgt, err := b.formatBranchTarget(ins.Operands[0], instrSeq)
		if err != nil {
			return "", err
		}
		return br + " " + tgt, nil
	}

	switch op {
	case "CBZ", "CBNZ", "CBZW", "CBNZW":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		w, mnem := 64, strings.ToLower(op)
		if strings.HasSuffix(op, "W") {
			w, mnem = 32, mnem[:len(mnem)-1]
		}
		reg, err := b.formatScalar(ins.Operands[0], w)
		if err != nil {
			return "", err
		}
		tgt, err := b.formatBranchTarget(ins.Operands[1], instrSeq)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s, %s", mnem, reg, tgt), nil
	case "TBZ", "TBNZ":
		if len(ins.Operands) != 3 {
			return "", fmt.Errorf("%s expects 3 operands, got %d", op, len(ins.Operands))
		}
		reg, err := b.formatScalar(ins.Operands[1], 64)
		if err != nil {
			return "", err
		}
		bit, err := b.formatScalar(ins.Operands[0], 64)
		if err != nil {
			return "", err
		}
		tgt, err := b.formatBranchTarget(ins.Operands[2], instrSeq)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s, %s, %s", strings.ToLower(op), reg, bit, tgt), nil
	case "ADR", "ADRP":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		dst, err := b.formatScalar(ins.Operands[1], 64)
		if err != nil {
			return "", err
		}
		b.clobberReg(dst)
		if ins.Operands[0].Kind == OpMem {
			switch ins.Operands[0].MemBase {
			case MemSB:
				inIdx := b.bindSymInput(ins.Operands[0].Sym)
				if ins.Operands[0].Offset == 0 {
					return fmt.Sprintf("mov %s, $%d", dst, inIdx), nil
				}
				return fmt.Sprintf("add %s, $%d, #%d", dst, inIdx, ins.Operands[0].Offset), nil
			case MemFP:
				if op != "ADR" {
					return "", fmt.Errorf("ADRP cannot reference FP operand %q", ins.Operands[0].Raw)
				}
				slot, ok := b.sig.byOffset[ins.Operands[0].Offset]
				if !ok {
					return "", fmt.Errorf("unknown FP slot offset %d in %s", ins.Operands[0].Offset, b.tf.Sym)
				}
				if b.addrOutSet[slot.index] {
					b.clobbers["~{memory}"] = true
					return fmt.Sprintf("mov %s, $%d", dst, b.inAddrOp[slot.index]), nil
				}
				return "", fmt.Errorf("cannot take address of non-result FP slot offset %d in %s", ins.Operands[0].Offset, b.tf.Sym)
			case MemPC:
				tgt, err := b.formatBranchTarget(ins.Operands[0], instrSeq)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("%s %s, %s", strings.ToLower(op), dst, tgt), nil
			default:
				return "", fmt.Errorf("unsupported %s operand %q", op, ins.Operands[0].Raw)
			}
		}
		tgt, err := b.formatBranchTarget(ins.Operands[0], instrSeq)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s, %s", strings.ToLower(op), dst, tgt), nil
	case "LDAR", "LDARW", "LDARH", "LDARB", "LDAXR", "LDAXRW", "LDAXRH", "LDAXRB", "LDXR", "LDXRW":
		return b.translateAtomicLoad(op, ins.Operands)
	case "STLR", "STLRW", "STLRH", "STLRB", "STLXR", "STLXRW", "STLXRH", "STLXRB", "STXR", "STXRW":
		return b.translateAtomicStore(op, ins.Operands)
	case "LDP", "LDP.P", "LDP.W", "LDPW", "LDPW.P", "LDPW.W", "STP", "STP.P", "STP.W", "STPW", "STPW.P", "STPW.W":
		return b.translateLDPSTP(op, ins.Operands)
	case "VLD1", "VLD1.P", "VST1", "VST1.P":
		return b.translateVLDST1(op, ins.Operands)
	case "VMOV":
		return b.translateVMOV(ins.Operands)
	case "AESE", "AESD", "AESMC", "AESIMC", "SHA256SU0":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		d := arm64VecName(ins.Operands[1].Reg)
		b.clobberReg(d)
		return fmt.Sprintf("%s %s, %s", strings.ToLower(op), d, arm64VecName(ins.Operands[0].Reg)), nil
	case "SHA256H", "SHA256H2":
		if len(ins.Operands) != 3 {
			return "", fmt.Errorf("%s expects 3 operands, got %d", op, len(ins.Operands))
		}
		d := arm64QName(ins.Operands[2].Reg)
		b.clobberReg(d)
		return fmt.Sprintf("%s %s, %s, %s", strings.ToLower(op), d, arm64QName(ins.Operands[1].Reg), arm64VecName(ins.Operands[0].Reg)), nil
	case "SHA256SU1":
		if len(ins.Operands) != 3 {
			return "", fmt.Errorf("%s expects 3 operands, got %d", op, len(ins.Operands))
		}
		d := arm64VecName(ins.Operands[2].Reg)
		b.clobberReg(d)
		return fmt.Sprintf("sha256su1 %s, %s, %s", d, arm64VecName(ins.Operands[1].Reg), arm64VecName(ins.Operands[0].Reg)), nil
	case "VREV32", "VREV64":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		d := arm64VecName(ins.Operands[1].Reg)
		b.clobberReg(d)
		return fmt.Sprintf("%s %s, %s", strings.ToLower(op[1:]), d, arm64VecName(ins.Operands[0].Reg)), nil
	case "CMP", "CMPW", "CMN", "CMNW", "TST", "TSTW":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		b.clobbers["~{cc}"] = true
		w, mnem := 64, strings.ToLower(op)
		if strings.HasSuffix(op, "W") {
			w, mnem = 32, mnem[:len(mnem)-1]
		}
		lhs, err := b.formatScalar(ins.Operands[1], w)
		if err != nil {
			return "", err
		}
		rhs, err := b.formatScalar(ins.Operands[0], w)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s, %s", mnem, lhs, rhs), nil
	case "REV", "REVW", "REV16W", "RBIT", "RBITW", "CLZ", "CLZW", "NEG", "NEGS", "MVN", "SXTW", "UXTW":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		w, mnem := 64, strings.ToLower(op)
		if strings.HasSuffix(op, "W") && op != "SXTW" && op != "UXTW" {
			w, mnem = 32, mnem[:len(mnem)-1]
		}
		if op == "NEGS" {
			b.clobbers["~{cc}"] = true
		}
		dst, err := b.formatScalar(ins.Operands[1], w)
		if err != nil {
			return "", err
		}
		src, err := b.formatScalar(ins.Operands[0], w)
		if err != nil {
			return "", err
		}
		b.clobberReg(dst)
		return fmt.Sprintf("%s %s, %s", mnem, dst, src), nil
	case "NOP", "HINT", "YIELD", "ISB", "DMB", "DSB":
		return strings.ToLower(op), nil
	}

	if baseOp, mode, isMov := splitARM64MovOp(op); isMov {
		return b.translateMov(baseOp, mode, ins.Operands)
	}
	if mnem, ok := arm64Vec3Ops[op]; ok {
		if len(ins.Operands) != 3 {
			return "", fmt.Errorf("%s expects 3 operands, got %d", op, len(ins.Operands))
		}
		d := arm64VecName(ins.Operands[2].Reg)
		b.clobberReg(d)
		return fmt.Sprintf("%s %s, %s, %s", mnem, d, arm64VecName(ins.Operands[1].Reg), arm64VecName(ins.Operands[0].Reg)), nil
	}
	if spec, ok := arm64ALUOps[op]; ok {
		if spec.flags {
			b.clobbers["~{cc}"] = true
		}
		switch len(ins.Operands) {
		case 2:
			dst, err := b.formatScalar(ins.Operands[1], spec.width)
			if err != nil {
				return "", err
			}
			rhs, err := b.formatScalar(ins.Operands[0], spec.width)
			if err != nil {
				return "", err
			}
			b.clobberReg(dst)
			return fmt.Sprintf("%s %s, %s, %s", spec.mnem, dst, dst, rhs), nil
		case 3:
			dst, err := b.formatScalar(ins.Operands[2], spec.width)
			if err != nil {
				return "", err
			}
			lhs, err := b.formatScalar(ins.Operands[1], spec.width)
			if err != nil {
				return "", err
			}
			rhs, err := b.formatScalar(ins.Operands[0], spec.width)
			if err != nil {
				return "", err
			}
			b.clobberReg(dst)
			return fmt.Sprintf("%s %s, %s, %s", spec.mnem, dst, lhs, rhs), nil
		default:
			return "", fmt.Errorf("%s expects 2 or 3 operands, got %d", op, len(ins.Operands))
		}
	}

	if len(ins.Operands) == 0 {
		return strings.ToLower(op), nil
	}
	// Generic fallback only permits pure scalar/register/immediate/shift operands;
	// memory, FP, symbol, and vector-list operands must be explicitly lowered.
	parts := make([]string, len(ins.Operands))
	for i := range ins.Operands {
		operand := ins.Operands[len(ins.Operands)-1-i]
		if operand.Kind != OpReg && operand.Kind != OpImm && operand.Kind != OpShift {
			return "", fmt.Errorf("unsupported arm64 instruction %s with operand %q", op, operand.Raw)
		}
		s, err := b.formatScalar(operand, 64)
		if err != nil {
			return "", fmt.Errorf("unsupported arm64 instruction %s: %w", op, err)
		}
		parts[i] = s
	}
	b.clobberReg(parts[0])
	return strings.ToLower(op) + " " + strings.Join(parts, ", "), nil
}

func (b *arm64Builder) clobberARM64Call() {
	for i := 0; i <= 18; i++ {
		b.clobbers[fmt.Sprintf("~{x%d}", i)] = true
	}
	for i := 0; i <= 7; i++ {
		b.clobbers[fmt.Sprintf("~{v%d}", i)] = true
	}
	for i := 16; i <= 31; i++ {
		b.clobbers[fmt.Sprintf("~{v%d}", i)] = true
	}
	b.clobbers["~{lr}"], b.clobbers["~{cc}"], b.clobbers["~{memory}"] = true, true, true
}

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
