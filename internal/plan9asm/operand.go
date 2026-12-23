package plan9asm

import (
	"fmt"
	"strconv"
	"strings"
)

// --- Constant & Preprocessor Integer Expression Evaluator (Precedence Climbing) ---

func evalPPExpr(expr string, macros map[string]macroDef) (int64, error) {
	budget := &macroBudget{}
	expanded := expandMacros(resolveDefined(expr, macros), macros, 0, nil, budget)
	if budget.exceeded {
		return 0, fmt.Errorf("%s", budget.reason)
	}
	p := exprParser{s: expanded, allowUnknownZero: true}
	v, err := p.parseBin(1)
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("unexpected trailing token %q", p.s[p.pos:])
	}
	return v, nil
}

func resolveDefined(s string, macros map[string]macroDef) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if isMacroIdentStart(s[i]) {
			start := i
			for i < len(s) && isMacroIdentByte(s[i]) {
				i++
			}
			if tok := s[start:i]; tok == "defined" {
				j := i
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				hasParen := j < len(s) && s[j] == '('
				if hasParen {
					for j++; j < len(s) && (s[j] == ' ' || s[j] == '\t'); j++ {
					}
				}
				nStart := j
				for j < len(s) && isMacroIdentByte(s[j]) {
					j++
				}
				name := s[nStart:j]
				if hasParen {
					for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
						j++
					}
					if j < len(s) && s[j] == ')' {
						j++
					}
				}
				if _, ok := macros[name]; ok {
					out.WriteByte('1')
				} else {
					out.WriteByte('0')
				}
				i = j
				continue
			} else {
				out.WriteString(tok)
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func evalConstInt(s string) (int64, error) {
	p := exprParser{s: strings.TrimSpace(s)}
	if p.s == "" {
		return 0, fmt.Errorf("empty integer expression")
	}
	v, err := p.parseBin(1)
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("unexpected token %q in integer expression %q", p.s[p.pos:], s)
	}
	return v, nil
}

func evalConstUint64(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
		if u, err := strconv.ParseUint(s, 0, 64); err == nil {
			return u, nil
		}
	}
	v, err := evalConstInt(s)
	return uint64(v), err
}

type exprParser struct {
	s                string
	pos              int
	allowUnknownZero bool
}

func (p *exprParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *exprParser) peekBinOp() (op string, prec int) {
	p.skipSpace()
	rem := p.s[p.pos:]
	for _, entry := range []struct {
		tok  string
		prec int
	}{
		{"||", 1}, {"&&", 2}, {"==", 6}, {"!=", 6},
		{"<=", 7}, {">=", 7}, {"<<", 8}, {">>", 8},
		{"|", 3}, {"^", 4}, {"&", 5},
		{"<", 7}, {">", 7}, {"+", 9}, {"-", 9},
		{"*", 10}, {"/", 10}, {"%", 10},
	} {
		if strings.HasPrefix(rem, entry.tok) {
			return entry.tok, entry.prec
		}
	}
	return "", 0
}

func (p *exprParser) parseBin(minPrec int) (int64, error) {
	lhs, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	for {
		op, prec := p.peekBinOp()
		if prec < minPrec {
			return lhs, nil
		}
		p.pos += len(op)
		rhs, err := p.parseBin(prec + 1)
		if err != nil {
			return 0, err
		}
		switch op {
		case "||":
			lhs = boolInt(lhs != 0 || rhs != 0)
		case "&&":
			lhs = boolInt(lhs != 0 && rhs != 0)
		case "|":
			lhs |= rhs
		case "^":
			lhs ^= rhs
		case "&":
			lhs &= rhs
		case "==":
			lhs = boolInt(lhs == rhs)
		case "!=":
			lhs = boolInt(lhs != rhs)
		case "<":
			lhs = boolInt(lhs < rhs)
		case "<=":
			lhs = boolInt(lhs <= rhs)
		case ">":
			lhs = boolInt(lhs > rhs)
		case ">=":
			lhs = boolInt(lhs >= rhs)
		case "<<":
			lhs <<= uint(rhs)
		case ">>":
			lhs >>= uint(rhs)
		case "+":
			lhs += rhs
		case "-":
			lhs -= rhs
		case "*":
			lhs *= rhs
		case "/":
			if rhs == 0 {
				return 0, fmt.Errorf("division by zero")
			}
			lhs /= rhs
		case "%":
			if rhs == 0 {
				return 0, fmt.Errorf("modulo by zero")
			}
			lhs %= rhs
		}
	}
}

