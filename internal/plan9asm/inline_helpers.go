package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/p9ir"
)

// inlineIntraFileHelpers inlines assembly-internal (non-Go-declared) intra-file
// TEXT helpers into their callers before p9ir.Translate:
//
//  1. Tail-JMP/B helpers (e.g., bigmod's addMulVVWx, bytealg's cmpbody<>,
//     countbody<>, memeqbody<>, indexbody<>, atomic_arm's armCas64<>,
//     sys_linux_arm's kernelcas<>) that share caller FP slots or registers.
//  2. Non-recursive CALL/BL leaf register-passing helpers (e.g., nistec's
//     p256MulInternal<>/p256SqrInternal<>/p256SubInternal<>/p256IsZero,
//     aes_amd64's _expand_key_*<>, chacha20poly1305's polyHashADInternal<>)
//     that pass inputs and outputs in registers without touching FP or SP.
//
// Each inlined site replaces the single JMP/B/CALL instruction with a single
// branch to an appended, uniquely label-prefixed copy of the helper body (plus
// a zero-PC return label for CALL), keeping every N(PC) offset in both caller
// and callee exact. Any internal helper that was inlined and is no longer
// reachable from a root function is pruned from parsed.Funcs.
func inlineIntraFileHelpers(
	parsed *p9ir.File,
	pkgPath string,
	resolveSym func(string) string,
	baseSigs map[string]p9ir.FuncSig,
	cfgSigs map[string]FuncSig,
) {
	if parsed == nil || len(parsed.Funcs) < 2 || parsed.Arch == p9ir.ArchWASM {
		return
	}

	nextID := 0
	inlinedHelpers := make(map[string]bool)

	// Pass 1: tail-JMP/B helpers (run to fixpoint so chained tail-jumps such as
	// aes_amd64's _expand_key_256a<> -> JMP _expand_key_128<> flatten before
	// CALL inlining).
	inlineIntraFileTailJmpHelpers(parsed, pkgPath, resolveSym, baseSigs, cfgSigs, &nextID, inlinedHelpers)

	// Pass 2: non-recursive CALL/BL register-passing helpers.
	inlineIntraFileCallHelpers(parsed, pkgPath, resolveSym, baseSigs, cfgSigs, &nextID, inlinedHelpers)

	if len(inlinedHelpers) == 0 {
		return
	}
	pruneInlinedHelpers(parsed, pkgPath, resolveSym, baseSigs, cfgSigs, inlinedHelpers)
}

