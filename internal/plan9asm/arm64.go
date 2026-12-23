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
		inSymOp: make(map[string]int), addrOutSet: make(map[int]bool),
		clobbers: make(map[string]bool), pcLabels: collectPCRelLabels(tf.Stmts, fnIdx, lblPrefix),
		lblPrefix: lblPrefix,
	}

	for _, r := range sig.results {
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
			b.clobbers["~{memory}"], b.clobbers["~{cc}"], b.clobbers["~{lr}"] = true, true, true
		}
		if len(ins.Operands) != 1 {
			return "", fmt.Errorf("%s expects 1 operand, got %d", op, len(ins.Operands))
		}
		return br + " " + b.formatBranchTarget(ins.Operands[0], instrSeq), nil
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
		return fmt.Sprintf("%s %s, %s", mnem, b.formatScalar(ins.Operands[0], w), b.formatBranchTarget(ins.Operands[1], instrSeq)), nil
	case "TBZ", "TBNZ":
		if len(ins.Operands) != 3 {
			return "", fmt.Errorf("%s expects 3 operands, got %d", op, len(ins.Operands))
		}
		return fmt.Sprintf("%s %s, %s, %s", strings.ToLower(op), b.formatScalar(ins.Operands[1], 64),
			b.formatScalar(ins.Operands[0], 64), b.formatBranchTarget(ins.Operands[2], instrSeq)), nil
	case "ADR", "ADRP":
		if len(ins.Operands) != 2 {
			return "", fmt.Errorf("%s expects 2 operands, got %d", op, len(ins.Operands))
		}
		dst := b.formatScalar(ins.Operands[1], 64)
		b.clobberReg(dst)
		if ins.Operands[0].Kind == OpMem && ins.Operands[0].MemBase == MemSB {
			inIdx := b.bindSymInput(ins.Operands[0].Sym)
			if ins.Operands[0].Offset == 0 {
				return fmt.Sprintf("mov %s, $%d", dst, inIdx), nil
			}
			return fmt.Sprintf("add %s, $%d, #%d", dst, inIdx, ins.Operands[0].Offset), nil
		}
		return fmt.Sprintf("%s %s, %s", strings.ToLower(op), dst, b.formatBranchTarget(ins.Operands[0], instrSeq)), nil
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
		return fmt.Sprintf("%s %s, %s", mnem, b.formatScalar(ins.Operands[1], w), b.formatScalar(ins.Operands[0], w)), nil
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
		dst := b.formatScalar(ins.Operands[1], w)
		b.clobberReg(dst)
		return fmt.Sprintf("%s %s, %s", mnem, dst, b.formatScalar(ins.Operands[0], w)), nil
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
			dst := b.formatScalar(ins.Operands[1], spec.width)
			b.clobberReg(dst)
			return fmt.Sprintf("%s %s, %s, %s", spec.mnem, dst, dst, b.formatScalar(ins.Operands[0], spec.width)), nil
		case 3:
			dst := b.formatScalar(ins.Operands[2], spec.width)
			b.clobberReg(dst)
			return fmt.Sprintf("%s %s, %s, %s", spec.mnem, dst, b.formatScalar(ins.Operands[1], spec.width), b.formatScalar(ins.Operands[0], spec.width)), nil
		default:
			return "", fmt.Errorf("%s expects 2 or 3 operands, got %d", op, len(ins.Operands))
		}
	}

	if len(ins.Operands) == 0 {
		return strings.ToLower(op), nil
	}
	parts := make([]string, len(ins.Operands))
	for i := range ins.Operands {
		parts[i] = b.formatScalar(ins.Operands[len(ins.Operands)-1-i], 64)
	}
	b.clobberReg(parts[0])
	return strings.ToLower(op) + " " + strings.Join(parts, ", "), nil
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
		inIdx := b.bindSymInput(src.Sym)
		dstStr := b.formatScalar(dst, 64)
		b.clobberReg(dstStr)
		if src.Offset == 0 {
			return fmt.Sprintf("mov %s, $%d", dstStr, inIdx), nil
		}
		return fmt.Sprintf("add %s, $%d, #%d", dstStr, inIdx, src.Offset), nil
	}
	if src.Kind == OpMem && src.MemBase == MemFP {
		if slot, ok := b.sig.byOffset[src.Offset]; ok && !slot.isOut {
			dstStr := b.formatScalar(dst, regW)
			b.clobberReg(dstStr)
			return fmt.Sprintf("mov %s, $%d", dstStr, b.bindParamInput(slot)), nil
		}
	}
	if dst.Kind == OpMem && dst.MemBase == MemFP {
		if slot, ok := b.sig.byOffset[dst.Offset]; ok && slot.isOut {
			if outIdx, ok := b.outOperand[slot.index]; ok {
				return fmt.Sprintf("mov $%d, %s", outIdx, b.formatScalar(src, regW)), nil
			}
		}
	}
	if src.Kind == OpMem {
		loadW := regW
		if baseOp == "MOVW" || baseOp == "MOVH" || baseOp == "MOVB" {
			loadW = 64
		}
		dstStr := b.formatScalar(dst, loadW)
		b.clobberReg(dstStr)
		ldr := map[string]string{"MOVD": "ldr", "MOVW": "ldrsw", "MOVWU": "ldr", "MOVH": "ldrsh", "MOVHU": "ldrh", "MOVB": "ldrsb", "MOVBU": "ldrb"}[baseOp]
		return fmt.Sprintf("%s %s, %s", ldr, dstStr, b.formatARM64Mem(src, idxMode)), nil
	}
	if dst.Kind == OpMem {
		b.clobbers["~{memory}"] = true
		str := map[string]string{"MOVD": "str", "MOVW": "str", "MOVWU": "str", "MOVH": "strh", "MOVHU": "strh", "MOVB": "strb", "MOVBU": "strb"}[baseOp]
		return fmt.Sprintf("%s %s, %s", str, b.formatScalar(src, regW), b.formatARM64Mem(dst, idxMode)), nil
	}
	dstStr := b.formatScalar(dst, regW)
	b.clobberReg(dstStr)
	return fmt.Sprintf("mov %s, %s", dstStr, b.formatScalar(src, regW)), nil
}