func (p *exprParser) parseUnary() (int64, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("unexpected end of expression")
	}
	switch p.s[p.pos] {
	case '+':
		p.pos++
		return p.parseUnary()
	case '-':
		p.pos++
		v, err := p.parseUnary()
		return -v, err
	case '~':
		p.pos++
		v, err := p.parseUnary()
		return ^v, err
	case '!':
		p.pos++
		v, err := p.parseUnary()
		return boolInt(v == 0), err
	case '(':
		p.pos++
		v, err := p.parseBin(1)
		if err != nil {
			return 0, err
		}
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("missing closing ')' in expression")
		}
		p.pos++
		return v, nil
	case '\'':
		end, closed := scanQuoted(p.s, p.pos)
		if !closed || end <= p.pos+2 {
			return 0, fmt.Errorf("unclosed character literal")
		}
		r, _, _, err := strconv.UnquoteChar(p.s[p.pos+1:end-1], '\'')
		if err != nil {
			return 0, err
		}
		p.pos = end
		return int64(r), nil
	}
	if p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		start := p.pos
		for p.pos < len(p.s) && isMacroIdentByte(p.s[p.pos]) {
			p.pos++
		}
		u, err := strconv.ParseUint(strings.TrimRight(p.s[start:p.pos], "uUlL"), 0, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid integer literal %q", p.s[start:p.pos])
		}
		return int64(u), nil
	}
	if isMacroIdentStart(p.s[p.pos]) {
		start := p.pos
		for p.pos < len(p.s) && isMacroIdentByte(p.s[p.pos]) {
			p.pos++
		}
		if p.allowUnknownZero {
			return 0, nil
		}
		return 0, fmt.Errorf("undefined identifier %q", p.s[start:p.pos])
	}
	return 0, fmt.Errorf("unexpected character %q", p.s[p.pos])
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func parseSBSymRef(s string) (rawSym string, off int64, ok bool) {
	if !strings.HasSuffix(s, "(SB)") {
		return "", 0, false
	}
	inner := strings.TrimSpace(s[:len(s)-4])
	if inner == "" {
		return "", 0, false
	}
	return splitSymOffset(inner)
}

func splitSymOffset(s string) (sym string, off int64, ok bool) {
	angle, opIdx := 0, -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '+', '-':
			if angle == 0 && i > 0 {
				opIdx = i
			}
		}
	}
	if opIdx < 0 {
		return s, 0, true
	}
	disp, err := evalConstInt(strings.TrimSpace(s[opIdx:]))
	if err != nil {
		if s[opIdx] == '-' {
			return s, 0, true
		}
		return "", 0, false
	}
	return strings.TrimSpace(s[:opIdx]), disp, true
}

func parseOperand(raw string) (Operand, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Operand{}, fmt.Errorf("empty operand")
	}
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return Operand{}, fmt.Errorf("missing closing ']' in register list")
		}
		var regs []string
		for _, it := range strings.Split(strings.TrimSpace(s[1:len(s)-1]), ",") {
			if it = strings.TrimSpace(it); it == "" {
				return Operand{}, fmt.Errorf("empty element in register list")
			}
			regs = append(regs, it)
		}
		return Operand{Kind: OpRegList, Raw: s, RegList: regs}, nil
	}
	if strings.HasPrefix(s, "$") {
		expr := strings.TrimSpace(s[1:])
		if sym, off, ok := parseSBSymRef(expr); ok {
			return Operand{Kind: OpSymAddr, Raw: s, MemBase: MemSB, Sym: sym, Offset: off}, nil
		}
		if sym, off, ok := parseFPSymRef(expr); ok {
			return Operand{Kind: OpSymAddr, Raw: s, MemBase: MemFP, Sym: sym, Offset: off}, nil
		}
		if u, err := evalConstUint64(expr); err == nil {
			return Operand{Kind: OpImm, Raw: s, Imm: int64(u), UImm: u}, nil
		}
		if f, err := strconv.ParseFloat(expr, 64); err == nil {
			return Operand{Kind: OpFloatImm, Raw: s, FloatImm: f}, nil
		}
		return Operand{}, fmt.Errorf("invalid immediate %q", s)
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && strings.Contains(s, ",") {
		parts := strings.Split(strings.TrimSpace(s[1:len(s)-1]), ",")
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
			return Operand{Kind: OpRegPair, Raw: s, RegList: []string{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])}}, nil
		}
	}
	if strings.Contains(s, "(") {
		return parseMemOperand(s)
	}
	if shiftOp, ok := parseShiftOperand(s); ok {
		return shiftOp, nil
	}
	if looksLikeReg(s) {
		return Operand{Kind: OpReg, Raw: s, Reg: s}, nil
	}
	return Operand{Kind: OpLabel, Raw: s, Sym: s}, nil
}

