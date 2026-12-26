package plan9asm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

// stripLinuxRawVforkSyscall extracts syscall.rawVforkSyscall from parsed Linux
// syscall assembly files so LLGo emits a stack-safe copy-on-write clone
// wrapper instead of translating Go's vfork Plan 9 asm into a normal C-ABI
// LLVM function.
//
// In unmodified GOROOT syscall/exec_linux.go, forkAndExecInChild1 invokes
// rawVforkSyscall with CLONE_VFORK|CLONE_VM and child_stack=0. Go's gc
// compiler relies on rawVforkSyscall popping its return PC into R12 and on
// forkAndExecInChild1's parent path touching no stack frame slots after the
// syscall. Under LLVM C-ABI codegen, both rawVforkSyscall (callee-saved
// spills + stack return PC) and forkAndExecInChild1 (-O2 stack spills without
// returns_twice) live on the shared stack, so the vfork child corrupts the
// suspended parent's frame before execve. Stripping CLONE_VFORK|CLONE_VM when
// child_stack==0 isolates parent and child via Linux copy-on-write clone while
// preserving CLONE_PIDFD, namespaces, signals, and exact Go errno semantics.
func stripLinuxRawVforkSyscall(pkgPath string, spec *target.Spec, parsed *p9ir.File, resolveSym func(string) string) bool {
	if pkgPath != "syscall" || spec == nil || spec.GOOS != "linux" || parsed == nil {
		return false
	}
	switch spec.GOARCH {
	case "amd64", "arm64", "386", "arm":
	default:
		return false
	}
	kept := parsed.Funcs[:0]
	found := false
	for _, fn := range parsed.Funcs {
		if resolveSym(fn.Sym) == "syscall.rawVforkSyscall" {
			found = true
			continue
		}
		kept = append(kept, fn)
	}
	if !found {
		return false
	}
	parsed.Funcs = kept
	return true
}

