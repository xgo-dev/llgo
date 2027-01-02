package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// emitReflectMakeFuncIR synthesizes target-accurate LLVM IR definitions for
// unmodified GOROOT reflect.makeFuncStub and reflect.methodValueCall.
//
// Each trampoline captures all incoming hardware argument registers (plus the
// exact caller stack-argument pointer without reading past the caller's frame)
// into a stack-allocated rtMakeFuncRawArgs struct, calls
// runtime.rtReflectMakeFuncCall(rawArgs, rawRets, callFn, moveFn, isMethod),
// and restores hardware return registers from rtMakeFuncRawRets.
//
// Because LLVM itself lowers the trampoline with "frame-pointer"="all" and
// without nounwind, panics inside MakeFunc/methodValue callbacks unwind cleanly
// through standard DWARF/SEH tables back to caller defer/recover frames.
func emitReflectMakeFuncIR(triple string, spec *target.Spec, funcSyms []string, liveTargets map[string]bool) string {
	goarch := ""
	goos := ""
	if spec != nil {
		goarch = spec.GOARCH
		goos = spec.GOOS
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n", triple)
	if len(funcSyms) == 0 {
		return sb.String()
	}

	switch {
	case goarch == "arm64":
		emitReflectMakeFuncARM64(&sb, funcSyms, liveTargets)
	case goarch == "amd64" && goos == "windows":
		emitReflectMakeFuncWin64(&sb, funcSyms, liveTargets)
	case goarch == "amd64":
		emitReflectMakeFuncSysVAMD64(&sb, funcSyms, liveTargets)
	case goarch == "386":
		emitReflectMakeFunc386(&sb, goos, funcSyms, liveTargets)
	case goarch == "arm":
		emitReflectMakeFuncARM32(&sb, funcSyms, liveTargets)
	case goarch == "wasm":
		emitReflectMakeFuncWasm(&sb, funcSyms, liveTargets)
	default:
		sb.WriteString("declare void @llvm.trap()\n")
		for _, sym := range funcSyms {
			fmt.Fprintf(&sb, "define void @%q() {\nentry:\n  call void @llvm.trap()\n  unreachable\n}\n", sym)
		}
	}
	return sb.String()
}

func isReflectMakeFuncFile(pkgPath string, funcSyms []string) bool {
	if pkgPath != "reflect" {
		return false
	}
	for _, sym := range funcSyms {
		if sym == "reflect.makeFuncStub" || sym == "reflect.methodValueCall" {
			return true
		}
	}
	return false
}

func reflectMakeFuncTarget(sym string) (callSym string, isMethod bool, known bool) {
	switch sym {
	case "reflect.makeFuncStub":
		return "reflect.callReflect", false, true
	case "reflect.methodValueCall":
		return "reflect.callMethod", true, true
	default:
		return "", false, false
	}
}

func reflectTargetEnabled(callSym string, liveTargets map[string]bool) bool {
	return liveTargets == nil || liveTargets[callSym]
}

func emitReflectCommonDecls(sb *strings.Builder, needsRetAddr, is32Bit bool, funcSyms []string, liveTargets map[string]bool) {
	needCallReflect, needCallMethod := false, false
	for _, sym := range funcSyms {
		callSym, _, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			continue
		}
		if callSym == "reflect.callReflect" {
			needCallReflect = true
		} else if callSym == "reflect.callMethod" {
			needCallMethod = true
		}
	}
	needAny := needCallReflect || needCallMethod
	if needAny {
		if is32Bit {
			sb.WriteString("declare void @llvm.memset.p0.i32(ptr nocapture writeonly, i8, i32, i1 immarg)\n")
		} else {
			sb.WriteString("declare void @llvm.memset.p0.i64(ptr nocapture writeonly, i8, i64, i1 immarg)\n")
		}
		if needsRetAddr {
			sb.WriteString("declare ptr @llvm.addressofreturnaddress()\n")
		}
	}
	sb.WriteString("declare void @llvm.trap()\n")
	if needAny {
		sb.WriteString("declare void @\"runtime.rtReflectMakeFuncCall\"(ptr, ptr, ptr, ptr, i1)\n")
		if needCallReflect {
			sb.WriteString("declare void @\"reflect.callReflect\"(ptr, ptr, ptr, ptr)\n")
		}
		if needCallMethod {
			sb.WriteString("declare void @\"reflect.callMethod\"(ptr, ptr, ptr, ptr)\n")
		}
		sb.WriteString("declare void @\"reflect.moveMakeFuncArgPtrs\"(ptr, ptr)\n")
	}
}