func parseMemOperand(s string) (Operand, error) {
	var groups []string
	cur := s
	for strings.HasSuffix(cur, ")") {
		depth, openIdx := 0, -1
		for i := len(cur) - 1; i >= 0; i-- {
			if cur[i] == ')' {
				depth++
			} else if cur[i] == '(' {
				depth--
				if depth == 0 {
					openIdx = i
					break
				}
			}
		}
		if openIdx < 0 {
			return Operand{}, fmt.Errorf("unbalanced parentheses in %q", s)
		}
		groups = append([]string{strings.TrimSpace(cur[openIdx+1 : len(cur)-1])}, groups...)
		cur = strings.TrimSpace(cur[:openIdx])
	}
	// Preserve parenthesized displacement prefix like `(16+8)(SP)`.
	if len(groups) == 2 && cur == "" && (groups[1] == "SB" || groups[1] == "FP" || groups[1] == "SP" || groups[1] == "PC") {
		cur = "(" + groups[0] + ")"
		groups = groups[1:]
	}
	if len(groups) == 0 || len(groups) > 2 {
		return Operand{}, fmt.Errorf("invalid memory operand %q", s)
	}

	op := Operand{Kind: OpMem, Raw: s}
	if idxReg, scale, isIdx := parseIndexScale(groups[0]); isIdx && len(groups) == 1 {
		op.IndexReg, op.Scale = idxReg, scale
	} else {
		switch groups[0] {
		case "SB":
			op.MemBase = MemSB
		case "FP":
			op.MemBase = MemFP
		case "SP":
			op.MemBase = MemSP
		case "PC":
			op.MemBase = MemPC
		default:
			op.MemBase, op.BaseReg = MemReg, groups[0]
		}
	}
	if len(groups) == 2 {
		if idxReg, scale, ok := parseIndexScale(groups[1]); ok {
			op.IndexReg, op.Scale = idxReg, scale
		} else {
			op.IndexReg, op.Scale = groups[1], 1
		}
	}
	if cur != "" {
		switch op.MemBase {
		case MemSB, MemFP, MemSP:
			if disp, err := evalConstInt(cur); err == nil {
				op.Offset = disp
			} else if sym, off, ok := splitSymOffset(cur); ok {
				op.Sym, op.Offset = sym, off
			} else {
				return Operand{}, fmt.Errorf("invalid symbol/offset prefix %q", cur)
			}
		default:
			disp, err := evalConstInt(cur)
			if err != nil {
				return Operand{}, fmt.Errorf("invalid memory displacement %q: %v", cur, err)
			}
			op.Offset = disp
		}
	}
	return op, nil
}

func parseFPSymRef(s string) (sym string, off int64, ok bool) {
	if !strings.HasSuffix(s, "(FP)") {
		return "", 0, false
	}
	inner := strings.TrimSpace(s[:len(s)-4])
	if inner == "" {
		return "", 0, true
	}
	if disp, err := evalConstInt(inner); err == nil {
		return "", disp, true
	}
	return splitSymOffset(inner)
}

func parseIndexScale(g string) (reg string, scale int64, ok bool) {
	if regPart, scalePart, found := strings.Cut(g, "*"); found {
		sc, err := evalConstInt(scalePart)
		if err != nil || (sc != 1 && sc != 2 && sc != 4 && sc != 8) {
			return "", 0, false
		}
		return strings.TrimSpace(regPart), sc, true
	}
	if regPart, shiftPart, found := strings.Cut(g, "<<"); found {
		sh, err := evalConstInt(shiftPart)
		if err != nil || sh < 0 || sh > 3 {
			return "", 0, false
		}
		return strings.TrimSpace(regPart), 1 << uint(sh), true
	}
	return "", 0, false
}

func parseShiftOperand(s string) (Operand, bool) {
	for _, pair := range []struct{ tok, op string }{{"<<", "LSL"}, {">>", "LSR"}, {"->", "ASR"}, {"@>", "ROR"}} {
		if lhs, rhs, ok := strings.Cut(s, pair.tok); ok && lhs != "" && rhs != "" {
			res := Operand{Kind: OpShift, Raw: s, Reg: strings.TrimSpace(lhs), ShiftOp: pair.op}
			if amt, err := evalConstInt(rhs); err == nil {
				res.ShiftAmt = amt
			} else {
				res.ShiftReg = strings.TrimSpace(rhs)
			}
			return res, true
		}
	}
	if base, ext, ok := strings.Cut(s, "."); ok {
		switch ext {
		case "UXTB", "UXTH", "UXTW", "UXTX", "SXTB", "SXTH", "SXTW", "SXTX":
			return Operand{Kind: OpShift, Raw: s, Reg: base, ShiftOp: ext}, true
		}
	}
	return Operand{}, false
}

func looksLikeReg(s string) bool {
	if s == "" {
		return false
	}
	if base, _, ok := strings.Cut(s, "."); ok {
		return len(base) >= 2 && (base[0] == 'V' || base[0] == 'Q') && isAllDigits(base[1:])
	}
	switch s {
	case "AX", "BX", "CX", "DX", "SI", "DI", "BP", "SP",
		"AL", "BL", "CL", "DL", "AH", "BH", "CH", "DH", "SIL", "DIL", "BPL", "SPL",
		"EAX", "EBX", "ECX", "EDX", "ESI", "EDI", "EBP", "ESP",
		"RAX", "RBX", "RCX", "RDX", "RSI", "RDI", "RBP", "RSP",
		"CS", "DS", "ES", "FS", "GS", "SS", "ZR", "LR", "g", "NZCV", "FPSR", "FPCR":
		return true
	}
	if len(s) >= 2 {
		switch s[0] {
		case 'R':
			body := s[1:]
			if isAllDigits(body) {
				return true
			}
			if len(body) >= 2 && isAllDigits(body[:len(body)-1]) {
				return strings.ContainsRune("BWDL", rune(body[len(body)-1]))
			}
		case 'X', 'Y', 'Z', 'V', 'F', 'K', 'M':
			return isAllDigits(s[1:])
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
