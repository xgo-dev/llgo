package plan9asm

import (
	"fmt"
	"strings"
)

type amd64OpSpec struct {
	mnem  string
	width int
	rev   bool // Plan 9 CMP a, b -> AT&T cmp b, a
	flags bool // Modifies RFLAGS (~{cc})
}

var amd64BranchOps = map[string]string{
	"JMP": "jmp", "CALL": "call",
	"JEQ": "je", "JE": "je", "JZ": "je", "JNE": "jne", "JNZ": "jne",
	"JLT": "jl", "JL": "jl", "JLE": "jle", "JGT": "jg", "JG": "jg", "JGE": "jge",
	"JB": "jb", "JC": "jb", "JCS": "jb", "JLO": "jb", "JBE": "jbe", "JLS": "jbe",
	"JA": "ja", "JHI": "ja", "JAE": "jae", "JCC": "jae", "JNC": "jae", "JHS": "jae",
	"JS": "js", "JMI": "js", "JNS": "jns", "JPL": "jns",
}

var amd64Mnemonics = map[string]amd64OpSpec{
	// Moves & casts
	"MOVQ": {"movq", 64, false, false}, "MOVL": {"movl", 32, false, false},
	"MOVW": {"movw", 16, false, false}, "MOVB": {"movb", 8, false, false},
	"MOVBZX": {"movzbl", 32, false, false}, "MOVBLZX": {"movzbl", 32, false, false},
	"MOVBQZX": {"movzbq", 64, false, false}, "MOVWLZX": {"movzwl", 32, false, false},
	"MOVWQZX": {"movzwq", 64, false, false}, "MOVBLSX": {"movsbl", 32, false, false},
	"MOVBQSX": {"movsbq", 64, false, false}, "MOVLQSX": {"movslq", 64, false, false},
	"MOVD": {"movd", 32, false, false}, "MOVO": {"movdqa", 128, false, false},
	"MOVOA": {"movdqa", 128, false, false}, "MOVOU": {"movdqu", 128, false, false},
	"MOVUPS": {"movups", 128, false, false}, "MOVAPS": {"movaps", 128, false, false},
	"LEAQ": {"leaq", 64, false, false}, "LEAL": {"leal", 32, false, false},
	// Arithmetic & bitwise
	"ADDQ": {"addq", 64, false, true}, "ADDL": {"addl", 32, false, true}, "ADCQ": {"adcq", 64, false, true},
	"SUBQ": {"subq", 64, false, true}, "SUBL": {"subl", 32, false, true}, "SBBQ": {"sbbq", 64, false, true},
	"XORQ": {"xorq", 64, false, true}, "XORL": {"xorl", 32, false, true},
	"ANDQ": {"andq", 64, false, true}, "ANDL": {"andl", 32, false, true},
	"ORQ": {"orq", 64, false, true}, "ORL": {"orl", 32, false, true},
	"SHLQ": {"shlq", 64, false, true}, "SHLL": {"shll", 32, false, true},
	"SHRQ": {"shrq", 64, false, true}, "SHRL": {"shrl", 32, false, true},
	"SARQ": {"sarq", 64, false, true}, "SARL": {"sarl", 32, false, true},
	"ROLQ": {"rolq", 64, false, true}, "RORQ": {"rorq", 64, false, true},
	"NEGQ": {"negq", 64, false, true}, "NOTQ": {"notq", 64, false, false},
	"INCQ": {"incq", 64, false, true}, "DECQ": {"decq", 64, false, true},
	"IMULQ": {"imulq", 64, false, true}, "MULQ": {"mulq", 64, false, true},
	// Comparisons & bit ops
	"CMPQ": {"cmpq", 64, true, true}, "CMPL": {"cmpl", 32, true, true},
	"CMPW": {"cmpw", 16, true, true}, "CMPB": {"cmpb", 8, true, true},
	"TESTQ": {"testq", 64, false, true}, "TESTL": {"testl", 32, false, true}, "TESTB": {"testb", 8, false, true},
	"BSWAPQ": {"bswapq", 64, false, false}, "BSWAPL": {"bswapl", 32, false, false},
	"POPCNTQ": {"popcntq", 64, false, true}, "POPCNTL": {"popcntl", 32, false, true},
	"BSFQ": {"bsfq", 64, false, true}, "BSFL": {"bsfl", 32, false, true},
	"BSRQ": {"bsrq", 64, false, true}, "BSRL": {"bsrl", 32, false, true},
	"TZCNTQ": {"tzcntq", 64, false, true}, "LZCNTQ": {"lzcntq", 64, false, true},
	// SIMD, String & Crypto
	"AESENC": {"aesenc", 128, false, false}, "AESENCLAST": {"aesenclast", 128, false, false},
	"AESDEC": {"aesdec", 128, false, false}, "AESDECLAST": {"aesdeclast", 128, false, false},
	"AESIMC": {"aesimc", 128, false, false}, "AESKEYGENASSIST": {"aeskeygenassist", 128, false, false},
	"PXOR": {"pxor", 128, false, false}, "PAND": {"pand", 128, false, false}, "POR": {"por", 128, false, false},
	"PCMPEQB": {"pcmpeqb", 128, false, false}, "PMOVMSKB": {"pmovmskb", 32, false, false},
	"PUNPCKLBW": {"punpcklbw", 128, false, false}, "PSHUFL": {"pshufd", 128, false, false},
	"PSHUFB": {"pshufb", 128, false, false}, "PADDD": {"paddd", 128, false, false}, "PADDQ": {"paddq", 128, false, false},
	"PCMPESTRI": {"pcmpestri", 128, false, true}, "PCMPISTRI": {"pcmpistri", 128, false, true},
	"SHA256RNDS2": {"sha256rnds2", 128, false, false}, "SHA256MSG1": {"sha256msg1", 128, false, false},
	"SHA256MSG2": {"sha256msg2", 128, false, false},
	"VPXOR":      {"vpxor", 256, false, false}, "VMOVDQU": {"vmovdqu", 256, false, false},
	"VPCMPEQB": {"vpcmpeqb", 256, false, false}, "VPMOVMSKB": {"vpmovmskb", 32, false, false},
	"VPBROADCASTB": {"vpbroadcastb", 256, false, false}, "VZEROUPPER": {"vzeroupper", 0, false, false},
}