func (b *arm64Builder) formatARM64Mem(op Operand, idxMode string) string {
	base := arm64RegName(op.BaseReg, 64)
	if op.MemBase == MemSB {
		base = fmt.Sprintf("$%d", b.bindSymInput(op.Sym))
	} else if op.MemBase == MemSP {
		base = "sp"
	}
	switch idxMode {
	case "P":
		b.clobberReg(base)
		return fmt.Sprintf("[%s], #%d", base, op.Offset)
	case "W":
		b.clobberReg(base)
		return fmt.Sprintf("[%s, #%d]!", base, op.Offset)
	}
	if op.Offset != 0 {
		return fmt.Sprintf("[%s, #%d]", base, op.Offset)
	}
	return fmt.Sprintf("[%s]", base)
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
	listStr, listRegs := formatARM64VecList(listOp)
	if isLoad {
		for _, r := range listRegs {
			b.clobberReg(r)
		}
	}
	base := arm64RegName(memOp.BaseReg, 64)
	if memOp.MemBase == MemSB {
		base = fmt.Sprintf("$%d", b.bindSymInput(memOp.Sym))
	}
	mnem := "ld1"
	if !isLoad {
		mnem = "st1"
	}
	if isPost {
		inc := memOp.Offset
		if inc == 0 {
			inc = int64(len(listRegs)) * 16
		}
		b.clobberReg(base)
		return fmt.Sprintf("%s %s, [%s], #%d", mnem, listStr, base, inc), nil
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
		return fmt.Sprintf("dup %s, %s", d, b.formatScalar(src, w)), nil
	case sVec && !dVec:
		s := arm64VecName(src.Reg)
		w := 64
		if !strings.Contains(s, ".d[") {
			w = 32
		}
		d := b.formatScalar(dst, w)
		b.clobberReg(d)
		return fmt.Sprintf("umov %s, %s", d, s), nil
	default:
		d := b.formatScalar(dst, 64)
		b.clobberReg(d)
		return fmt.Sprintf("mov %s, %s", d, b.formatScalar(src, 64)), nil
	}
}

func (b *arm64Builder) formatBranchTarget(op Operand, instrSeq int) string {
	switch op.Kind {
	case OpLabel:
		return b.localLabel(op.Sym)
	case OpMem:
		if op.MemBase == MemSB {
			return b.res.resolveRaw(b.tf.FileIdx, op.Sym)
		}
		if op.MemBase == MemPC {
			return fmt.Sprintf("%s%d_pc_%d", b.lblPrefix, b.fnIdx, instrSeq+int(op.Offset))
		}
	}
	return op.Raw
}

func (b *arm64Builder) formatScalar(op Operand, width int) string {
	switch op.Kind {
	case OpImm:
		if op.Imm >= 0 && op.UImm > 0xffff {
			return fmt.Sprintf("#0x%x", op.UImm)
		}
		return fmt.Sprintf("#%d", op.Imm)
	case OpReg:
		if isARM64VecReg(op.Reg) {
			return arm64VecName(op.Reg)
		}
		return arm64RegName(op.Reg, width)
	case OpShift:
		reg := arm64RegName(op.Reg, width)
		if op.ShiftReg != "" {
			return fmt.Sprintf("%s, %s %s", reg, strings.ToLower(op.ShiftOp), arm64RegName(op.ShiftReg, width))
		}
		if op.ShiftAmt != 0 {
			return fmt.Sprintf("%s, %s #%d", reg, strings.ToLower(op.ShiftOp), op.ShiftAmt)
		}
		return fmt.Sprintf("%s, %s", reg, strings.ToLower(op.ShiftOp))
	case OpLabel:
		return b.localLabel(op.Sym)
	default:
		return op.Raw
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
