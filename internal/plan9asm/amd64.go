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
	"NEGQ": {"negq", 64, false, true}, "NEGL": {"negl", 32, false, true}, "NEGW": {"negw", 16, false, true}, "NEGB": {"negb", 8, false, true},
	"NOTQ": {"notq", 64, false, false}, "NOTL": {"notl", 32, false, false}, "NOTW": {"notw", 16, false, false}, "NOTB": {"notb", 8, false, false},
	"INCQ": {"incq", 64, false, true}, "INCL": {"incl", 32, false, true}, "INCW": {"incw", 16, false, true}, "INCB": {"incb", 8, false, true},
	"DECQ": {"decq", 64, false, true}, "DECL": {"decl", 32, false, true}, "DECW": {"decw", 16, false, true}, "DECB": {"decb", 8, false, true},
	"IMULQ": {"imulq", 64, false, true}, "IMULL": {"imull", 32, false, true}, "IMULW": {"imulw", 16, false, true},
	"MULQ": {"mulq", 64, false, true}, "MULL": {"mull", 32, false, true}, "MULW": {"mulw", 16, false, true}, "MULB": {"mulb", 8, false, true},
	"DIVQ": {"divq", 64, false, true}, "DIVL": {"divl", 32, false, true}, "DIVW": {"divw", 16, false, true}, "DIVB": {"divb", 8, false, true},
	"IDIVQ": {"idivq", 64, false, true}, "IDIVL": {"idivl", 32, false, true}, "IDIVW": {"idivw", 16, false, true}, "IDIVB": {"idivb", 8, false, true},
	"CDQ": {"cltd", 32, false, false}, "CQO": {"cqto", 64, false, false}, "CWD": {"cwtd", 16, false, false},
	"XCHGQ": {"xchgq", 64, false, false}, "XCHGL": {"xchgl", 32, false, false}, "XCHGW": {"xchgw", 16, false, false}, "XCHGB": {"xchgb", 8, false, false},
	"XADDQ": {"xaddq", 64, false, true}, "XADDL": {"xaddl", 32, false, true}, "XADDW": {"xaddw", 16, false, true}, "XADDB": {"xaddb", 8, false, true},
	"CMPXCHGQ": {"cmpxchgq", 64, false, true}, "CMPXCHGL": {"cmpxchgl", 32, false, true}, "CMPXCHGW": {"cmpxchgw", 16, false, true}, "CMPXCHGB": {"cmpxchgb", 8, false, true},
	"CMPXCHG8B": {"cmpxchg8b", 64, false, true}, "CMPXCHG16B": {"cmpxchg16b", 64, false, true},
	"SHLDQ": {"shldq", 64, false, true}, "SHLDL": {"shldl", 32, false, true}, "SHLDW": {"shldw", 16, false, true},
	"SHRDQ": {"shrdq", 64, false, true}, "SHRDL": {"shrdl", 32, false, true}, "SHRDW": {"shrdw", 16, false, true},
	"PUSHQ": {"pushq", 64, false, false}, "PUSHL": {"pushl", 32, false, false}, "PUSHW": {"pushw", 16, false, false}, "PUSHFQ": {"pushfq", 64, false, false},
	"POPQ": {"popq", 64, false, false}, "POPL": {"popl", 32, false, false}, "POPW": {"popw", 16, false, false}, "POPFQ": {"popfq", 64, false, true},
	"MOVSB": {"movsb", 8, false, false}, "MOVSW": {"movsw", 16, false, false}, "MOVSL": {"movsl", 32, false, false}, "MOVSQ": {"movsq", 64, false, false},
	"STOSB": {"stosb", 8, false, false}, "STOSW": {"stosw", 16, false, false}, "STOSL": {"stosl", 32, false, false}, "STOSQ": {"stosq", 64, false, false},
	"SCASB": {"scasb", 8, false, true}, "SCASW": {"scasw", 16, false, true}, "SCASL": {"scasl", 32, false, true}, "SCASQ": {"scasq", 64, false, true},
	"CMPSB": {"cmpsb", 8, false, true}, "CMPSW": {"cmpsw", 16, false, true}, "CMPSL": {"cmpsl", 32, false, true}, "CMPSQ": {"cmpsq", 64, false, true},
	"LODSB": {"lodsb", 8, false, false}, "LODSW": {"lodsw", 16, false, false}, "LODSL": {"lodsl", 32, false, false}, "LODSQ": {"lodsq", 64, false, false},
	"SETEQ": {"sete", 8, false, false}, "SETE": {"sete", 8, false, false}, "SETNE": {"setne", 8, false, false},
	"SETCS": {"setb", 8, false, false}, "SETLO": {"setb", 8, false, false}, "SETB": {"setb", 8, false, false},
	"SETCC": {"setae", 8, false, false}, "SETHS": {"setae", 8, false, false}, "SETAE": {"setae", 8, false, false},
	"SETLS": {"setbe", 8, false, false}, "SETBE": {"setbe", 8, false, false}, "SETHI": {"seta", 8, false, false}, "SETA": {"seta", 8, false, false},
	"SETLT": {"setl", 8, false, false}, "SETL": {"setl", 8, false, false}, "SETLE": {"setle", 8, false, false},
	"SETGT": {"setg", 8, false, false}, "SETG": {"setg", 8, false, false}, "SETGE": {"setge", 8, false, false},
	"SETMI": {"sets", 8, false, false}, "SETS": {"sets", 8, false, false}, "SETPL": {"setns", 8, false, false}, "SETNS": {"setns", 8, false, false},
	"SETO": {"seto", 8, false, false}, "SETNO": {"setno", 8, false, false},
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

	// Detect address-taken FP result slots (e.g. `LEAQ ret+32(FP), R8` or `MOVQ $ret+32(FP), R8`).
	for _, st := range tf.Stmts {
		if st.Kind != StmtInstr || len(st.Instr.Operands) < 1 {
			continue
		}
		op0 := st.Instr.Operands[0]
		isFPAddr := ((st.Instr.Op == "LEAQ" || st.Instr.Op == "LEAL") && op0.Kind == OpMem && op0.MemBase == MemFP) ||
			(op0.Kind == OpSymAddr && op0.MemBase == MemFP)
		if isFPAddr {
			if slot, ok := sig.byOffset[op0.Offset]; ok && slot.isOut {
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
			b.clobberAMD64Call()
		}
		if len(ins.Operands) != 1 {
			return "", fmt.Errorf("%s expects 1 operand, got %d", op, len(ins.Operands))
		}
		tgt, err := b.formatBranchTarget(ins.Operands[0], instrSeq)
		if err != nil {
			return "", err
		}
		return jmp + " " + tgt, nil
	}
	if len(ins.Operands) == 2 && ins.Operands[0].MemBase == MemFP &&
		(((op == "LEAQ" || op == "LEAL") && ins.Operands[0].Kind == OpMem) ||
			((op == "MOVQ" || op == "MOVL") && ins.Operands[0].Kind == OpSymAddr)) {
		slot, ok := b.sig.byOffset[ins.Operands[0].Offset]
		if !ok {
			return "", fmt.Errorf("unknown FP slot offset %d in %s", ins.Operands[0].Offset, b.tf.Sym)
		}
		if b.addrOutSet[slot.index] {
			dstStr, err := b.formatOperand(ins.Operands[1], 64)
			if err != nil {
				return "", err
			}
			b.clobberReg(dstStr)
			b.clobbers["~{memory}"] = true
			return fmt.Sprintf("movq $%d, %s", b.inAddrOp[slot.index], dstStr), nil
		}
		return "", fmt.Errorf("cannot take address of non-result FP slot offset %d in %s", ins.Operands[0].Offset, b.tf.Sym)
	}
	if (op == "LEAQ" || op == "LEAL") && len(ins.Operands) == 2 && ins.Operands[0].Kind == OpMem {
		if ins.Operands[0].MemBase == MemSB && ins.Operands[0].IndexReg == "" {
			inIdx := b.bindSymInput(ins.Operands[0].Sym)
			dstStr, err := b.formatOperand(ins.Operands[1], 64)
			if err != nil {
				return "", err
			}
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
	// Record op-specific implicit clobbers BEFORE the zero-operand early return
	// so zero-operand instructions (CPUID, CQO, CDQ, MOVSQ, STOSQ, etc.) declare
	// all registers, flags, and memory they modify.
	b.recordImplicitClobbers(op, ins.Operands)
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
		s, err := b.formatOperand(operand, w)
		if err != nil {
			return "", err
		}
		if !spec.rev && i == len(ops)-1 && operand.Kind == OpReg {
			b.clobberReg(s)
		}
		formatted[i] = s
	}

	return spec.mnem + " " + strings.Join(formatted, ", "), nil
}

func (b *amd64Builder) clobberAMD64Call() {
	for _, r := range []string{
		"~{rax}", "~{rcx}", "~{rdx}", "~{rsi}", "~{rdi}",
		"~{r8}", "~{r9}", "~{r10}", "~{r11}",
		"~{xmm0}", "~{xmm1}", "~{xmm2}", "~{xmm3}", "~{xmm4}", "~{xmm5}", "~{xmm6}", "~{xmm7}",
		"~{xmm8}", "~{xmm9}", "~{xmm10}", "~{xmm11}", "~{xmm12}", "~{xmm13}", "~{xmm14}", "~{xmm15}",
		"~{cc}", "~{memory}",
	} {
		b.clobbers[r] = true
	}
}

func (b *amd64Builder) recordImplicitClobbers(op string, ops []Operand) {
	switch op {
	case "CPUID":
		b.clobbers["~{rax}"], b.clobbers["~{rbx}"], b.clobbers["~{rcx}"], b.clobbers["~{rdx}"] = true, true, true, true
	case "XGETBV", "RDTSC":
		b.clobbers["~{rax}"], b.clobbers["~{rdx}"] = true, true
	case "RDTSCP":
		b.clobbers["~{rax}"], b.clobbers["~{rcx}"], b.clobbers["~{rdx}"] = true, true, true
	case "PCMPESTRI", "PCMPISTRI":
		b.clobbers["~{rcx}"], b.clobbers["~{cc}"] = true, true
	case "LOCK":
		b.clobbers["~{memory}"] = true
	case "MOVSB", "MOVSW", "MOVSL", "MOVSQ", "CMPSB", "CMPSW", "CMPSL", "CMPSQ":
		b.clobbers["~{rsi}"], b.clobbers["~{rdi}"], b.clobbers["~{rcx}"], b.clobbers["~{memory}"], b.clobbers["~{cc}"] = true, true, true, true, true
	case "STOSB", "STOSW", "STOSL", "STOSQ", "SCASB", "SCASW", "SCASL", "SCASQ", "LODSB", "LODSW", "LODSL", "LODSQ":
		b.clobbers["~{rax}"], b.clobbers["~{rsi}"], b.clobbers["~{rdi}"], b.clobbers["~{rcx}"], b.clobbers["~{memory}"], b.clobbers["~{cc}"] = true, true, true, true, true, true
	case "MULB", "MULW", "MULL", "MULQ", "DIVB", "DIVW", "DIVL", "DIVQ", "IDIVB", "IDIVW", "IDIVL", "IDIVQ", "CDQ", "CQO", "CWD":
		b.clobbers["~{rax}"], b.clobbers["~{rdx}"], b.clobbers["~{cc}"] = true, true, true
	case "IMULB", "IMULW", "IMULL", "IMULQ":
		if len(ops) == 1 {
			b.clobbers["~{rax}"], b.clobbers["~{rdx}"], b.clobbers["~{cc}"] = true, true, true
		}
	case "CBW", "CWDE", "CDQE":
		b.clobbers["~{rax}"] = true
	case "XCHGB", "XCHGW", "XCHGL", "XCHGQ", "XADDB", "XADDW", "XADDL", "XADDQ":
		if strings.HasPrefix(op, "XADD") {
			b.clobbers["~{cc}"] = true
		}
		for _, o := range ops {
			if o.Kind == OpReg {
				b.clobberReg(amd64RegName(o.Reg, 64))
			} else if o.Kind == OpMem && o.MemBase != MemFP {
				b.clobbers["~{memory}"] = true
			}
		}
	case "CMPXCHGB", "CMPXCHGW", "CMPXCHGL", "CMPXCHGQ":
		b.clobbers["~{rax}"], b.clobbers["~{cc}"] = true, true
		for _, o := range ops {
			if o.Kind == OpReg {
				b.clobberReg(amd64RegName(o.Reg, 64))
			} else if o.Kind == OpMem && o.MemBase != MemFP {
				b.clobbers["~{memory}"] = true
			}
		}
	case "CMPXCHG8B", "CMPXCHG16B":
		b.clobbers["~{rax}"], b.clobbers["~{rdx}"], b.clobbers["~{cc}"], b.clobbers["~{memory}"] = true, true, true, true
	case "SHLDW", "SHLDL", "SHLDQ", "SHRDW", "SHRDL", "SHRDQ":
		b.clobbers["~{cc}"] = true
		for i, o := range ops {
			if i > 0 && o.Kind == OpReg {
				b.clobberReg(amd64RegName(o.Reg, 64))
			} else if o.Kind == OpMem && o.MemBase != MemFP {
				b.clobbers["~{memory}"] = true
			}
		}
	case "PUSHW", "PUSHL", "PUSHQ", "PUSHFQ":
		b.clobbers["~{rsp}"], b.clobbers["~{memory}"] = true, true
	case "POPW", "POPL", "POPQ", "POPFQ":
		b.clobbers["~{rsp}"], b.clobbers["~{memory}"] = true, true
		if len(ops) == 1 && ops[0].Kind == OpReg {
			b.clobberReg(amd64RegName(ops[0].Reg, 64))
		}
	}
}

func (b *amd64Builder) formatBranchTarget(op Operand, instrSeq int) (string, error) {
	switch op.Kind {
	case OpLabel:
		return b.localLabel(op.Sym), nil
	case OpMem:
		switch op.MemBase {
		case MemSB:
			return b.res.resolveRaw(b.tf.FileIdx, op.Sym), nil
		case MemPC:
			return fmt.Sprintf("%s%d_pc_%d", b.lblPrefix, b.fnIdx, instrSeq+int(op.Offset)), nil
		default:
			s, err := b.formatOperand(op, 64)
			if err != nil {
				return "", err
			}
			return "*" + s, nil
		}
	case OpReg:
		return "*" + amd64RegName(op.Reg, 64), nil
	default:
		return op.Raw, nil
	}
}

func (b *amd64Builder) formatOperand(op Operand, width int) (string, error) {
	switch op.Kind {
	case OpImm:
		return fmt.Sprintf("$$%d", op.Imm), nil
	case OpSymAddr:
		if op.MemBase == MemFP {
			slot, ok := b.sig.byOffset[op.Offset]
			if !ok {
				return "", fmt.Errorf("unknown FP slot offset %d in %s", op.Offset, b.tf.Sym)
			}
			if b.addrOutSet[slot.index] {
				return fmt.Sprintf("$%d", b.inAddrOp[slot.index]), nil
			}
			return "", fmt.Errorf("cannot take address of non-result FP slot offset %d in %s", op.Offset, b.tf.Sym)
		}
		return fmt.Sprintf("$%d", b.bindSymInput(op.Sym)), nil
	case OpReg:
		return amd64RegName(op.Reg, width), nil
	case OpLabel:
		return b.localLabel(op.Sym), nil
	case OpMem:
		switch op.MemBase {
		case MemFP:
			if slot, ok := b.sig.byOffset[op.Offset]; ok {
				if slot.isOut {
					if outIdx, ok := b.outOperand[slot.index]; ok {
						return fmt.Sprintf("$%d", outIdx), nil
					}
					if inIdx, ok := b.inAddrOp[slot.index]; ok {
						return fmt.Sprintf("($%d)", inIdx), nil
					}
				}
				return fmt.Sprintf("$%d", b.bindParamInput(slot)), nil
			}
			return "", fmt.Errorf("unknown FP slot offset %d in %s", op.Offset, b.tf.Sym)
		case MemSB:
			return formatAMD64Mem(op.Offset, fmt.Sprintf("$%d", b.bindSymInput(op.Sym)), op.IndexReg, op.Scale), nil
		case MemSP:
			return formatAMD64Mem(op.Offset, "%rsp", op.IndexReg, op.Scale), nil
		case MemReg:
			base := ""
			if op.BaseReg != "" {
				base = amd64RegName(op.BaseReg, 64)
			}
			return formatAMD64Mem(op.Offset, base, op.IndexReg, op.Scale), nil
		}
	}
	return op.Raw, nil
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