type amd64Builder struct {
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

func buildAMD64InlineAsm(tf *TextFunc, fnIdx int, sig resolvedSig, res *symResolver, lblPrefix string) (asmPlan, error) {
	b := &amd64Builder{
		tf: tf, fnIdx: fnIdx, sig: sig, res: res,
		outOperand: make(map[int]int), inParamOp: make(map[int]int),
		inSymOp: make(map[string]int), inAddrOp: make(map[int]int),
		addrOutSet: make(map[int]bool), clobbers: make(map[string]bool),
		pcLabels: collectPCRelLabels(tf.Stmts, fnIdx, lblPrefix), lblPrefix: lblPrefix,
	}

	// Detect address-taken FP result slots (e.g. `LEAQ ret+32(FP), R8`).
	for _, st := range tf.Stmts {
		if st.Kind == StmtInstr && (st.Instr.Op == "LEAQ" || st.Instr.Op == "LEAL") &&
			len(st.Instr.Operands) >= 1 && st.Instr.Operands[0].Kind == OpMem && st.Instr.Operands[0].MemBase == MemFP {
			if slot, ok := sig.byOffset[st.Instr.Operands[0].Offset]; ok && slot.isOut {
				b.addrOutSet[slot.index] = true
			}
		}
	}

	// Reserve outputs ($0..$N-1), then parameter & address-taken result inputs.
	for _, r := range sig.results {
		if b.addrOutSet[r.index] {
			continue
		}
		c := "=&r"
		if r.kind == SlotF32 || r.kind == SlotF64 {
			c = "=&x"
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
	abiInt := []string{"%rax", "%rbx", "%rcx", "%rdi", "%rsi", "%r8", "%r9", "%r10", "%r11"}
	abiFlt := []string{"%xmm0", "%xmm1", "%xmm2", "%xmm3", "%xmm4", "%xmm5", "%xmm6", "%xmm7"}

	if sig.abi == ABIInternal && len(sig.params) > 0 {
		ii, fi := 0, 0
		for _, p := range sig.params {
			opIdx := b.inParamOp[p.index]
			if p.kind == SlotF32 || p.kind == SlotF64 {
				if fi < len(abiFlt) {
					mov := "movsd"
					if p.kind == SlotF32 {
						mov = "movss"
					}
					lines = append(lines, fmt.Sprintf("%s $%d, %s", mov, opIdx, abiFlt[fi]))
					b.clobberReg(abiFlt[fi])
					fi++
				}
			} else if ii < len(abiInt) {
				lines = append(lines, fmt.Sprintf("movq $%d, %s", opIdx, abiInt[ii]))
				b.clobberReg(abiInt[ii])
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
				lines = append(lines, "jmp "+exitLabel)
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
				if fi < len(abiFlt) {
					mov := "movsd"
					if r.kind == SlotF32 {
						mov = "movss"
					}
					lines = append(lines, fmt.Sprintf("%s %s, $%d", mov, abiFlt[fi], opIdx))
					fi++
				}
			} else if ii < len(abiInt) {
				lines = append(lines, fmt.Sprintf("movq %s, $%d", abiInt[ii], opIdx))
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

func (b *amd64Builder) localLabel(name string) string {
	return fmt.Sprintf("%s%d_%s", b.lblPrefix, b.fnIdx, name)
}

func (b *amd64Builder) bindParamInput(p resolvedSlot) int {
	if idx, ok := b.inParamOp[p.index]; ok {
		return idx
	}
	c := "r"
	if p.kind == SlotF32 || p.kind == SlotF64 {
		c = "x"
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputParam, paramIdx: p.index, constraint: c})
	b.inParamOp[p.index] = idx
	return idx
}

func (b *amd64Builder) bindAddrResultInput(resIdx int) int {
	if idx, ok := b.inAddrOp[resIdx]; ok {
		return idx
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputAddrOfResult, resultIdx: resIdx, constraint: "r"})
	b.inAddrOp[resIdx] = idx
	return idx
}

func (b *amd64Builder) bindSymInput(rawSym string) int {
	sym := b.res.resolveRaw(b.tf.FileIdx, rawSym)
	if idx, ok := b.inSymOp[sym]; ok {
		return idx
	}
	idx := len(b.outputs) + len(b.inputs)
	b.inputs = append(b.inputs, asmInput{kind: inputSymAddr, sym: sym, constraint: "r"})
	b.inSymOp[sym] = idx
	return idx
}

func (b *amd64Builder) clobberReg(attReg string) {
	if !strings.HasPrefix(attReg, "%") {
		return
	}
	r := attReg[1:]
	switch r {
	case "rax", "eax", "ax", "al", "ah":
		b.clobbers["~{rax}"] = true
	case "rbx", "ebx", "bx", "bl", "bh":
		b.clobbers["~{rbx}"] = true
	case "rcx", "ecx", "cx", "cl", "ch":
		b.clobbers["~{rcx}"] = true
	case "rdx", "edx", "dx", "dl", "dh":
		b.clobbers["~{rdx}"] = true
	case "rsi", "esi", "si", "sil":
		b.clobbers["~{rsi}"] = true
	case "rdi", "edi", "di", "dil":
		b.clobbers["~{rdi}"] = true
	case "rsp", "esp", "sp", "spl", "rbp", "ebp", "bp", "bpl":
	default:
		if strings.HasPrefix(r, "r") && len(r) >= 2 && (r[1] == '8' || r[1] == '9' || r[1] == '1') {
			b.clobbers["~{"+strings.TrimRight(r, "dwb")+"}"] = true
		} else if strings.HasPrefix(r, "xmm") || strings.HasPrefix(r, "ymm") || strings.HasPrefix(r, "zmm") {
			b.clobbers["~{"+r+"}"] = true
		}
	}
}

func (b *amd64Builder) translateInstr(ins Instr, instrSeq int) (string, error) {
	op := ins.Op
	if op == "PCALIGN" {
		if len(ins.Operands) == 1 && ins.Operands[0].Kind == OpImm && ins.Operands[0].Imm > 0 {
			return fmt.Sprintf(".balign %d", ins.Operands[0].Imm), nil
		}
		return "", nil
	}
	if jmp, ok := amd64BranchOps[op]; ok {
		if op == "CALL" {
			b.clobbers["~{memory}"], b.clobbers["~{cc}"] = true, true
		}
		if len(ins.Operands) != 1 {
			return "", fmt.Errorf("%s expects 1 operand, got %d", op, len(ins.Operands))
		}
		return jmp + " " + b.formatBranchTarget(ins.Operands[0], instrSeq), nil
	}
	if (op == "LEAQ" || op == "LEAL") && len(ins.Operands) == 2 && ins.Operands[0].Kind == OpMem {
		if ins.Operands[0].MemBase == MemFP {
			if slot, ok := b.sig.byOffset[ins.Operands[0].Offset]; ok && b.addrOutSet[slot.index] {
				dstStr := b.formatOperand(ins.Operands[1], 64)
				b.clobberReg(dstStr)
				b.clobbers["~{memory}"] = true
				return fmt.Sprintf("movq $%d, %s", b.inAddrOp[slot.index], dstStr), nil
			}
		}
		if ins.Operands[0].MemBase == MemSB && ins.Operands[0].IndexReg == "" {
			inIdx := b.bindSymInput(ins.Operands[0].Sym)
			dstStr := b.formatOperand(ins.Operands[1], 64)
			b.clobberReg(dstStr)
			if ins.Operands[0].Offset == 0 {
				return fmt.Sprintf("movq $%d, %s", inIdx, dstStr), nil
			}
			return fmt.Sprintf("leaq %d($%d), %s", ins.Operands[0].Offset, inIdx, dstStr), nil
		}
	}

	spec, ok := amd64Mnemonics[op]
	if !ok {
		spec = amd64OpSpec{mnem: strings.ToLower(op), width: inferAMD64Width(op), flags: true}
	}
	if spec.flags {
		b.clobbers["~{cc}"] = true
	}
	if len(ins.Operands) == 0 {
		return spec.mnem, nil
	}

	ops := append([]Operand(nil), ins.Operands...)
	if spec.rev && len(ops) == 2 {
		ops[0], ops[1] = ops[1], ops[0]
	}
	if !spec.rev {
		last := ops[len(ops)-1]
		if last.Kind == OpMem && (last.MemBase == MemReg || last.MemBase == MemSB || last.MemBase == MemSP) {
			b.clobbers["~{memory}"] = true
		}
	}

	formatted := make([]string, len(ops))
	for i, operand := range ops {
		w := spec.width
		if isAMD64ShiftOp(op) && i == 0 && operand.Kind == OpReg {
			w = 8
		}
		if (op == "PMOVMSKB" || op == "VPMOVMSKB" || op == "MOVD") && operand.Kind == OpReg && !isXMMReg(operand.Reg) {
			w = 32
		}
		s := b.formatOperand(operand, w)
		if !spec.rev && i == len(ops)-1 && operand.Kind == OpReg {
			b.clobberReg(s)
		}
		formatted[i] = s
	}

	switch op {
	case "PCMPESTRI", "PCMPISTRI":
		b.clobbers["~{rcx}"], b.clobbers["~{cc}"] = true, true
	case "MULQ", "DIVQ":
		b.clobbers["~{rax}"], b.clobbers["~{rdx}"] = true, true
	case "CPUID":
		b.clobbers["~{rax}"], b.clobbers["~{rbx}"], b.clobbers["~{rcx}"], b.clobbers["~{rdx}"] = true, true, true, true
	}
	return spec.mnem + " " + strings.Join(formatted, ", "), nil
}

func (b *amd64Builder) formatBranchTarget(op Operand, instrSeq int) string {
	switch op.Kind {
	case OpLabel:
		return b.localLabel(op.Sym)
	case OpMem:
		switch op.MemBase {
		case MemSB:
			return b.res.resolveRaw(b.tf.FileIdx, op.Sym)
		case MemPC:
			return fmt.Sprintf("%s%d_pc_%d", b.lblPrefix, b.fnIdx, instrSeq+int(op.Offset))
		default:
			return "*" + b.formatOperand(op, 64)
		}
	case OpReg:
		return "*" + amd64RegName(op.Reg, 64)
	default:
		return op.Raw
	}
}

func (b *amd64Builder) formatOperand(op Operand, width int) string {
	switch op.Kind {
	case OpImm:
		return fmt.Sprintf("$$%d", op.Imm)
	case OpSymAddr:
		return fmt.Sprintf("$%d", b.bindSymInput(op.Sym))
	case OpReg:
		return amd64RegName(op.Reg, width)
	case OpLabel:
		return b.localLabel(op.Sym)
	case OpMem:
		switch op.MemBase {
		case MemFP:
			if slot, ok := b.sig.byOffset[op.Offset]; ok {
				if slot.isOut {
					if outIdx, ok := b.outOperand[slot.index]; ok {
						return fmt.Sprintf("$%d", outIdx)
					}
					if inIdx, ok := b.inAddrOp[slot.index]; ok {
						return fmt.Sprintf("($%d)", inIdx)
					}
				}
				return fmt.Sprintf("$%d", b.bindParamInput(slot))
			}
			return fmt.Sprintf("%d(%%rbp)", op.Offset)
		case MemSB:
			return formatAMD64Mem(op.Offset, fmt.Sprintf("$%d", b.bindSymInput(op.Sym)), op.IndexReg, op.Scale)
		case MemSP:
			return formatAMD64Mem(op.Offset, "%rsp", op.IndexReg, op.Scale)
		case MemReg:
			base := ""
			if op.BaseReg != "" {
				base = amd64RegName(op.BaseReg, 64)
			}
			return formatAMD64Mem(op.Offset, base, op.IndexReg, op.Scale)
		}
	}
	return op.Raw
}

func formatAMD64Mem(off int64, base, indexReg string, scale int64) string {
	inner := fmt.Sprintf("(%s)", base)
	if indexReg != "" {
		sc := scale
		if sc == 0 {
			sc = 1
		}
		inner = fmt.Sprintf("(%s,%s,%d)", base, amd64RegName(indexReg, 64), sc)
	}
	if off != 0 {
		return fmt.Sprintf("%d%s", off, inner)
	}
	return inner
}

func isXMMReg(reg string) bool {
	return len(reg) >= 2 && (reg[0] == 'X' || reg[0] == 'Y' || reg[0] == 'Z') && isAllDigits(reg[1:])
}

func inferAMD64Width(op string) int {
	switch {
	case strings.HasSuffix(op, "L"):
		return 32
	case strings.HasSuffix(op, "W"):
		return 16
	case strings.HasSuffix(op, "B"):
		return 8
	default:
		return 64
	}
}

func isAMD64ShiftOp(op string) bool {
	switch op {
	case "SHLQ", "SHLL", "SHLW", "SHLB", "SHRQ", "SHRL", "SHRW", "SHRB",
		"SARQ", "SARL", "SARW", "SARB", "ROLQ", "ROLL", "RORQ", "RORL":
		return true
	}
	return false
}

var amd64GPForms = map[string][4]string{
	"AX": {"%rax", "%eax", "%ax", "%al"}, "BX": {"%rbx", "%ebx", "%bx", "%bl"},
	"CX": {"%rcx", "%ecx", "%cx", "%cl"}, "DX": {"%rdx", "%edx", "%dx", "%dl"},
	"SI": {"%rsi", "%esi", "%si", "%sil"}, "DI": {"%rdi", "%edi", "%di", "%dil"},
	"BP": {"%rbp", "%ebp", "%bp", "%bpl"}, "SP": {"%rsp", "%esp", "%sp", "%spl"},
}

func amd64RegName(reg string, width int) string {
	if len(reg) >= 2 && isAllDigits(reg[1:]) {
		switch reg[0] {
		case 'X':
			return "%xmm" + reg[1:]
		case 'Y':
			return "%ymm" + reg[1:]
		case 'Z':
			return "%zmm" + reg[1:]
		case 'K':
			return "%k" + reg[1:]
		}
	}
	if forms, ok := amd64GPForms[reg]; ok {
		switch width {
		case 8:
			return forms[3]
		case 16:
			return forms[2]
		case 32:
			return forms[1]
		default:
			return forms[0]
		}
	}
	if strings.HasPrefix(reg, "R") && len(reg) >= 2 {
		lower := strings.ToLower(reg)
		switch reg[len(reg)-1] {
		case 'B', 'W', 'D':
			return "%" + lower
		case 'L':
			return "%" + lower[:len(lower)-1] + "d"
		}
		if isAllDigits(reg[1:]) {
			switch width {
			case 8:
				return "%" + lower + "b"
			case 16:
				return "%" + lower + "w"
			case 32:
				return "%" + lower + "d"
			default:
				return "%" + lower
			}
		}
	}
	return "%" + strings.ToLower(reg)
}
