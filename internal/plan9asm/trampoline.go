package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/p9ir"
)

// asmTrampoline is one arch-independent TEXT definition: either an empty-body
// (RET-only) no-op function or a tail-jump trampoline (`JMP target(SB)`).
type asmTrampoline struct {
	rawSym string
	sym    string // resolved canonical symbol
	target string // resolved canonical tail-jump target ("" for a RET-only body)
}

// parseArchAgnosticAsm parses preprocessed Plan 9 assembly that contains no
// instruction whose lowering depends on the target architecture: empty-body
// RET functions and tail-jump trampolines only.
//
// Go's stdlib ships such files for every architecture without dedicated
// assembly: sync/atomic/asm.s forwards the atomic primitives to
// internal/runtime/atomic, internal/chacha8rand/chacha8_stub.s jumps to
// block_generic, crypto/internal/boring/sig/sig_other.s defines no-op markers,
// and internal/abi/stub.s, internal/cpu/cpu.s and internal/runtime/sys/empty.s
// are comment-only markers. p9ir has no backend for riscv32 or xtensa, so
// these files are lowered directly here instead of through an arch parser.
//
// A marker file with no TEXT directive returns (nil, nil). Any instruction
// other than a single tail JMP or RET reports an error so a real
// architecture-specific file is never silently miscompiled.
func parseArchAgnosticAsm(ppSrc string, resolveSym func(string) string) ([]asmTrampoline, error) {
	var out []asmTrampoline
	cur := -1
	for _, raw := range strings.Split(ppSrc, "\n") {
		line := raw
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "TEXT "); ok {
			rawSym, err := parseAsmSymRef(rest)
			if err != nil {
				return nil, fmt.Errorf("plan9asm: unsupported TEXT line %q: %v", line, err)
			}
			out = append(out, asmTrampoline{rawSym: rawSym, sym: resolveSym(rawSym)})
			cur = len(out) - 1
			continue
		}
		if cur < 0 {
			return nil, fmt.Errorf("plan9asm: statement %q before any TEXT directive", line)
		}
		switch {
		case line == "RET":
			// Empty-body no-op.
		case strings.HasPrefix(line, "JMP "):
			if out[cur].target != "" {
				return nil, fmt.Errorf("plan9asm: %s has more than one JMP instruction", out[cur].sym)
			}
			target, err := parseAsmSymRef(strings.TrimSpace(strings.TrimPrefix(line, "JMP ")))
			if err != nil {
				return nil, fmt.Errorf("plan9asm: unsupported JMP line %q: %v", line, err)
			}
			out[cur].target = resolveSym(target)
		default:
			return nil, fmt.Errorf("plan9asm: instruction %q in %s requires an architecture backend", line, out[cur].sym)
		}
	}
	return out, nil
}

// parseAsmSymRef extracts the symbol from `sym(SB)` (optionally followed by
// ", flags, $frame" on a TEXT line).
func parseAsmSymRef(s string) (string, error) {
	s = strings.TrimSpace(s)
	i := strings.Index(s, "(SB)")
	if i < 0 {
		return "", fmt.Errorf("missing (SB) symbol reference")
	}
	sym := strings.TrimSpace(s[:i])
	if sym == "" {
		return "", fmt.Errorf("empty symbol")
	}
	return sym, nil
}

// emitTrampolineFile lowers arch-agnostic functions to LLVM IR text. The
// function signature comes from cfg.Sigs (Go ABI types derived from the
// package's body-less declarations); unknown symbols lower as void().
func emitTrampolineFile(triple string, funcs []asmTrampoline, sigs map[string]p9ir.FuncSig, wordSize int64) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n", triple)
	for _, fn := range funcs {
		sig, ok := sigs[fn.sym]
		if !ok {
			sig = toP9IRFuncSig(fn.sym, FuncSig{}, wordSize)
		}
		emitTrampoline(&sb, fn, sig)
	}
	return sb.String()
}

func emitTrampoline(sb *strings.Builder, fn asmTrampoline, sig p9ir.FuncSig) {
	ret := sig.Ret
	if ret == "" {
		ret = p9ir.Void
	}
	params := make([]string, len(sig.Args))
	args := make([]string, len(sig.Args))
	for i, lt := range sig.Args {
		params[i] = fmt.Sprintf("%s %%arg%d", lt, i)
		args[i] = fmt.Sprintf("%s %%arg%d", lt, i)
	}
	fmt.Fprintf(sb, "\ndefine %s @\"%s\"(%s) {\nentry:\n", ret, fn.sym, strings.Join(params, ", "))
	switch {
	case fn.target != "":
		if ret == p9ir.Void {
			fmt.Fprintf(sb, "  call void @\"%s\"(%s)\n  ret void\n", fn.target, strings.Join(args, ", "))
		} else {
			fmt.Fprintf(sb, "  %%r = call %s @\"%s\"(%s)\n  ret %s %%r\n", ret, fn.target, strings.Join(args, ", "), ret)
		}
	case ret == p9ir.Void:
		sb.WriteString("  ret void\n")
	default:
		fmt.Fprintf(sb, "  ret %s zeroinitializer\n", ret)
	}
	sb.WriteString("}\n")
}
