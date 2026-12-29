package plan9asm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/p9ir"
)

func parseLLVMFuncSymAfterAt(s string) (sym string, afterIdx int, ok bool) {
	at := strings.IndexByte(s, '@')
	if at < 0 || at+1 >= len(s) {
		return "", 0, false
	}
	rest := s[at+1:]
	if rest[0] == '"' {
		end := strings.IndexByte(rest[1:], '"')
		if end < 0 {
			return "", 0, false
		}
		sym = rest[1 : 1+end]
		return sym, at + 3 + end, true
	}
	end := 0
	for end < len(rest) {
		c := rest[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' || c == '$' {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return "", 0, false
	}
	return rest[:end], at + 1 + end, true
}

func parseLLVMDirectCall(line string) (retTy, sym, rawArgs string, ok bool) {
	// Match `[%dst = ][tail |musttail |notail ]call [<cc> ]<retTy> @<sym>(<args>)`.
	if idx := strings.Index(line, " = "); idx >= 0 {
		line = strings.TrimSpace(line[idx+3:])
	}
	for _, pfx := range []string{"musttail ", "notail ", "tail "} {
		if strings.HasPrefix(line, pfx) {
			line = strings.TrimSpace(line[len(pfx):])
			break
		}
	}
	if !strings.HasPrefix(line, "call ") {
		return "", "", "", false
	}
	rest := strings.TrimSpace(line[len("call "):])
	// Ignore inline asm calls.
	if strings.Contains(rest, " asm ") {
		return "", "", "", false
	}
	at := strings.IndexByte(rest, '@')
	if at <= 0 {
		return "", "", "", false
	}
	retPart := strings.TrimSpace(rest[:at])
	// Strip optional fast-math / calling-convention prefixes before return type.
	for _, tok := range []string{"fastcc ", "ccc ", "coldcc ", "cc ", "swiftcc "} {
		if strings.HasPrefix(retPart, tok) {
			retPart = strings.TrimSpace(retPart[len(tok):])
		}
	}
	if retPart == "" {
		return "", "", "", false
	}
	parsedSym, afterAt, found := parseLLVMFuncSymAfterAt(rest[at:])
	if !found {
		return "", "", "", false
	}
	afterSym := rest[at+afterAt:]
	if len(afterSym) == 0 || afterSym[0] != '(' {
		return "", "", "", false
	}
	depth := 0
	closeIdx := -1
	for i := 0; i < len(afterSym); i++ {
		switch afterSym[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	return retPart, parsedSym, strings.TrimSpace(afterSym[1:closeIdx]), true
}

func extractLLVMParamTypes(rawArgs string) string {
	if rawArgs == "" {
		return ""
	}
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(rawArgs); i++ {
		switch rawArgs[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, stripLLVMOperand(rawArgs[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, stripLLVMOperand(rawArgs[start:]))
	return strings.Join(parts, ", ")
}

func stripLLVMOperand(arg string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ""
	}
	// Strip the trailing operand token (after the last top-level space) so
	// e.g. `ptr %arg0` -> `ptr`, `{ ptr, i64 } %v1` -> `{ ptr, i64 }`,
	// `i32 0` -> `i32`, `ptr noundef %p` -> `ptr noundef`.
	depth := 0
	lastSpace := -1
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ' ', '\t':
			if depth == 0 {
				lastSpace = i
			}
		}
	}
	if lastSpace > 0 {
		return strings.TrimSpace(arg[:lastSpace])
	}
	return arg
}

func stripSBRef(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasSuffix(s, "(SB)") {
		return ""
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "(SB)"))
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimPrefix(s, "*")
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "+-"); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func writesARMHardwarePC(fn p9ir.Func) bool {
	for _, ins := range fn.Instrs {
		if ins.Op == p9ir.OpTEXT || ins.Op == p9ir.OpLABEL || len(ins.Args) == 0 {
			continue
		}
		last := ins.Args[len(ins.Args)-1]
		if last.Kind == p9ir.OpReg && (last.Reg == p9ir.PC || strings.EqualFold(string(last.Reg), "R15")) {
			return true
		}
	}
	return false
}

func usesStackPointer(arch p9ir.Arch, fn p9ir.Func) bool {
	isSP := func(r p9ir.Reg) bool {
		if r == p9ir.SP {
			return true
		}
		u := strings.ToUpper(string(r))
		switch arch {
		case p9ir.ArchARM:
			return u == "R13"
		case p9ir.ArchARM64:
			return u == "RSP"
		default:
			return u == "RSP" || u == "ESP"
		}
	}
	for _, ins := range fn.Instrs {
		if ins.Op == p9ir.OpTEXT || ins.Op == p9ir.OpLABEL {
			continue
		}
		op := strings.ToUpper(string(ins.Op))
		if strings.HasPrefix(op, "PUSH") || strings.HasPrefix(op, "POP") {
			return true
		}
		for _, a := range ins.Args {
			switch a.Kind {
			case p9ir.OpReg:
				if isSP(a.Reg) {
					return true
				}
			case p9ir.OpMem:
				if isSP(a.Mem.Base) || isSP(a.Mem.Index) || a.Mem.LocalName != "" {
					return true
				}
			case p9ir.OpRegList:
				for _, r := range a.RegList {
					if isSP(r) {
						return true
					}
				}
			}
		}
	}
	return false
}

func cloneInstr(ins p9ir.Instr) p9ir.Instr {
	cp := ins
	if len(ins.Args) > 0 {
		cp.Args = slices.Clone(ins.Args)
		for i := range cp.Args {
			if len(cp.Args[i].RegList) > 0 {
				cp.Args[i].RegList = slices.Clone(cp.Args[i].RegList)
			}
		}
	}
	return cp
}

func rewriteLocalLabelOperands(arch p9ir.Arch, ins *p9ir.Instr, localLabels map[string]bool, prefix string) {
	rewrote := false
	rewriteTargetOp := func(op *p9ir.Operand) {
		switch op.Kind {
		case p9ir.OpIdent:
			if localLabels[op.Ident] {
				op.Ident = prefix + op.Ident
				rewrote = true
			}
		case p9ir.OpReg:
			name := string(op.Reg)
			if localLabels[name] {
				*op = p9ir.Operand{Kind: p9ir.OpIdent, Ident: prefix + name}
				rewrote = true
			}
		case p9ir.OpSym:
			s := strings.TrimSpace(op.Sym)
			if !strings.HasSuffix(s, "(SB)") {
				lbl := strings.TrimSuffix(s, "<>")
				if localLabels[lbl] {
					*op = p9ir.Operand{Kind: p9ir.OpIdent, Ident: prefix + lbl}
					rewrote = true
				}
			}
		}
	}

	if isLocalBranchOp(arch, ins.Op) {
		rewriteTargetOp(&ins.Args[len(ins.Args)-1])
	} else if strings.EqualFold(string(ins.Op), "ADR") && len(ins.Args) >= 1 {
		if ins.Args[0].Kind == p9ir.OpIdent && localLabels[ins.Args[0].Ident] {
			ins.Args[0].Ident = prefix + ins.Args[0].Ident
			rewrote = true
		}
	}

	if rewrote {
		parts := make([]string, len(ins.Args))
		for i, a := range ins.Args {
			parts[i] = a.String()
		}
		ins.Raw = fmt.Sprintf("%s %s", ins.Op, strings.Join(parts, ", "))
	}
}

// isPlan9DirectiveOrNop reports whether upper-cased Plan 9 opcode op is a
// non-emitting metadata directive, label, or alignment/NOP pseudo-op.
// Shared between ensureTerminatorBeforeAppend and collectDynamicTrampolines.
func isPlan9DirectiveOrNop(op string) bool {
	switch op {
	case "", "TEXT", string(p9ir.OpLABEL), "PCALIGN", "NOP", "PCDATA", "FUNCDATA", "NO_LOCAL_POINTERS":
		return true
	default:
		return false
	}
}

func ensureTerminatorBeforeAppend(fn *p9ir.Func) {
	for i := len(fn.Instrs) - 1; i >= 0; i-- {
		op := strings.ToUpper(string(fn.Instrs[i].Op))
		if isPlan9DirectiveOrNop(op) {
			continue
		}
		switch op {
		case string(p9ir.OpRET), "JMP", "B", "UNDEF", "UD2", "HLT", "BRK", "BREAK", "UDF":
			return
		default:
			fn.Instrs = append(fn.Instrs, p9ir.Instr{Op: p9ir.OpRET, Raw: "RET"})
			return
		}
	}
}

func uncondBranchOp(arch p9ir.Arch) p9ir.Op {
	if arch == p9ir.ArchAMD64 {
		return "JMP"
	}
	return "B"
}

func tailJmpSBTarget(arch p9ir.Arch, ins p9ir.Instr) (string, bool) {
	if len(ins.Args) != 1 || ins.Args[0].Kind != p9ir.OpSym {
		return "", false
	}
	s := strings.TrimSpace(ins.Args[0].Sym)
	if !strings.HasSuffix(s, "(SB)") || strings.HasPrefix(s, "*") {
		return "", false
	}
	op := strings.ToUpper(string(ins.Op))
	switch arch {
	case p9ir.ArchAMD64, p9ir.ArchWASM:
		if op == "JMP" {
			return strings.TrimSpace(strings.TrimSuffix(s, "(SB)")), true
		}
	case p9ir.ArchARM64:
		if op == "B" || op == "JMP" {
			return strings.TrimSpace(strings.TrimSuffix(s, "(SB)")), true
		}
	case p9ir.ArchARM:
		if op == "B" || op == "JMP" || isARMCondBranchOp(op) {
			return strings.TrimSpace(strings.TrimSuffix(s, "(SB)")), true
		}
	}
	return "", false
}

func directCallSBTarget(arch p9ir.Arch, ins p9ir.Instr) (string, bool) {
	if len(ins.Args) != 1 || ins.Args[0].Kind != p9ir.OpSym {
		return "", false
	}
	s := strings.TrimSpace(ins.Args[0].Sym)
	if !strings.HasSuffix(s, "(SB)") || strings.HasPrefix(s, "*") {
		return "", false
	}
	op := strings.ToUpper(string(ins.Op))
	switch arch {
	case p9ir.ArchAMD64, p9ir.ArchWASM:
		if op == "CALL" {
			return strings.TrimSpace(strings.TrimSuffix(s, "(SB)")), true
		}
	case p9ir.ArchARM64, p9ir.ArchARM:
		if op == "CALL" || op == "BL" {
			return strings.TrimSpace(strings.TrimSuffix(s, "(SB)")), true
		}
	}
	return "", false
}

func isLocalBranchOp(arch p9ir.Arch, op p9ir.Op) bool {
	u := strings.ToUpper(string(op))
	switch arch {
	case p9ir.ArchAMD64:
		switch u {
		case "JMP",
			"JE", "JEQ", "JZ", "JNE", "JNZ",
			"JL", "JLT", "JLE", "JG", "JGT", "JGE",
			"JB", "JLO", "JBE", "JNA", "JLS", "JA", "JHI", "JAE", "JHS", "JNB",
			"JNAE", "JNBE", "JNGE", "JNL", "JNG", "JNLE",
			"JC", "JNC", "JCC", "JCS",
			"JS", "JNS", "JMI", "JPL",
			"JO", "JNO", "JOS", "JOC",
			"JP", "JPE", "JNP", "JPO", "JPS", "JPC",
			"JCXZ", "JECXZ", "JRCXZ", "LOOP", "LOOPE", "LOOPEQ", "LOOPZ", "LOOPNE", "LOOPNZ":
			return true
		}
	case p9ir.ArchARM64:
		if dot := strings.IndexByte(u, '.'); dot >= 0 {
			u = u[:dot]
		}
		switch u {
		case "B", "JMP",
			"BEQ", "BNE", "BLO", "BHI", "BLT", "BGE", "BLE", "BGT", "BHS", "BLS",
			"BMI", "BPL", "BVS", "BVC", "BCC", "BCS",
			"CBZ", "CBNZ", "CBZW", "CBNZW", "TBZ", "TBNZ":
			return true
		}
	case p9ir.ArchARM:
		return u == "B" || u == "JMP" || isARMCondBranchOp(u)
	}
	return false
}

func isARMCondBranchOp(op string) bool {
	if strings.HasPrefix(op, "B.") {
		switch op[2:] {
		case "EQ", "NE", "CS", "HS", "CC", "LO", "MI", "PL", "VS", "VC", "HI", "LS", "GE", "LT", "GT", "LE", "AL":
			return true
		}
		return false
	}
	switch op {
	case "BEQ", "BNE", "BLT", "BGE", "BGT", "BLE", "BHS", "BHI", "BLS", "BLO", "BCC", "BCS", "BMI", "BPL", "BVS", "BVC":
		return true
	}
	return false
}

func fileUsesFPName(parsed *p9ir.File, name string) bool {
	if parsed == nil {
		return false
	}
	for _, fn := range parsed.Funcs {
		for _, ins := range fn.Instrs {
			for _, a := range ins.Args {
				if (a.Kind == p9ir.OpFP || a.Kind == p9ir.OpFPAddr) && a.FPName == name {
					return true
				}
			}
		}
	}
	return false
}
