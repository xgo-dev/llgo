package plan9asm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/p9ir"
)

type x86FPBitcastShim struct {
	origSym string
	tempSym string
	origSig p9ir.FuncSig
	tempSig p9ir.FuncSig
	flipped map[int]bool
}

// prepareX86FPBitcastShims works around a missing 32-bit float <-> i32 bitcast
// case in p9ir@v0.1.3's x86 storeFPResult (internal/x86/ctx.go), which handles
// i64 <-> double bitcasts on FP result writes but rejects i32 -> float (such as
// modernc.org/libc's `MOVL AX, _2+16(FP)` for float32 return slots) and
// float -> i32 (`MOVSS X0, ret+16(FP)` for int32/uint32 return slots).
//
// For any x86 (amd64/386) function with such a 32-bit FP result write mismatch,
// the function body is translated under an internal helper symbol whose
// mismatched result slot(s) use the written 32-bit LLVM type, while the public
// symbol retains its exact Go ABI signature in fileSigs so intra-file calls
// continue to target the public wrapper emitted by applyX86FPBitcastShims.
func prepareX86FPBitcastShims(
	arch p9ir.Arch,
	parsed *p9ir.File,
	resolveSym func(string) string,
	fileSigs map[string]p9ir.FuncSig,
) []x86FPBitcastShim {
	if arch != p9ir.ArchAMD64 || parsed == nil {
		return nil
	}
	var shims []x86FPBitcastShim
	for fi := range parsed.Funcs {
		fn := &parsed.Funcs[fi]
		sym := resolveSym(fn.Sym)
		origSig, ok := fileSigs[sym]
		if !ok || len(origSig.Frame.Results) == 0 {
			continue
		}

		resByOff := make(map[int64]int)
		for ri, slot := range origSig.Frame.Results {
			if slot.Field >= 0 || len(slot.Fields) > 0 {
				continue
			}
			if slot.Type == p9ir.LLVMType("float") || slot.Type == p9ir.I32 {
				resByOff[slot.Offset] = ri
			}
		}
		if len(resByOff) == 0 {
			continue
		}

		sawInt32 := make(map[int]bool)
		sawFloat32 := make(map[int]bool)
		for _, ins := range fn.Instrs {
			if len(ins.Args) == 0 {
				continue
			}
			dst := ins.Args[len(ins.Args)-1]
			if dst.Kind != p9ir.OpFP {
				continue
			}
			ri, matched := resByOff[dst.FPOffset]
			if !matched {
				continue
			}
			op := baseX86Op(string(ins.Op))
			switch {
			case isX86Float32FPWriteOp(op):
				sawFloat32[ri] = true
			case isX86Int32FPWriteOp(op):
				sawInt32[ri] = true
			}
		}

		flips := make(map[int]p9ir.LLVMType)
		for ri, slot := range origSig.Frame.Results {
			switch slot.Type {
			case p9ir.LLVMType("float"):
				if sawInt32[ri] && !sawFloat32[ri] {
					flips[ri] = p9ir.I32
				}
			case p9ir.I32:
				if sawFloat32[ri] && !sawInt32[ri] {
					flips[ri] = p9ir.LLVMType("float")
				}
			}
		}
		if len(flips) == 0 {
			continue
		}

		tempSym := sym + ".__llgo_fpcast"
		tempSig := cloneP9IRSigWithResultFlips(origSig, tempSym, flips)
		fn.Sym = tempSym
		fileSigs[tempSym] = tempSig

		flipped := make(map[int]bool, len(flips))
		for ri := range flips {
			flipped[ri] = true
		}
		shims = append(shims, x86FPBitcastShim{
			origSym: sym,
			tempSym: tempSym,
			origSig: origSig,
			tempSig: tempSig,
			flipped: flipped,
		})
	}
	return shims
}

func baseX86Op(raw string) string {
	op := strings.ToUpper(strings.TrimSpace(raw))
	if dot := strings.IndexByte(op, '.'); dot >= 0 {
		op = op[:dot]
	}
	return op
}

func isX86Float32FPWriteOp(op string) bool {
	return op == "MOVSS" || op == "VMOVSS"
}

func isX86Int32FPWriteOp(op string) bool {
	switch op {
	case "MOVL", "MOVQL", "MOVLQZX", "ADDL", "SUBL", "ANDL", "ORL", "XORL",
		"ADCL", "SBBL", "XADDL", "XCHGL", "INCL", "DECL", "NEGL", "NOTL":
		return true
	}
	return false
}

