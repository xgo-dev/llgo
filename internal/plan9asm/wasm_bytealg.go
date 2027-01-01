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
						} else if fs, exists := builtinRuntimeAsmSig(resolved, wordSize); exists {
							fileSigs[resolved] = fs
							knownSigs[resolved] = true
						}
					}
				}
			}
		}
	}
	// If a Plan 9 ABI0 forwarding wrapper (e.g. modernc.org/libc's dead
	// Y__libc_sigaction calling hidden X__libc_sigaction) invokes a single
	// unresolved direct CALL target(SB) with its own frame signature, provide
	// the forwarded signature so translation succeeds and the linker can
	// dead-strip unreferenced wrappers just like stock cmd/asm + cmd/link.
	for _, fn := range parsed.Funcs {
		callerSym := resolveSym(fn.Sym)
		if !knownSigs[callerSym] || fn.FrameSize <= 0 {
			continue
		}
		var soleCall string
		callCount := 0
		for _, ins := range fn.Instrs {
			if rawTarget, isCall := directCallSBTarget(arch, ins); isCall {
				callCount++
				soleCall = resolveSym(rawTarget)
			}
		}
		if callCount != 1 || soleCall == "" || aliasedTargets[soleCall] {
			continue
		}
		if _, ok := fileSigs[soleCall]; !ok {
			targetSig := fileSigs[callerSym]
			targetSig.Name = soleCall
			fileSigs[soleCall] = targetSig
		}
	}
	return fileSigs, funcSyms
}

// builtinRuntimeAsmSig returns Go ABI0 signatures for standard runtime helpers
// that third-party or stdlib Plan 9 assembly invokes directly via
// `CALL runtime.<sym>(SB)` without a local Go declaration in the calling package.
func builtinRuntimeAsmSig(sym string, wordSize int64) (p9ir.FuncSig, bool) {
	switch sym {
	case "runtime.memmove":
		return toP9IRFuncSig(sym, FuncSig{
			Params: []Slot{
				{Name: "to", Kind: SlotPtr},
				{Name: "from", Kind: SlotPtr},
				{Name: "n", Kind: SlotUintptr},
			},
		}, wordSize), true
	case "runtime.memclrNoHeapPointers":
		return toP9IRFuncSig(sym, FuncSig{
			Params: []Slot{
				{Name: "ptr", Kind: SlotPtr},
				{Name: "n", Kind: SlotUintptr},
			},
		}, wordSize), true
	default:
		return p9ir.FuncSig{}, false
	}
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

func isWasmBytealgCompareOrEqualFile(pkgPath string, spec *target.Spec, funcSyms, globalSyms []string) bool {
	if pkgPath != "internal/bytealg" || spec == nil || !spec.IsWasm() || len(globalSyms) != 0 {
		return false
	}
	for _, sym := range funcSyms {
		switch sym {
		case "internal/bytealg.Compare", "runtime.cmpstring", "runtime.memequal":
			return true
		}
	}
	return false
}

// emitWasmBytealgCompareOrEqualIR emits clean Wasm-compatible LLVM IR for
// unmodified GOROOT internal/bytealg/{compare,equal}_wasm.s whose Plan 9 Wasm
// assembly uses untyped Select across i64/i32 stack slots.
func emitWasmBytealgCompareOrEqualIR(triple string, funcSyms []string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n", triple)
	for _, sym := range funcSyms {
		switch sym {
		case "internal/bytealg.Compare":
			sb.WriteString(`define i64 @"internal/bytealg.Compare"({ ptr, i64, i64 } %a, { ptr, i64, i64 } %b) #0 {
entry:
  %ap = extractvalue { ptr, i64, i64 } %a, 0
  %al = extractvalue { ptr, i64, i64 } %a, 1
  %bp = extractvalue { ptr, i64, i64 } %b, 0
  %bl = extractvalue { ptr, i64, i64 } %b, 1
  %aLess = icmp slt i64 %al, %bl
  %n = select i1 %aLess, i64 %al, i64 %bl
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %cmplen, label %body
body:
  %ae = getelementptr i8, ptr %ap, i64 %i
  %be = getelementptr i8, ptr %bp, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %diff
diff:
  %lt = icmp ult i8 %ac, %bc
  %dres = select i1 %lt, i64 -1, i64 1
  ret i64 %dres
cont:
  %next = add i64 %i, 1
  br label %loop
cmplen:
  %eqLen = icmp eq i64 %al, %bl
  br i1 %eqLen, label %same, label %lenDiff
same:
  ret i64 0
lenDiff:
  %lres = select i1 %aLess, i64 -1, i64 1
  ret i64 %lres
}
`)
		case "runtime.cmpstring":
			sb.WriteString(`define weak i64 @"runtime.cmpstring"({ ptr, i64 } %a, { ptr, i64 } %b) #0 {
entry:
  %ap = extractvalue { ptr, i64 } %a, 0
  %al = extractvalue { ptr, i64 } %a, 1
  %bp = extractvalue { ptr, i64 } %b, 0
  %bl = extractvalue { ptr, i64 } %b, 1
  %aLess = icmp slt i64 %al, %bl
  %n = select i1 %aLess, i64 %al, i64 %bl
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp sge i64 %i, %n
  br i1 %done, label %cmplen, label %body
body:
  %ae = getelementptr i8, ptr %ap, i64 %i
  %be = getelementptr i8, ptr %bp, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %diff
diff:
  %lt = icmp ult i8 %ac, %bc
  %dres = select i1 %lt, i64 -1, i64 1
  ret i64 %dres
cont:
  %next = add i64 %i, 1
  br label %loop
cmplen:
  %eqLen = icmp eq i64 %al, %bl
  br i1 %eqLen, label %same, label %lenDiff
same:
  ret i64 0
lenDiff:
  %lres = select i1 %aLess, i64 -1, i64 1
  ret i64 %lres
}
`)
		case "runtime.memequal":
			sb.WriteString(`define weak i1 @"runtime.memequal"(ptr %a, ptr %b, i64 %n) #0 {
entry:
  br label %loop
loop:
  %i = phi i64 [ 0, %entry ], [ %next, %cont ]
  %done = icmp uge i64 %i, %n
  br i1 %done, label %yes, label %body
body:
  %ae = getelementptr i8, ptr %a, i64 %i
  %be = getelementptr i8, ptr %b, i64 %i
  %ac = load i8, ptr %ae, align 1
  %bc = load i8, ptr %be, align 1
  %eq = icmp eq i8 %ac, %bc
  br i1 %eq, label %cont, label %no
cont:
  %next = add i64 %i, 1
  br label %loop
yes:
  ret i1 true
no:
  ret i1 false
}
`)
		}
	}
	sb.WriteString("attributes #0 = { nounwind }\n")
	return sb.String()
}