func emitReflectTrapStub(sb *strings.Builder, sym string) {
	fmt.Fprintf(sb, "define void @%q() {\nentry:\n  call void @llvm.trap()\n  unreachable\n}\n", sym)
}

func emitReflectMakeFuncARM64(sb *strings.Builder, funcSyms []string, liveTargets map[string]bool) {
	emitReflectCommonDecls(sb, false, false, funcSyms, liveTargets)
	const retTy = "{ i64, i64, i64, i64, i64, i64, i64, i64, double, double, double, double, double, double, double, double }"
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		fmt.Fprintf(sb, "define %s @%q(", retTy, sym)
		sb.WriteString("i64 %a0, i64 %a1, i64 %a2, i64 %a3, i64 %a4, i64 %a5, i64 %a6, i64 %a7, ")
		sb.WriteString("double %f0, double %f1, double %f2, double %f3, double %f4, double %f5, double %f6, double %f7, ")
		sb.WriteString("ptr byval([8 x i8]) %stk) #0 {\n")
		sb.WriteString("entry:\n")
		sb.WriteString("  %x8 = call i64 asm sideeffect \"\", \"={x8}\"()\n")
		sb.WriteString("  %rawArgs = alloca [144 x i8], align 8\n")
		sb.WriteString("  %rawRets = alloca [128 x i8], align 8\n")
		sb.WriteString("  call void @llvm.memset.p0.i64(ptr align 8 %rawRets, i8 0, i64 128, i1 false)\n")
		for i := range 8 {
			fmt.Fprintf(sb, "  %%ai%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, i*8)
			fmt.Fprintf(sb, "  store i64 %%a%d, ptr %%ai%d, align 8\n", i, i)
		}
		for i := range 8 {
			fmt.Fprintf(sb, "  %%fb%d = bitcast double %%f%d to i64\n", i, i)
			fmt.Fprintf(sb, "  %%af%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, 64+i*8)
			fmt.Fprintf(sb, "  store i64 %%fb%d, ptr %%af%d, align 8\n", i, i)
		}
		sb.WriteString("  %sretP = inttoptr i64 %x8 to ptr\n")
		sb.WriteString("  %asret = getelementptr i8, ptr %rawArgs, i64 128\n")
		sb.WriteString("  store ptr %sretP, ptr %asret, align 8\n")
		sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i64 136\n")
		sb.WriteString("  store ptr %stk, ptr %astk, align 8\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
		prev := "zeroinitializer"
		for i := range 8 {
			fmt.Fprintf(sb, "  %%ri%d = getelementptr i8, ptr %%rawRets, i64 %d\n", i, i*8)
			fmt.Fprintf(sb, "  %%rv%d = load i64, ptr %%ri%d, align 8\n", i, i)
			fmt.Fprintf(sb, "  %%agg%d = insertvalue %s %s, i64 %%rv%d, %d\n", i, retTy, prev, i, i)
			prev = fmt.Sprintf("%%agg%d", i)
		}
		for i := range 8 {
			fmt.Fprintf(sb, "  %%rfp%d = getelementptr i8, ptr %%rawRets, i64 %d\n", i, 64+i*8)
			fmt.Fprintf(sb, "  %%rfv%d = load double, ptr %%rfp%d, align 8\n", i, i)
			idx := 8 + i
			fmt.Fprintf(sb, "  %%agg%d = insertvalue %s %s, double %%rfv%d, %d\n", idx, retTy, prev, i, idx)
			prev = fmt.Sprintf("%%agg%d", idx)
		}
		fmt.Fprintf(sb, "  ret %s %s\n}\n", retTy, prev)
	}
	sb.WriteString("attributes #0 = { noinline \"frame-pointer\"=\"all\" }\n")
}

func emitReflectMakeFuncSysVAMD64(sb *strings.Builder, funcSyms []string, liveTargets map[string]bool) {
	emitReflectCommonDecls(sb, true, false, funcSyms, liveTargets)
	const retTy = "{ i64, i64, i64, double, double }"
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		fmt.Fprintf(sb, "define %s @%q(", retTy, sym)
		sb.WriteString("i64 %a0, i64 %a1, i64 %a2, i64 %a3, i64 %a4, i64 %a5, ")
		sb.WriteString("double %f0, double %f1, double %f2, double %f3, double %f4, double %f5, double %f6, double %f7) #0 {\n")
		sb.WriteString("entry:\n")
		sb.WriteString("  %ra = call ptr @llvm.addressofreturnaddress()\n")
		sb.WriteString("  %stk = getelementptr i8, ptr %ra, i64 8\n")
		sb.WriteString("  %rawArgs = alloca [144 x i8], align 8\n")
		sb.WriteString("  %rawRets = alloca [128 x i8], align 8\n")
		sb.WriteString("  call void @llvm.memset.p0.i64(ptr align 8 %rawArgs, i8 0, i64 144, i1 false)\n")
		sb.WriteString("  call void @llvm.memset.p0.i64(ptr align 8 %rawRets, i8 0, i64 128, i1 false)\n")
		for i := range 6 {
			fmt.Fprintf(sb, "  %%ai%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, i*8)
			fmt.Fprintf(sb, "  store i64 %%a%d, ptr %%ai%d, align 8\n", i, i)
		}
		for i := range 8 {
			fmt.Fprintf(sb, "  %%fb%d = bitcast double %%f%d to i64\n", i, i)
			fmt.Fprintf(sb, "  %%af%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, 64+i*8)
			fmt.Fprintf(sb, "  store i64 %%fb%d, ptr %%af%d, align 8\n", i, i)
		}
		sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i64 136\n")
		sb.WriteString("  store ptr %stk, ptr %astk, align 8\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
		emitAMD64ReturnLoad(sb, retTy)
	}
	sb.WriteString("attributes #0 = { noinline \"frame-pointer\"=\"all\" }\n")
}

func emitReflectMakeFuncWin64(sb *strings.Builder, funcSyms []string, liveTargets map[string]bool) {
	emitReflectCommonDecls(sb, true, false, funcSyms, liveTargets)
	const retTy = "{ i64, i64, i64, double, double }"
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		fmt.Fprintf(sb, "define %s @%q(i64 %%a0, i64 %%a1, i64 %%a2, i64 %%a3) #0 {\n", retTy, sym)
		sb.WriteString("entry:\n")
		for i := range 4 {
			fmt.Fprintf(sb, "  %%f%d = call double asm sideeffect \"\", \"={xmm%d}\"()\n", i, i)
		}
		sb.WriteString("  %ra = call ptr @llvm.addressofreturnaddress()\n")
		sb.WriteString("  %stk = getelementptr i8, ptr %ra, i64 40\n")
		sb.WriteString("  %rawArgs = alloca [144 x i8], align 8\n")
		sb.WriteString("  %rawRets = alloca [128 x i8], align 8\n")
		sb.WriteString("  call void @llvm.memset.p0.i64(ptr align 8 %rawArgs, i8 0, i64 144, i1 false)\n")
		sb.WriteString("  call void @llvm.memset.p0.i64(ptr align 8 %rawRets, i8 0, i64 128, i1 false)\n")
		for i := range 4 {
			fmt.Fprintf(sb, "  %%ai%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, i*8)
			fmt.Fprintf(sb, "  store i64 %%a%d, ptr %%ai%d, align 8\n", i, i)
		}
		for i := range 4 {
			fmt.Fprintf(sb, "  %%fb%d = bitcast double %%f%d to i64\n", i, i)
			fmt.Fprintf(sb, "  %%af%d = getelementptr i8, ptr %%rawArgs, i64 %d\n", i, 64+i*8)
			fmt.Fprintf(sb, "  store i64 %%fb%d, ptr %%af%d, align 8\n", i, i)
		}
		sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i64 136\n")
		sb.WriteString("  store ptr %stk, ptr %astk, align 8\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
		emitAMD64ReturnLoad(sb, retTy)
	}
	sb.WriteString("attributes #0 = { noinline \"frame-pointer\"=\"all\" }\n")
}

func emitAMD64ReturnLoad(sb *strings.Builder, retTy string) {
	prev := "zeroinitializer"
	for i := range 3 {
		fmt.Fprintf(sb, "  %%ri%d = getelementptr i8, ptr %%rawRets, i64 %d\n", i, i*8)
		fmt.Fprintf(sb, "  %%rv%d = load i64, ptr %%ri%d, align 8\n", i, i)
		fmt.Fprintf(sb, "  %%agg%d = insertvalue %s %s, i64 %%rv%d, %d\n", i, retTy, prev, i, i)
		prev = fmt.Sprintf("%%agg%d", i)
	}
	for i := range 2 {
		fmt.Fprintf(sb, "  %%rfp%d = getelementptr i8, ptr %%rawRets, i64 %d\n", i, 64+i*8)
		fmt.Fprintf(sb, "  %%rfv%d = load double, ptr %%rfp%d, align 8\n", i, i)
		idx := 3 + i
		fmt.Fprintf(sb, "  %%agg%d = insertvalue %s %s, double %%rfv%d, %d\n", idx, retTy, prev, i, idx)
		prev = fmt.Sprintf("%%agg%d", idx)
	}
	fmt.Fprintf(sb, "  ret %s %s\n}\n", retTy, prev)
}

func emitReflectMakeFunc386(sb *strings.Builder, goos string, funcSyms []string, liveTargets map[string]bool) {
	sysvPopSRet := goos != "windows"
	emitReflectCommonDecls(sb, !sysvPopSRet, true, funcSyms, liveTargets)
	const retTy = "{ i32, i32, i32 }"
	var usedBodies []string
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		if sysvPopSRet {
			bodySym := sym + ".__llgo_body"
			usedBodies = append(usedBodies, bodySym)
			fmt.Fprintf(sb, "define hidden %s @%q(ptr %%stk, ptr %%popSRetOut) #0 {\n", retTy, bodySym)
			sb.WriteString("entry:\n")
			sb.WriteString("  %rawArgs = alloca [104 x i8], align 8\n")
			sb.WriteString("  %rawRets = alloca [96 x i8], align 8\n")
			sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawArgs, i8 0, i32 104, i1 false)\n")
			sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawRets, i8 0, i32 96, i1 false)\n")
			sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i32 100\n")
			sb.WriteString("  store ptr %stk, ptr %astk, align 4\n")
			fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
			sb.WriteString("  %popp = getelementptr i8, ptr %rawRets, i32 24\n")
			sb.WriteString("  %popv = load i32, ptr %popp, align 4\n")
			sb.WriteString("  store i32 %popv, ptr %popSRetOut, align 4\n")
			emitReflect386ReturnTail(sb)
			// SysV i386 requires callee-popped hidden sret (retl $4) while
			// non-sret calls return with plain retl. Keep the entry trampoline
			// in DWARF-CFI module asm so it dispatches retl vs retl $4 based
			// on rawRets.ints[6] while preserving eax, edx, ecx, and x87 st(0..1).
			asmLines := []string{
				`.section .text.` + sym + `,"ax",@progbits`,
				".p2align 4",
				".globl " + sym,
				".type " + sym + ",@function",
				sym + ":",
				"  .cfi_startproc",
				"  pushl %ebp",
				"  .cfi_def_cfa_offset 8",
				"  .cfi_offset %ebp, -8",
				"  movl %esp, %ebp",
				"  .cfi_def_cfa_register %ebp",
				"  subl $24, %esp",
				"  movl $0, -4(%ebp)",
				"  leal -4(%ebp), %eax",
				"  movl %eax, 4(%esp)",
				"  leal 8(%ebp), %eax",
				"  movl %eax, (%esp)",
				"  call " + bodySym,
				"  cmpl $0, -4(%ebp)",
				"  movl %ebp, %esp",
				"  popl %ebp",
				"  .cfi_def_cfa %esp, 4",
				"  .cfi_restore %ebp",
				"  jne 1f",
				"  retl",
				"1:",
				"  retl $4",
				"  .cfi_endproc",
				".size " + sym + ", . - " + sym,
				".text",
			}
			for _, line := range asmLines {
				sb.WriteString(`module asm "`)
				sb.WriteString(strings.ReplaceAll(line, `"`, `\22`))
				sb.WriteString("\"\n")
			}
			continue
		}
		fmt.Fprintf(sb, "define %s @%q() #0 {\n", retTy, sym)
		sb.WriteString("entry:\n")
		sb.WriteString("  %ra = call ptr @llvm.addressofreturnaddress()\n")
		sb.WriteString("  %stk = getelementptr i8, ptr %ra, i32 4\n")
		sb.WriteString("  %rawArgs = alloca [104 x i8], align 8\n")
		sb.WriteString("  %rawRets = alloca [96 x i8], align 8\n")
		sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawArgs, i8 0, i32 104, i1 false)\n")
		sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawRets, i8 0, i32 96, i1 false)\n")
		sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i32 100\n")
		sb.WriteString("  store ptr %stk, ptr %astk, align 4\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
		emitReflect386ReturnTail(sb)
	}
	if len(usedBodies) > 0 {
		fmt.Fprintf(sb, "@llvm.used = appending global [%d x ptr] [", len(usedBodies))
		for i, bsym := range usedBodies {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(sb, "ptr @%q", bsym)
		}
		sb.WriteString("], section \"llvm.metadata\"\n")
	}
	sb.WriteString("attributes #0 = { noinline \"frame-pointer\"=\"all\" }\n")
}

func emitReflect386ReturnTail(sb *strings.Builder) {
	sb.WriteString("  %fcp = getelementptr i8, ptr %rawRets, i32 28\n")
	sb.WriteString("  %fc = load i32, ptr %fcp, align 4\n")
	sb.WriteString("  %hasF1 = icmp uge i32 %fc, 1\n")
	sb.WriteString("  br i1 %hasF1, label %load_fp, label %done\n")
	sb.WriteString("load_fp:\n")
	sb.WriteString("  %hasF2 = icmp uge i32 %fc, 2\n")
	sb.WriteString("  br i1 %hasF2, label %load_f2, label %load_f1\n")
	sb.WriteString("load_f2:\n")
	sb.WriteString("  %fp1 = getelementptr i8, ptr %rawRets, i32 40\n")
	sb.WriteString("  call void asm sideeffect \"fldl ($0)\", \"r\"(ptr %fp1)\n")
	sb.WriteString("  br label %load_f1\n")
	sb.WriteString("load_f1:\n")
	sb.WriteString("  %fp0 = getelementptr i8, ptr %rawRets, i32 32\n")
	sb.WriteString("  call void asm sideeffect \"fldl ($0)\", \"r\"(ptr %fp0)\n")
	sb.WriteString("  br label %done\n")
	sb.WriteString("done:\n")
	sb.WriteString("  %rv0 = load i32, ptr %rawRets, align 4\n")
	sb.WriteString("  %ri1 = getelementptr i8, ptr %rawRets, i32 4\n")
	sb.WriteString("  %rv1 = load i32, ptr %ri1, align 4\n")
	sb.WriteString("  %ri2 = getelementptr i8, ptr %rawRets, i32 8\n")
	sb.WriteString("  %rv2 = load i32, ptr %ri2, align 4\n")
	sb.WriteString("  %agg0 = insertvalue { i32, i32, i32 } zeroinitializer, i32 %rv0, 0\n")
	sb.WriteString("  %agg1 = insertvalue { i32, i32, i32 } %agg0, i32 %rv1, 1\n")
	sb.WriteString("  %agg2 = insertvalue { i32, i32, i32 } %agg1, i32 %rv2, 2\n")
	sb.WriteString("  ret { i32, i32, i32 } %agg2\n}\n")
}

func emitReflectMakeFuncARM32(sb *strings.Builder, funcSyms []string, liveTargets map[string]bool) {
	emitReflectCommonDecls(sb, false, true, funcSyms, liveTargets)
	const retTy = "{ i32, i32, i32, i32 }"
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		fmt.Fprintf(sb, "define %s @%q(i32 %%a0, i32 %%a1, i32 %%a2, i32 %%a3, ptr byval([4 x i8]) %%stk) #0 {\n", retTy, sym)
		sb.WriteString("entry:\n")
		sb.WriteString("  %rawArgs = alloca [104 x i8], align 8\n")
		sb.WriteString("  %rawRets = alloca [96 x i8], align 8\n")
		sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawArgs, i8 0, i32 104, i1 false)\n")
		sb.WriteString("  call void @llvm.memset.p0.i32(ptr align 8 %rawRets, i8 0, i32 96, i1 false)\n")
		for i := range 4 {
			fmt.Fprintf(sb, "  %%ai%d = getelementptr i8, ptr %%rawArgs, i32 %d\n", i, i*4)
			fmt.Fprintf(sb, "  store i32 %%a%d, ptr %%ai%d, align 4\n", i, i)
		}
		sb.WriteString("  %astk = getelementptr i8, ptr %rawArgs, i32 100\n")
		sb.WriteString("  store ptr %stk, ptr %astk, align 4\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtReflectMakeFuncCall\"(ptr %%rawArgs, ptr %%rawRets, ptr @%q, ptr @\"reflect.moveMakeFuncArgPtrs\", i1 %v)\n", callSym, isMethod)
		prev := "zeroinitializer"
		for i := range 4 {
			fmt.Fprintf(sb, "  %%ri%d = getelementptr i8, ptr %%rawRets, i32 %d\n", i, i*4)
			fmt.Fprintf(sb, "  %%rv%d = load i32, ptr %%ri%d, align 4\n", i, i)
			fmt.Fprintf(sb, "  %%agg%d = insertvalue %s %s, i32 %%rv%d, %d\n", i, retTy, prev, i, i)
			prev = fmt.Sprintf("%%agg%d", i)
		}
		fmt.Fprintf(sb, "  ret %s %s\n}\n", retTy, prev)
	}
	sb.WriteString("attributes #0 = { noinline \"frame-pointer\"=\"all\" }\n")
}