func appendLinuxRawVforkSyscallIR(irText, triple, goarch string) string {
	var sb strings.Builder
	if strings.TrimSpace(irText) == "" {
		fmt.Fprintf(&sb, "target triple = %q\n", triple)
	} else {
		sb.WriteString(irText)
		if !strings.HasSuffix(irText, "\n") {
			sb.WriteByte('\n')
		}
	}

	var (
		wordTy     string
		sysClone   int
		asmStmt    string
		memcpyDecl string
		memcpyName string
	)
	const (
		sysClone3      = 435
		stripVforkMask = -16641 // ^uint64(CLONE_VFORK|CLONE_VM) = ^uint64(0x4100)
	)
	switch goarch {
	case "amd64":
		wordTy = "i64"
		sysClone = 56
		memcpyName = "@llvm.memcpy.p0.p0.i64"
		memcpyDecl = "declare void @llvm.memcpy.p0.p0.i64(ptr nocapture writeonly, ptr nocapture readonly, i64, i1 immarg)\n"
		asmStmt = `  %ret = call i64 asm sideeffect "syscall", "={rax},{rax},{rdi},{rsi},{rdx},{r10},{r8},{r9},~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}"(i64 %trap, i64 %effA1, i64 %a2, i64 %a3, i64 0, i64 0, i64 0)`
	case "arm64":
		wordTy = "i64"
		sysClone = 220
		memcpyName = "@llvm.memcpy.p0.p0.i64"
		memcpyDecl = "declare void @llvm.memcpy.p0.p0.i64(ptr nocapture writeonly, ptr nocapture readonly, i64, i1 immarg)\n"
		asmStmt = `  %ret = call i64 asm sideeffect "svc #0", "={x0},{x8},{x0},{x1},{x2},{x3},{x4},{x5},~{memory}"(i64 %trap, i64 %effA1, i64 %a2, i64 %a3, i64 0, i64 0, i64 0)`
	case "386":
		wordTy = "i32"
		sysClone = 120
		memcpyName = "@llvm.memcpy.p0.p0.i32"
		memcpyDecl = "declare void @llvm.memcpy.p0.p0.i32(ptr nocapture writeonly, ptr nocapture readonly, i32, i1 immarg)\n"
		asmStmt = `  %ret = call i32 asm sideeffect "int $$0x80", "={eax},{eax},{ebx},{ecx},{edx},~{memory},~{dirflag},~{fpsr},~{flags}"(i32 %trap, i32 %effA1, i32 %a2, i32 %a3)`
	case "arm":
		wordTy = "i32"
		sysClone = 120
		memcpyName = "@llvm.memcpy.p0.p0.i32"
		memcpyDecl = "declare void @llvm.memcpy.p0.p0.i32(ptr nocapture writeonly, ptr nocapture readonly, i32, i1 immarg)\n"
		asmStmt = `  %ret = call i32 asm sideeffect "svc #0", "={r0},{r7},{r0},{r1},{r2},~{memory}"(i32 %trap, i32 %effA1, i32 %a2, i32 %a3)`
	default:
		return irText
	}

	if !strings.Contains(irText, memcpyName+"(") {
		sb.WriteString(memcpyDecl)
	}
	if !strings.Contains(irText, `"syscall.runtime_AfterForkInChild"`) {
		sb.WriteString("declare void @\"syscall.runtime_AfterForkInChild\"()\n")
	}
	fmt.Fprintf(&sb, "define { %s, %s } @\"syscall.rawVforkSyscall\"(%s %%trap, %s %%a1, %s %%a2, %s %%a3) nounwind {\n",
		wordTy, wordTy, wordTy, wordTy, wordTy, wordTy)
	sb.WriteString("entry:\n")
	sb.WriteString("  %buf = alloca [128 x i8], align 8\n")
	fmt.Fprintf(&sb, "  %%isClone = icmp eq %s %%trap, %d\n", wordTy, sysClone)
	fmt.Fprintf(&sb, "  %%noStk = icmp eq %s %%a2, 0\n", wordTy)
	sb.WriteString("  %stripClone = and i1 %isClone, %noStk\n")
	fmt.Fprintf(&sb, "  %%a1Clone = and %s %%a1, %d\n", wordTy, stripVforkMask)
	fmt.Fprintf(&sb, "  %%a1AfterClone = select i1 %%stripClone, %s %%a1Clone, %s %%a1\n", wordTy, wordTy)
	fmt.Fprintf(&sb, "  %%isClone3 = icmp eq %s %%trap, %d\n", wordTy, sysClone3)
	fmt.Fprintf(&sb, "  %%hasPtr = icmp ne %s %%a1, 0\n", wordTy)
	fmt.Fprintf(&sb, "  %%szGe = icmp uge %s %%a2, 8\n", wordTy)
	fmt.Fprintf(&sb, "  %%szLe = icmp ule %s %%a2, 128\n", wordTy)
	sb.WriteString("  %c3ok0 = and i1 %isClone3, %hasPtr\n")
	sb.WriteString("  %c3ok1 = and i1 %szGe, %szLe\n")
	sb.WriteString("  %isClone3Copy = and i1 %c3ok0, %c3ok1\n")
	sb.WriteString("  br i1 %isClone3Copy, label %clone3_copy, label %do_syscall\n")
	sb.WriteString("clone3_copy:\n")
	sb.WriteString("  %stkPtr = getelementptr i8, ptr %buf, i64 40\n")
	sb.WriteString("  store i64 0, ptr %stkPtr, align 8\n")
	fmt.Fprintf(&sb, "  %%src = inttoptr %s %%a1 to ptr\n", wordTy)
	fmt.Fprintf(&sb, "  call void %s(ptr align 8 %%buf, ptr align 1 %%src, %s %%a2, i1 false)\n", memcpyName, wordTy)
	sb.WriteString("  %stkVal = load i64, ptr %stkPtr, align 8\n")
	sb.WriteString("  %c3NoStk = icmp eq i64 %stkVal, 0\n")
	sb.WriteString("  %flagsVal = load i64, ptr %buf, align 8\n")
	fmt.Fprintf(&sb, "  %%flagsStripped = and i64 %%flagsVal, %d\n", stripVforkMask)
	sb.WriteString("  %flagsNew = select i1 %c3NoStk, i64 %flagsStripped, i64 %flagsVal\n")
	sb.WriteString("  store i64 %flagsNew, ptr %buf, align 8\n")
	fmt.Fprintf(&sb, "  %%bufInt = ptrtoint ptr %%buf to %s\n", wordTy)
	sb.WriteString("  br label %do_syscall\n")
	sb.WriteString("do_syscall:\n")
	fmt.Fprintf(&sb, "  %%effA1 = phi %s [ %%a1AfterClone, %%entry ], [ %%bufInt, %%clone3_copy ]\n", wordTy)
	sb.WriteString("  %isForkClone = phi i1 [ %stripClone, %entry ], [ %c3NoStk, %clone3_copy ]\n")
	sb.WriteString(asmStmt)
	sb.WriteByte('\n')
	fmt.Fprintf(&sb, "  %%isChild = icmp eq %s %%ret, 0\n", wordTy)
	sb.WriteString("  %doChildReset = and i1 %isChild, %isForkClone\n")
	sb.WriteString("  br i1 %doChildReset, label %child_reset, label %done\n")
	sb.WriteString("child_reset:\n")
	sb.WriteString("  call void @\"syscall.runtime_AfterForkInChild\"()\n")
	sb.WriteString("  br label %done\n")
	sb.WriteString("done:\n")
	fmt.Fprintf(&sb, "  %%isErr = icmp uge %s %%ret, -4095\n", wordTy)
	fmt.Fprintf(&sb, "  %%r1 = select i1 %%isErr, %s -1, %s %%ret\n", wordTy, wordTy)
	fmt.Fprintf(&sb, "  %%neg = sub %s 0, %%ret\n", wordTy)
	fmt.Fprintf(&sb, "  %%err = select i1 %%isErr, %s %%neg, %s 0\n", wordTy, wordTy)
	fmt.Fprintf(&sb, "  %%res0 = insertvalue { %s, %s } poison, %s %%r1, 0\n", wordTy, wordTy, wordTy)
	fmt.Fprintf(&sb, "  %%res1 = insertvalue { %s, %s } %%res0, %s %%err, 1\n", wordTy, wordTy, wordTy)
	fmt.Fprintf(&sb, "  ret { %s, %s } %%res1\n", wordTy, wordTy)
	sb.WriteString("}\n")
	return sb.String()
}
