package plan9asm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

func collectFileSigs(
	arch p9ir.Arch,
	pkgPath string,
	parsed *p9ir.File,
	wordSize int64,
	cfgSigs map[string]FuncSig,
	baseSigs map[string]p9ir.FuncSig,
	aliasedTargets map[string]bool,
	resolveSym func(string) string,
) (map[string]p9ir.FuncSig, []string) {
	fileSigs := make(map[string]p9ir.FuncSig, len(parsed.Funcs))
	knownSigs := make(map[string]bool, len(parsed.Funcs))
	funcSyms := make([]string, 0, len(parsed.Funcs))
	for _, fn := range parsed.Funcs {
		resolved := resolveSym(fn.Sym)
		funcSyms = append(funcSyms, resolved)
		if fs, ok := baseSigs[resolved]; ok {
			fileSigs[resolved] = fs
			knownSigs[resolved] = true
			continue
		}
		if short, ok := shortSymbolName(pkgPath, resolved); ok {
			if fs, exists := cfgSigs[short]; exists {
				fileSigs[resolved] = toP9IRFuncSig(resolved, fs, wordSize)
				knownSigs[resolved] = true
				continue
			}
		}
		fileSigs[resolved] = p9ir.FuncSig{
			Name: resolved,
			Ret:  p9ir.Void,
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range parsed.Funcs {
			callerSym := resolveSym(fn.Sym)
			callerSig := fileSigs[callerSym]
			callerKnown := knownSigs[callerSym]
			for _, ins := range fn.Instrs {
				if rawTarget, isTail := tailJmpSBTarget(arch, ins); isTail {
					resolved := resolveSym(rawTarget)
					if !aliasedTargets[resolved] && !knownSigs[resolved] {
						if fs, exists := baseSigs[resolved]; exists {
							fileSigs[resolved] = fs
							knownSigs[resolved] = true
							changed = true
						} else if callerKnown {
							targetSig := callerSig
							targetSig.Name = resolved
							fileSigs[resolved] = targetSig
							knownSigs[resolved] = true
							changed = true
						}
					}
				}
			}
		}
	}
	for _, fn := range parsed.Funcs {
		for _, ins := range fn.Instrs {
			for _, op := range ins.Args {
				if op.Kind == p9ir.OpSym && op.Sym != "" {
					sym := strings.TrimSuffix(op.Sym, "(SB)")
					resolved := resolveSym(sym)
					if aliasedTargets[resolved] {
						continue
					}
					if _, ok := fileSigs[resolved]; !ok {
						if fs, exists := baseSigs[resolved]; exists {
							fileSigs[resolved] = fs
							knownSigs[resolved] = true
						}
					}
				}
			}
		}
	}
	return fileSigs, funcSyms
}

func isWasmBytealgIndexByteFile(pkgPath string, spec *target.Spec, funcSyms, globalSyms []string) bool {
	if pkgPath != "internal/bytealg" || spec == nil || spec.GOARCH != "wasm" || len(globalSyms) != 0 {
		return false
	}
	hasEntry := false
	for _, sym := range funcSyms {
		switch sym {
		case "internal/bytealg.IndexByte", "internal/bytealg.IndexByteString":
			hasEntry = true
		case "memchr", "internal/bytealg.memchr":
			// Private helper in stdlib internal/bytealg/indexbyte_wasm.s.
		default:
			return false
		}
	}
	return hasEntry
}

// emitWasmBytealgIndexByteIR lowers internal/bytealg/indexbyte_wasm.s directly
// to Go-ABI wrappers calling runtime.indexByte (matching lower_calls.go's
// direct call lowering), avoiding p9ir translation errors on Go's hand-written
// emscripten memchr<> helper in indexbyte_wasm.s.
func emitWasmBytealgIndexByteIR(triple string, spec *target.Spec, funcSyms []string) string {
	wordTy := "i64"
	if effectiveWordSize(spec) == 4 {
		wordTy = "i32"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n\n", triple)
	fmt.Fprintf(&sb, "declare %s @\"runtime.indexByte\"(ptr, %s, i8) nounwind\n", wordTy, wordTy)
	if slices.Contains(funcSyms, "internal/bytealg.IndexByte") {
		fmt.Fprintf(&sb, "\ndefine %s @\"internal/bytealg.IndexByte\"({ ptr, %s, %s } %%b, i8 %%c) nounwind {\n", wordTy, wordTy, wordTy)
		fmt.Fprintf(&sb, "entry:\n")
		fmt.Fprintf(&sb, "  %%p = extractvalue { ptr, %s, %s } %%b, 0\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  %%n = extractvalue { ptr, %s, %s } %%b, 1\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  %%r = tail call %s @\"runtime.indexByte\"(ptr %%p, %s %%n, i8 %%c) nounwind\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  ret %s %%r\n", wordTy)
		sb.WriteString("}\n")
	}
	if slices.Contains(funcSyms, "internal/bytealg.IndexByteString") {
		fmt.Fprintf(&sb, "\ndefine %s @\"internal/bytealg.IndexByteString\"({ ptr, %s } %%s, i8 %%c) nounwind {\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "entry:\n")
		fmt.Fprintf(&sb, "  %%p = extractvalue { ptr, %s } %%s, 0\n", wordTy)
		fmt.Fprintf(&sb, "  %%n = extractvalue { ptr, %s } %%s, 1\n", wordTy)
		fmt.Fprintf(&sb, "  %%r = tail call %s @\"runtime.indexByte\"(ptr %%p, %s %%n, i8 %%c) nounwind\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  ret %s %%r\n", wordTy)
		sb.WriteString("}\n")
	}
	return sb.String()
}