func emitReflectMakeFuncWasm(sb *strings.Builder, funcSyms []string, liveTargets map[string]bool) {
	needAny := false
	for _, sym := range funcSyms {
		callSym, _, known := reflectMakeFuncTarget(sym)
		if known && reflectTargetEnabled(callSym, liveTargets) {
			needAny = true
			break
		}
	}
	if needAny {
		sb.WriteString("declare ptr @\"runtime.getClosureCtx\"()\n")
		sb.WriteString("declare void @\"runtime.rtWasmMakeFuncCall\"(ptr, ptr, i32, ptr, i1)\n")
	}
	sb.WriteString("declare void @llvm.trap()\n")
	for _, sym := range funcSyms {
		callSym, isMethod, known := reflectMakeFuncTarget(sym)
		if !known || !reflectTargetEnabled(callSym, liveTargets) {
			emitReflectTrapStub(sb, sym)
			continue
		}
		fmt.Fprintf(sb, "define void @%q() #0 {\n", sym)
		sb.WriteString("entry:\n")
		sb.WriteString("  %ctx = call ptr @\"runtime.getClosureCtx\"()\n")
		sb.WriteString("  %rawRet = alloca i64, align 8\n")
		sb.WriteString("  store i64 0, ptr %rawRet, align 8\n")
		fmt.Fprintf(sb, "  call void @\"runtime.rtWasmMakeFuncCall\"(ptr %%ctx, ptr null, i32 0, ptr %%rawRet, i1 %v)\n", isMethod)
		sb.WriteString("  ret void\n}\n")
	}
	sb.WriteString("attributes #0 = { noinline }\n")
}