func cloneP9IRSigWithResultFlips(orig p9ir.FuncSig, newName string, flips map[int]p9ir.LLVMType) p9ir.FuncSig {
	cp := orig
	cp.Name = newName
	cp.Args = slices.Clone(orig.Args)
	cp.Frame.Params = slices.Clone(orig.Frame.Params)
	cp.Frame.Results = slices.Clone(orig.Frame.Results)
	resTypes := make([]string, len(cp.Frame.Results))
	for i := range cp.Frame.Results {
		if repl, ok := flips[i]; ok {
			cp.Frame.Results[i].Type = repl
		}
		resTypes[i] = string(cp.Frame.Results[i].Type)
	}
	switch len(resTypes) {
	case 0:
		cp.Ret = p9ir.Void
	case 1:
		cp.Ret = p9ir.LLVMType(resTypes[0])
	default:
		cp.Ret = p9ir.LLVMType("{ " + strings.Join(resTypes, ", ") + " }")
	}
	return cp
}

// applyX86FPBitcastShims internalizes each temporary __llgo_fpcast body, strips
// any redundant declare for the public symbol emitted by p9ir, and appends a
// bitcasting wrapper under the original public Go symbol name.
func applyX86FPBitcastShims(irText string, shims []x86FPBitcastShim) string {
	if len(shims) == 0 {
		return irText
	}
	tempBySym := make(map[string]bool, len(shims))
	origBySym := make(map[string]bool, len(shims))
	for _, sh := range shims {
		tempBySym[sh.tempSym] = true
		origBySym[sh.origSym] = true
	}

	lines := strings.Split(irText, "\n")
	out := make([]string, 0, len(lines)+len(shims)*12)
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "declare ") {
			if sym, _, ok := parseLLVMFuncSymAfterAt(s); ok && origBySym[sym] {
				continue
			}
		}
		if strings.HasPrefix(line, "define ") && !strings.HasPrefix(line, "define internal ") {
			if sym, _, ok := parseLLVMFuncSymAfterAt(line); ok && tempBySym[sym] {
				line = "define internal " + line[len("define "):]
				if !strings.Contains(line, " noinline") && strings.HasSuffix(strings.TrimSpace(line), "{") {
					idx := strings.LastIndex(line, "{")
					line = strings.TrimRight(line[:idx], " \t") + " alwaysinline {"
				}
			}
		}
		out = append(out, line)
	}

	var sb strings.Builder
	sb.WriteString(strings.Join(out, "\n"))
	if !strings.HasSuffix(sb.String(), "\n") {
		sb.WriteByte('\n')
	}
	for _, sh := range shims {
		writeX86FPBitcastWrapper(&sb, sh)
	}
	return sb.String()
}

func writeX86FPBitcastWrapper(sb *strings.Builder, sh x86FPBitcastShim) {
	params := make([]string, len(sh.origSig.Args))
	args := make([]string, len(sh.origSig.Args))
	for i, ty := range sh.origSig.Args {
		params[i] = fmt.Sprintf("%s %%arg%d", ty, i)
		args[i] = fmt.Sprintf("%s %%arg%d", ty, i)
	}
	sb.WriteByte('\n')
	fmt.Fprintf(sb, "define %s @\"%s\"(%s) {\n", sh.origSig.Ret, sh.origSym, strings.Join(params, ", "))
	sb.WriteString("entry:\n")
	fmt.Fprintf(sb, "  %%raw = call %s @\"%s\"(%s)\n", sh.tempSig.Ret, sh.tempSym, strings.Join(args, ", "))

	if len(sh.origSig.Frame.Results) == 1 {
		fmt.Fprintf(sb, "  %%ret = bitcast %s %%raw to %s\n", sh.tempSig.Ret, sh.origSig.Ret)
		fmt.Fprintf(sb, "  ret %s %%ret\n", sh.origSig.Ret)
		sb.WriteString("}\n")
		return
	}

	acc := "undef"
	for i, origSlot := range sh.origSig.Frame.Results {
		tempTy := sh.tempSig.Frame.Results[i].Type
		origTy := origSlot.Type
		elem := fmt.Sprintf("%%e%d", i)
		fmt.Fprintf(sb, "  %s = extractvalue %s %%raw, %d\n", elem, sh.tempSig.Ret, i)
		val := elem
		if sh.flipped[i] {
			val = fmt.Sprintf("%%c%d", i)
			fmt.Fprintf(sb, "  %s = bitcast %s %s to %s\n", val, tempTy, elem, origTy)
		}
		nextAcc := fmt.Sprintf("%%a%d", i)
		fmt.Fprintf(sb, "  %s = insertvalue %s %s, %s %s, %d\n", nextAcc, sh.origSig.Ret, acc, origTy, val, i)
		acc = nextAcc
	}
	fmt.Fprintf(sb, "  ret %s %s\n", sh.origSig.Ret, acc)
	sb.WriteString("}\n")
}
