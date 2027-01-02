package irgate_test

import (
	"regexp"
	"strings"
	"testing"
)

func TestCoreMechanismAsmParserSelfTest(t *testing.T) {
	t.Parallel()
	elfArm64 := asmTargetInfo{name: "linux/arm64", goos: "linux", goarch: "arm64", format: asmFormatELF, arch: asmArchARM64, wordSize: 8, addrSize: 8}
	elfAmd64 := asmTargetInfo{name: "linux/amd64", goos: "linux", goarch: "amd64", format: asmFormatELF, arch: asmArchAMD64, wordSize: 8, addrSize: 8}
	machArm64 := asmTargetInfo{name: "darwin/arm64", goos: "darwin", goarch: "arm64", format: asmFormatMachO, arch: asmArchARM64, wordSize: 8, addrSize: 8}
	coffAmd64 := asmTargetInfo{name: "windows/amd64", goos: "windows", goarch: "amd64", format: asmFormatCOFF, arch: asmArchAMD64, wordSize: 8, addrSize: 8}

	// 1. Fail-closed on missing or renamed symbol.
	emptyMod := parseTargetAsm(".text\n.globl foo\nfoo:\n\tret\n", elfArm64)
	if errs := checkAsmFuncContract(emptyMod, nil, asmFuncContract{Sym: "runtime.rtProfSigHandler"}); len(errs) == 0 || !strings.Contains(errs[0], "missing symbol") {
		t.Fatalf("expected fail-closed missing symbol error, got %v", errs)
	}

	// 2. ELF arm64: bl memset, transitive OUTLINED_FUNCTION_* calls/insts, #60 immediate, local .LBB0_1 ignore, InstOrder, MaxInsts.
	arm64Sample := `
	.section .text.rtProfSigHandler,"ax",@progbits
	.globl "runtime.rtProfSigHandler"
	.type "runtime.rtProfSigHandler",@function
"runtime.rtProfSigHandler": // @"runtime.rtProfSigHandler"
	.cfi_startproc
	ldr w8, [x20, #60] // load ehPending
	cbz w8, .LBB0_1
	bl memset
	bl OUTLINED_FUNCTION_7
	b .LBB0_1
.LBB0_1:
	bl "runtime.rtSaveSTWFrame"
	stlr w9, [x19]
	ret
.Lfunc_end0:
	.size "runtime.rtProfSigHandler", .Lfunc_end0-"runtime.rtProfSigHandler"
	.cfi_endproc
OUTLINED_FUNCTION_7:
	mrs x9, TPIDR_EL0
	b memcpy
`
	mArm := parseTargetAsm(arm64Sample, elfArm64)
	if errs := checkAsmFuncContract(mArm, nil, asmFuncContract{
		Sym:         "runtime.rtProfSigHandler",
		MustNotCall: []string{"memset", "memcpy"},
	}); len(errs) != 2 {
		t.Fatalf("expected direct bl memset + transitive OUTLINED_FUNCTION_7->memcpy violations, got %v", errs)
	}
	if errs := checkAsmFuncContract(mArm, nil, asmFuncContract{
		Sym:           "runtime.rtProfSigHandler",
		MustCall:      []string{"runtime.rtSaveSTWFrame"},
		MustNotCall:   []string{".LBB0_1"},
		MustMatchInst: []*regexp.Regexp{regexp.MustCompile(`ldr\s+w\d+,\s*\[x20,\s*#60\]`), regexp.MustCompile(`\bmrs\s+x\d+,\s*TPIDR_EL0\b`)},
		InstOrder: []*regexp.Regexp{
			regexp.MustCompile(`\bbl\s+"?runtime\.rtSaveSTWFrame"?`),
			regexp.MustCompile(`\bstlr\b`),
		},
		MaxInsts: 9,
	}); len(errs) != 0 {
		t.Fatalf("expected ELF arm64 positive contract (including outlined mrs) to pass, got %v", errs)
	}
	if errs := checkAsmFuncContract(mArm, nil, asmFuncContract{
		Sym: "runtime.rtProfSigHandler",
		InstOrder: []*regexp.Regexp{
			regexp.MustCompile(`\bstlr\b`),
			regexp.MustCompile(`\bbl\s+"?runtime\.rtSaveSTWFrame"?`),
		},
	}); len(errs) == 0 || !strings.Contains(errs[0], "InstOrder[1]") {
		t.Fatalf("expected reversed ARM64 InstOrder to fail, got %v", errs)
	}
	if errs := checkAsmFuncContract(mArm, nil, asmFuncContract{
		Sym:              "runtime.rtProfSigHandler",
		MustNotMatchInst: []*regexp.Regexp{regexp.MustCompile(`\bmrs\s+x\d+,\s*TPIDR_EL0\b`)},
	}); len(errs) == 0 || !strings.Contains(errs[0], "OUTLINED_FUNCTION_7") {
		t.Fatalf("expected forbidden MustNotMatchInst inside OUTLINED_FUNCTION_7 to fail, got %v", errs)
	}
	if errs := checkAsmFuncContract(mArm, nil, asmFuncContract{
		Sym:      "runtime.rtProfSigHandler",
		MaxInsts: 4,
	}); len(errs) == 0 || !strings.Contains(errs[0], "exceeds MaxInsts") {
		t.Fatalf("expected MaxInsts violation, got %v", errs)
	}

	// 3. ELF amd64: callq __tsan_write8@PLT, quoted @PLT, GOT call, InstOrder, negative stack offset exclusion.
	amd64Sample := `
	.text
	.globl "runtime.rtSigHandler"
"runtime.rtSigHandler": # @"runtime.rtSigHandler"
	.cfi_startproc
	movl -60(%rbp), %ecx
	movl 60(%r13), %eax # ehPending
	callq __tsan_write8@PLT
	callq "internal/runtime/syscall/linux.Syscall6"@PLT
	callq *memmove@GOTPCREL(%rip)
	callq "runtime.rtSaveSTWFrame"
	xchgl %eax, (%rbx)
	jmp .LBB1_2
.LBB1_2:
	retq
.Lfunc_end1:
	.cfi_endproc
`
	mAmd := parseTargetAsm(amd64Sample, elfAmd64)
	if errs := checkAsmFuncContract(mAmd, nil, asmFuncContract{
		Sym:               "runtime.rtSigHandler",
		MustCall:          []string{"internal/runtime/syscall/linux.Syscall6"},
		MustNotCall:       []string{"memmove"},
		MustNotCallPrefix: []string{"__tsan_"},
		InstOrder:         []*regexp.Regexp{reSTWFrameCall(elfAmd64), reReleaseStoreIdle(elfAmd64)},
	}); len(errs) != 2 {
		t.Fatalf("expected 2 violations (__tsan_write8 + GOT memmove), got %v", errs)
	}
	if errs := checkAsmFuncContract(mAmd, nil, asmFuncContract{
		Sym:       "runtime.rtSigHandler",
		InstOrder: []*regexp.Regexp{reReleaseStoreIdle(elfAmd64), reSTWFrameCall(elfAmd64)},
	}); len(errs) == 0 || !strings.Contains(errs[0], "InstOrder[1]") {
		t.Fatalf("expected reversed AMD64 InstOrder to fail, got %v", errs)
	}
	// Verify reAnyNonFPRegOffset matches 60(%r13) but NOT -60(%rbp), and
	// reNonSwiftselfNonFPRegOffset excludes swiftself (x20 / %r13) when curOff == MCacheOffset (48).
	re60 := reAnyNonFPRegOffset(elfAmd64, 60)
	if re60.MatchString("movl -60(%rbp), %ecx") || !re60.MatchString("movl 60(%r13), %eax") {
		t.Fatalf("reAnyNonFPRegOffset(amd64, 60) failed negative/rbp exclusion")
	}
	reCurArm := reNonSwiftselfNonFPRegOffset(elfArm64, 48)
	if reCurArm.MatchString("ldr x9, [x20, #48]") || !reCurArm.MatchString("ldr x8, [x9, #48]") {
		t.Fatalf("reNonSwiftselfNonFPRegOffset(arm64, 48) must exclude swiftself x20 and match mcache GPR")
	}
	reCurAmd := reNonSwiftselfNonFPRegOffset(elfAmd64, 48)
	if reCurAmd.MatchString("movq 48(%r13), %rcx") || reCurAmd.MatchString("movq -48(%rbp), %rcx") || !reCurAmd.MatchString("movq 48(%rcx), %rax") {
		t.Fatalf("reNonSwiftselfNonFPRegOffset(amd64, 48) must exclude swiftself %%r13 and %%rbp")
	}

	// 4. Mach-O darwin/arm64: bl ___tlv_bootstrap, tail-call b _memset, local LBB0_1 ignore, non-text section closing.
	darwinSample := `
	.section __TEXT,__text,regular,pure_instructions
	.globl "_runtime.tlsBad"
"_runtime.tlsBad": ; @"runtime.tlsBad"
	.cfi_startproc
	bl ___tlv_bootstrap
	b LBB0_1
LBB0_1:
	b _memset
Lfunc_end0:
	.cfi_endproc
	.section __DATA,__const
"_runtime.notAFunc":
	.quad 0
`
	mDar := parseTargetAsm(darwinSample, machArm64)
	if errs := checkAsmFuncContract(mDar, nil, asmFuncContract{
		Sym:         "runtime.tlsBad",
		MustNotCall: []string{"___tlv_bootstrap", "memset"},
	}); len(errs) != 2 {
		t.Fatalf("expected Darwin arm64 bl ___tlv_bootstrap + tail-call b _memset to report 2 violations, got %v", errs)
	}
	if _, exists := mDar.funcs["runtime.notAFunc"]; exists {
		t.Fatalf("non-text section label runtime.notAFunc must not be parsed as a function")
	}

	// 5. Windows COFF amd64 with CRLF + bare-L private labels (Lfunc_begin0/Ltmp0/LCPI0_0/Lfunc_end0) + call memset + IAT __imp_free.
	coffSample := strings.ReplaceAll(`
	.text
	.globl "runtime.winHandler"
"runtime.winHandler":
Lfunc_begin0:
.seh_proc "runtime.winHandler"
	subq $40, %rsp
	.seh_stackalloc 40
	.seh_endprologue
	jmp Ltmp0
Ltmp0:
	call memset
LCPI0_0:
	callq *__imp_free(%rip)
	addq $40, %rsp
	retq
Lfunc_end0:
	.seh_endproc
	.globl LeaveCriticalSection
LeaveCriticalSection:
	retq
`, "\n", "\r\n")
	mWin := parseTargetAsm(coffSample, coffAmd64)
	if errs := checkAsmFuncContract(mWin, nil, asmFuncContract{
		Sym:         "runtime.winHandler",
		MustNotCall: []string{"memset", "free", "Ltmp0"},
	}); len(errs) != 2 {
		t.Fatalf("expected Windows COFF post-Ltmp0 call memset + post-LCPI0_0 __imp_free to report 2 violations, got %v", errs)
	}
	if _, exists := mWin.funcs["LeaveCriticalSection"]; !exists {
		t.Fatalf("expected Win32 symbol LeaveCriticalSection after Lfunc_end0 to remain parsed as a function")
	}
	if _, leaked := mWin.funcs["Ltmp0"]; leaked {
		t.Fatalf("COFF private label Ltmp0 must not start a separate function")
	}

	// 6. IR global, decl, and function attribute contracts fail closed and enforce attributes.
	sampleIR := strings.ReplaceAll(`
@"runtime.gTLS" = external thread_local(initialexec) global [64 x i8], align 8
declare cold void @"runtime.panicNil"() #0
define void @"main.Hot"(ptr swiftself %tls) #1 {
  ret void
}
attributes #0 = { cold noreturn }
attributes #1 = { nounwind noinline sanitize_thread }
`, "\n", "\r\n")
	irFull := parseIRFull(sampleIR)
	if errs := checkIRGlobalContract(irFull, "linux/amd64", irGlobalContract{
		Sym: "runtime.gTLS", TLSModel: "initialexec", MinAlign: 8, MustContain: []string{"thread_local(initialexec)"},
	}); len(errs) != 0 {
		t.Fatalf("expected valid IR global contract to pass, got %v", errs)
	}
	if errs := checkIRGlobalContract(irFull, "linux/amd64", irGlobalContract{Sym: "runtime.gTLS", TLSModel: "localexec"}); len(errs) == 0 {
		t.Fatalf("expected mismatched TLSModel to fail")
	}
	if errs := checkIRDeclContract(irFull, "linux/amd64", irDeclContract{
		Sym: "runtime.panicNil", RequireDeclOnly: true, IRAttrs: []string{"cold", "noreturn"},
	}); len(errs) != 0 {
		t.Fatalf("expected valid IR decl contract to pass, got %v", errs)
	}
	if errs := checkIRDeclContract(irFull, "linux/amd64", irDeclContract{Sym: "runtime.missingSym", IRAttrs: []string{"cold"}}); len(errs) == 0 {
		t.Fatalf("expected missing IR decl to fail closed")
	}
	hotAsm := parseTargetAsm(".text\n\"main.Hot\":\n\tretq\n", elfAmd64)
	if errs := checkAsmFuncContract(hotAsm, irFull, asmFuncContract{
		Sym:        "main.Hot",
		IRAttrs:    []string{"nounwind", "noinline", "swiftself"},
		IRNotAttrs: []string{"sanitize_thread"},
	}); len(errs) != 1 || !strings.Contains(errs[0], `forbidden attribute "sanitize_thread"`) {
		t.Fatalf("expected IRNotAttrs sanitize_thread violation, got %v", errs)
	}
}