func inlineIntraFileTailJmpHelpers(
	parsed *p9ir.File,
	pkgPath string,
	resolveSym func(string) string,
	baseSigs map[string]p9ir.FuncSig,
	cfgSigs map[string]FuncSig,
	nextID *int,
	inlinedHelpers map[string]bool,
) {
	candidates := collectInternalHelperCandidates(parsed, pkgPath, resolveSym, baseSigs, cfgSigs)
	if len(candidates) == 0 {
		return
	}

	maxPasses := len(parsed.Funcs) + 1
	for range maxPasses {
		idxBySym := indexFuncsBySym(parsed.Funcs, resolveSym)
		changed := false
		for ci := range parsed.Funcs {
			callerSym := resolveSym(parsed.Funcs[ci].Sym)
			if rewriteTailJmpCalls(parsed.Arch, &parsed.Funcs[ci], callerSym, parsed.Funcs, idxBySym, candidates, resolveSym, nextID, inlinedHelpers) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

func inlineIntraFileCallHelpers(
	parsed *p9ir.File,
	pkgPath string,
	resolveSym func(string) string,
	baseSigs map[string]p9ir.FuncSig,
	cfgSigs map[string]FuncSig,
	nextID *int,
	inlinedHelpers map[string]bool,
) {
	candidates := collectInternalHelperCandidates(parsed, pkgPath, resolveSym, baseSigs, cfgSigs)
	if len(candidates) == 0 {
		return
	}

	// Restrict CALL inlining to stack-free, FP-free helpers whose only exits
	// are plain 0-arg RET instructions (no external tail-jumps).
	callEligible := make(map[string]bool, len(candidates))
	for i := range parsed.Funcs {
		sym := resolveSym(parsed.Funcs[i].Sym)
		if candidates[sym] && isCallInlineSafeHelper(parsed.Arch, parsed.Funcs[i]) {
			callEligible[sym] = true
		}
	}
	if len(callEligible) == 0 {
		return
	}

	maxPasses := len(parsed.Funcs) + 1
	for range maxPasses {
		idxBySym := indexFuncsBySym(parsed.Funcs, resolveSym)
		changed := false
		for ci := range parsed.Funcs {
			callerSym := resolveSym(parsed.Funcs[ci].Sym)
			if rewriteDirectCalls(parsed.Arch, &parsed.Funcs[ci], callerSym, parsed.Funcs, idxBySym, callEligible, resolveSym, nextID, inlinedHelpers) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

func collectInternalHelperCandidates(
	parsed *p9ir.File,
	pkgPath string,
	resolveSym func(string) string,
	baseSigs map[string]p9ir.FuncSig,
	cfgSigs map[string]FuncSig,
) map[string]bool {
	counts := make(map[string]int, len(parsed.Funcs))
	for i := range parsed.Funcs {
		counts[resolveSym(parsed.Funcs[i].Sym)]++
	}
	addrTaken := collectAddressTakenSyms(parsed, resolveSym)

	candidates := make(map[string]bool)
	for i := range parsed.Funcs {
		fn := parsed.Funcs[i]
		sym := resolveSym(fn.Sym)
		if counts[sym] != 1 || isDeclaredInGo(pkgPath, sym, baseSigs, cfgSigs) ||
			isCrossPackageSym(pkgPath, sym) || addrTaken[sym] {
			continue
		}
		if parsed.Arch == p9ir.ArchARM && writesARMHardwarePC(fn) {
			continue
		}
		candidates[sym] = true
	}
	return candidates
}

func isDeclaredInGo(pkgPath, sym string, baseSigs map[string]p9ir.FuncSig, cfgSigs map[string]FuncSig) bool {
	if _, ok := baseSigs[sym]; ok {
		return true
	}
	if short, ok := shortSymbolName(pkgPath, sym); ok {
		if _, exists := cfgSigs[short]; exists {
			return true
		}
	}
	return false
}

func isCrossPackageSym(pkgPath, sym string) bool {
	return pkgPath != "" && strings.Contains(sym, ".") && !strings.HasPrefix(sym, pkgPath+".")
}

func indexFuncsBySym(funcs []p9ir.Func, resolveSym func(string) string) map[string]int {
	m := make(map[string]int, len(funcs))
	for i := range funcs {
		sym := resolveSym(funcs[i].Sym)
		if _, exists := m[sym]; !exists {
			m[sym] = i
		}
	}
	return m
}

func collectAddressTakenSyms(parsed *p9ir.File, resolveSym func(string) string) map[string]bool {
	taken := make(map[string]bool)
	addRaw := func(raw string) {
		if base := stripSBRef(raw); base != "" {
			taken[resolveSym(base)] = true
		}
	}
	for _, d := range parsed.Data {
		if d.Addr != "" {
			addRaw(d.Addr)
		}
	}
	for _, fn := range parsed.Funcs {
		for _, ins := range fn.Instrs {
			_, isTail := tailJmpSBTarget(parsed.Arch, ins)
			_, isCall := directCallSBTarget(parsed.Arch, ins)
			for ai, op := range ins.Args {
				if (isTail || isCall) && ai == len(ins.Args)-1 {
					continue
				}
				switch op.Kind {
				case p9ir.OpSym:
					if strings.HasSuffix(strings.TrimSpace(op.Sym), "(SB)") {
						addRaw(op.Sym)
					}
				case p9ir.OpMem:
					if op.Mem.Sym != "" {
						addRaw(op.Mem.Sym)
					}
				}
			}
		}
	}
	return taken
}

func isCallInlineSafeHelper(arch p9ir.Arch, fn p9ir.Func) bool {
	if usesStackPointer(arch, fn) {
		return false
	}
	hasRet := false
	for _, ins := range fn.Instrs {
		if ins.Op == p9ir.OpTEXT || ins.Op == p9ir.OpLABEL {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(string(ins.Op)), "RET.") {
			return false
		}
		if ins.Op == p9ir.OpRET {
			if len(ins.Args) != 0 {
				return false
			}
			hasRet = true
			continue
		}
		if _, isTail := tailJmpSBTarget(arch, ins); isTail {
			return false
		}
		for _, a := range ins.Args {
			if a.Kind == p9ir.OpFP || a.Kind == p9ir.OpFPAddr {
				return false
			}
		}
	}
	return hasRet
}

func rewriteTailJmpCalls(
	arch p9ir.Arch,
	caller *p9ir.Func,
	callerSym string,
	allFuncs []p9ir.Func,
	idxBySym map[string]int,
	candidates map[string]bool,
	resolveSym func(string) string,
	nextID *int,
	inlinedHelpers map[string]bool,
) bool {
	type inlinedCopy struct {
		entryLbl string
		body     []p9ir.Instr
	}
	copiedByTarget := make(map[string]string)
	var appended []inlinedCopy
	changed := false

	for ii := range caller.Instrs {
		ins := caller.Instrs[ii]
		rawTarget, ok := tailJmpSBTarget(arch, ins)
		if !ok {
			continue
		}
		targetSym := resolveSym(rawTarget)
		if !candidates[targetSym] || targetSym == callerSym {
			continue
		}
		hi, exists := idxBySym[targetSym]
		if !exists {
			continue
		}
		helper := allFuncs[hi]
		if helper.FrameSize > 0 && caller.FrameSize > 0 && usesStackPointer(arch, helper) {
			continue
		}
		if hasInlineEdgeCycle(arch, targetSym, callerSym, allFuncs, idxBySym, candidates, resolveSym, tailJmpSBTarget) {
			continue
		}

		entryLbl, reused := copiedByTarget[targetSym]
		if !reused {
			id := *nextID
			*nextID++
			entryLbl = fmt.Sprintf("__llgo_p9inl_%d_entry", id)
			localPrefix := fmt.Sprintf("__llgo_p9inl_%d_L_", id)
			body := cloneAndPrefixHelperBody(arch, helper, localPrefix, "")
			copiedByTarget[targetSym] = entryLbl
			appended = append(appended, inlinedCopy{entryLbl: entryLbl, body: body})
		}

		branchOp := ins.Op
		if (arch == p9ir.ArchARM64 || arch == p9ir.ArchARM) && strings.EqualFold(string(branchOp), "JMP") {
			branchOp = "B"
		}
		caller.Instrs[ii] = p9ir.Instr{
			Op:   branchOp,
			Args: []p9ir.Operand{{Kind: p9ir.OpIdent, Ident: entryLbl}},
			Raw:  fmt.Sprintf("%s %s", branchOp, entryLbl),
		}
		inlinedHelpers[targetSym] = true
		changed = true
	}

	if !changed {
		return false
	}
	ensureTerminatorBeforeAppend(caller)
	for _, cp := range appended {
		caller.Instrs = append(caller.Instrs, p9ir.Instr{
			Op:   p9ir.OpLABEL,
			Args: []p9ir.Operand{{Kind: p9ir.OpLabel, Sym: cp.entryLbl}},
			Raw:  cp.entryLbl + ":",
		})
		caller.Instrs = append(caller.Instrs, cp.body...)
	}
	return true
}

func rewriteDirectCalls(
	arch p9ir.Arch,
	caller *p9ir.Func,
	callerSym string,
	allFuncs []p9ir.Func,
	idxBySym map[string]int,
	callEligible map[string]bool,
	resolveSym func(string) string,
	nextID *int,
	inlinedHelpers map[string]bool,
) bool {
	type callSite struct {
		entryLbl string
		body     []p9ir.Instr
	}
	var appended []callSite
	newInstrs := make([]p9ir.Instr, 0, len(caller.Instrs)+4)
	changed := false
	jmpOp := uncondBranchOp(arch)

	for _, ins := range caller.Instrs {
		rawTarget, ok := directCallSBTarget(arch, ins)
		if !ok {
			newInstrs = append(newInstrs, ins)
			continue
		}
		targetSym := resolveSym(rawTarget)
		if !callEligible[targetSym] || targetSym == callerSym {
			newInstrs = append(newInstrs, ins)
			continue
		}
		hi, exists := idxBySym[targetSym]
		if !exists {
			newInstrs = append(newInstrs, ins)
			continue
		}
		if hasInlineEdgeCycle(arch, targetSym, callerSym, allFuncs, idxBySym, callEligible, resolveSym, directCallSBTarget) {
			newInstrs = append(newInstrs, ins)
			continue
		}

		id := *nextID
		*nextID++
		entryLbl := fmt.Sprintf("__llgo_p9inl_%d_entry", id)
		retLbl := fmt.Sprintf("__llgo_p9inl_%d_ret", id)
		localPrefix := fmt.Sprintf("__llgo_p9inl_%d_L_", id)
		body := cloneAndPrefixHelperBody(arch, allFuncs[hi], localPrefix, retLbl)
		appended = append(appended, callSite{entryLbl: entryLbl, body: body})

		// Emit 1-instruction branch (exact PC count of CALL) followed by a
		// zero-PC return label.
		newInstrs = append(newInstrs,
			p9ir.Instr{
				Op:   jmpOp,
				Args: []p9ir.Operand{{Kind: p9ir.OpIdent, Ident: entryLbl}},
				Raw:  fmt.Sprintf("%s %s", jmpOp, entryLbl),
			},
			p9ir.Instr{
				Op:   p9ir.OpLABEL,
				Args: []p9ir.Operand{{Kind: p9ir.OpLabel, Sym: retLbl}},
				Raw:  retLbl + ":",
			},
		)
		inlinedHelpers[targetSym] = true
		changed = true
	}

	if !changed {
		return false
	}
	caller.Instrs = newInstrs
	ensureTerminatorBeforeAppend(caller)
	for _, cs := range appended {
		caller.Instrs = append(caller.Instrs, p9ir.Instr{
			Op:   p9ir.OpLABEL,
			Args: []p9ir.Operand{{Kind: p9ir.OpLabel, Sym: cs.entryLbl}},
			Raw:  cs.entryLbl + ":",
		})
		caller.Instrs = append(caller.Instrs, cs.body...)
	}
	return true
}

func hasInlineEdgeCycle(
	arch p9ir.Arch,
	startSym, forbiddenSym string,
	allFuncs []p9ir.Func,
	idxBySym map[string]int,
	allowed map[string]bool,
	resolveSym func(string) string,
	edgeTarget func(p9ir.Arch, p9ir.Instr) (string, bool),
) bool {
	visited := make(map[string]bool)
	stack := []string{startSym}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == forbiddenSym {
			return true
		}
		if visited[cur] {
			continue
		}
		visited[cur] = true
		hi, ok := idxBySym[cur]
		if !ok {
			continue
		}
		for _, ins := range allFuncs[hi].Instrs {
			if raw, ok := edgeTarget(arch, ins); ok {
				next := resolveSym(raw)
				if next == forbiddenSym || next == cur {
					return true
				}
				if allowed[next] && !visited[next] {
					stack = append(stack, next)
				}
			}
		}
	}
	return false
}

func cloneAndPrefixHelperBody(arch p9ir.Arch, helper p9ir.Func, prefix, callRetLbl string) []p9ir.Instr {
	localLabels := make(map[string]bool)
	for _, ins := range helper.Instrs {
		if ins.Op == p9ir.OpLABEL && len(ins.Args) == 1 && ins.Args[0].Kind == p9ir.OpLabel {
			localLabels[ins.Args[0].Sym] = true
		}
	}

	jmpOp := uncondBranchOp(arch)
	out := make([]p9ir.Instr, 0, len(helper.Instrs))
	for _, ins := range helper.Instrs {
		if ins.Op == p9ir.OpTEXT {
			continue
		}
		if ins.Op == p9ir.OpLABEL && len(ins.Args) == 1 && ins.Args[0].Kind == p9ir.OpLabel {
			newLbl := prefix + ins.Args[0].Sym
			out = append(out, p9ir.Instr{
				Op:   p9ir.OpLABEL,
				Args: []p9ir.Operand{{Kind: p9ir.OpLabel, Sym: newLbl}},
				Raw:  newLbl + ":",
			})
			continue
		}
		if callRetLbl != "" && ins.Op == p9ir.OpRET && len(ins.Args) == 0 {
			out = append(out, p9ir.Instr{
				Op:   jmpOp,
				Args: []p9ir.Operand{{Kind: p9ir.OpIdent, Ident: callRetLbl}},
				Raw:  fmt.Sprintf("%s %s", jmpOp, callRetLbl),
			})
			continue
		}
		cp := cloneInstr(ins)
		if len(localLabels) > 0 && len(cp.Args) > 0 {
			rewriteLocalLabelOperands(arch, &cp, localLabels, prefix)
		}
		out = append(out, cp)
	}
	return out
}

func pruneInlinedHelpers(
	parsed *p9ir.File,
	pkgPath string,
	resolveSym func(string) string,
	baseSigs map[string]p9ir.FuncSig,
	cfgSigs map[string]FuncSig,
	inlinedHelpers map[string]bool,
) {
	addrTaken := collectAddressTakenSyms(parsed, resolveSym)
	idxBySym := indexFuncsBySym(parsed.Funcs, resolveSym)
	reachable := make(map[string]bool, len(parsed.Funcs))
	var queue []string

	markRoot := func(sym string) {
		if !reachable[sym] {
			reachable[sym] = true
			queue = append(queue, sym)
		}
	}

	for i := range parsed.Funcs {
		sym := resolveSym(parsed.Funcs[i].Sym)
		if !inlinedHelpers[sym] || isDeclaredInGo(pkgPath, sym, baseSigs, cfgSigs) ||
			isCrossPackageSym(pkgPath, sym) || addrTaken[sym] {
			markRoot(sym)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		fi, ok := idxBySym[cur]
		if !ok {
			continue
		}
		for _, ins := range parsed.Funcs[fi].Instrs {
			for _, op := range ins.Args {
				if op.Kind == p9ir.OpSym {
					if base := stripSBRef(op.Sym); base != "" {
						tgt := resolveSym(base)
						if _, exists := idxBySym[tgt]; exists && !reachable[tgt] {
							reachable[tgt] = true
							queue = append(queue, tgt)
						}
					}
				}
			}
		}
	}

	kept := make([]p9ir.Func, 0, len(parsed.Funcs))
	for i := range parsed.Funcs {
		sym := resolveSym(parsed.Funcs[i].Sym)
		if reachable[sym] {
			kept = append(kept, parsed.Funcs[i])
		}
	}
	parsed.Funcs = kept
}
