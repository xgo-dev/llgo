package plan9asm

import "strings"

// preserveARM64SHA256StateCopies preserves explicit Plan 9 vector backup copies
// (e.g. `VMOV V2.B16, V8.B16` after `SHA256H`/`SHA256H2`) that feed the saved
// digest operand (arg 1) of `@llvm.aarch64.crypto.sha256h2`.
//
// Without this barrier, LLVM's mem2reg folds away the `load %v2; store %v8`
// register copy so the same SSA value feeds both `sha256h` (which clobbers its
// tied operand 0) and `sha256h2` (which needs the pre-`sha256h` value). LLVM's
// TwoAddressInstructionPass then inserts a `mov.16b` directly BEFORE `sha256h`
// on the critical dependency chain (+1 cycle per round group, ~15 cycles/block).
// Materializing the Plan 9 `VMOV` via a pure `readnone` register copy lets
// `sha256h` update its accumulator in place while copying off the critical path.
func preserveARM64SHA256StateCopies(irText string) string {
	if !strings.Contains(irText, "@llvm.aarch64.crypto.sha256h2(") {
		return irText
	}
	lines := strings.Split(irText, "\n")
	var out []string
	changed := false

	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "define ") {
			out = append(out, lines[i])
			i++
			continue
		}
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "}" {
			end++
		}
		if end >= len(lines) {
			out = append(out, lines[i:]...)
			break
		}
		fnLines := lines[i : end+1]
		rewritten, fnChanged := rewriteARM64SHA256FuncCopies(fnLines)
		if fnChanged {
			changed = true
			out = append(out, rewritten...)
		} else {
			out = append(out, fnLines...)
		}
		i = end + 1
	}
	if !changed {
		return irText
	}
	return strings.Join(out, "\n")
}

func rewriteARM64SHA256FuncCopies(lines []string) ([]string, bool) {
	h2Arg1Ptrs := findSHA256H2SavedStatePtrs(lines)
	if len(h2Arg1Ptrs) == 0 {
		return lines, false
	}

	out := make([]string, 0, len(lines)+16)
	changed := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if i+1 < len(lines) {
			if indent, reg, srcPtr, ok := parseVec16Load(line); ok {
				if dstPtr, ok2 := parseVec16Store(lines[i+1], reg); ok2 && dstPtr != srcPtr && h2Arg1Ptrs[dstPtr] {
					copyReg := reg + ".p9copy"
					out = append(out,
						line,
						indent+copyReg+` = call <16 x i8> asm "mov $0.16b, $1.16b", "=w,w"(<16 x i8> `+reg+`) nounwind willreturn memory(none)`,
						indent+"store <16 x i8> "+copyReg+", ptr "+dstPtr,
					)
					changed = true
					i++
					continue
				}
			}
		}
		out = append(out, line)
	}
	return out, changed
}

func findSHA256H2SavedStatePtrs(lines []string) map[string]bool {
	var ptrs map[string]bool
	for idx, line := range lines {
		arg1, ok := parseSHA256H2Arg1(line)
		if !ok {
			continue
		}
		cur := arg1
		lo := max(0, idx-10)
		for k := idx - 1; k >= lo; k-- {
			if src, ok := parseVec16To4Bitcast(lines[k], cur); ok {
				cur = src
				break
			}
		}
		for k := idx - 1; k >= lo; k-- {
			if _, reg, ptr, ok := parseVec16Load(lines[k]); ok && reg == cur {
				if ptrs == nil {
					ptrs = make(map[string]bool, 2)
				}
				ptrs[ptr] = true
				break
			}
		}
	}
	return ptrs
}

func parseSHA256H2Arg1(line string) (string, bool) {
	const needle = "@llvm.aarch64.crypto.sha256h2("
	pos := strings.Index(line, needle)
	if pos < 0 {
		return "", false
	}
	rest := line[pos+len(needle):]
	// Format: `<4 x i32> %a0, <4 x i32> %a1, <4 x i32> %a2)`
	_, after0, ok := strings.Cut(rest, ",")
	if !ok {
		return "", false
	}
	arg1Part, _, ok := strings.Cut(after0, ",")
	if !ok {
		return "", false
	}
	arg1 := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(arg1Part), "<4 x i32>"))
	if !strings.HasPrefix(arg1, "%") || strings.ContainsAny(arg1, " \t,()") {
		return "", false
	}
	return arg1, true
}

func parseVec16To4Bitcast(line, dstReg string) (string, bool) {
	s := strings.TrimSpace(line)
	prefix := dstReg + " = bitcast <16 x i8> "
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return "", false
	}
	src, ok := strings.CutSuffix(rest, " to <4 x i32>")
	if !ok {
		return "", false
	}
	src = strings.TrimSpace(src)
	if !strings.HasPrefix(src, "%") || strings.ContainsAny(src, " \t,()") {
		return "", false
	}
	return src, true
}

func parseVec16Load(line string) (indent, reg, ptr string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	indent = line[:len(line)-len(trimmed)]
	left, right, found := strings.Cut(trimmed, " = load <16 x i8>, ptr ")
	if !found {
		return "", "", "", false
	}
	if !strings.HasPrefix(left, "%") || strings.ContainsAny(left, " \t,()") {
		return "", "", "", false
	}
	right = strings.TrimSpace(right)
	if !strings.HasPrefix(right, "%") || strings.ContainsAny(right, " \t,()") {
		return "", "", "", false
	}
	return indent, left, right, true
}

func parseVec16Store(line, reg string) (dstPtr string, ok bool) {
	s := strings.TrimSpace(line)
	prefix := "store <16 x i8> " + reg + ", ptr "
	rest, found := strings.CutPrefix(s, prefix)
	if !found {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "%") || strings.ContainsAny(rest, " \t,()") {
		return "", false
	}
	return rest, true
}
