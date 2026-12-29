package llvm

import "strings"

// emitArm64FaultTrampoline emits the standalone DWARF-CFI arm64 signal-fault
// trampoline alongside runtime.rtPanicFault on Darwin and Linux arm64.
//
// Hardware signal handlers redirect faulting execution to this trampoline with:
//   - x0 = faultAddr
//   - x1 = faultPC
//   - x2 = runtime.rtPanicFault code address
//   - x19..x30, d8..d15, sp = exact register state at the faulting instruction.
//
// Stack layout (304 bytes = 176-byte save area + untouched 128-byte Darwin
// arm64 red zone at [orig_sp - 128, orig_sp) = [sp + 176, sp + 304)):
//   - Leaving [orig_sp - 128, orig_sp) completely untouched guarantees that a
//     Darwin arm64 leaf spilling callee-saved registers into its red zone is
//     unwound cleanly with exact register restoration.
//   - Using x16 as the DWARF return column (.cfi_return_column 16) while saving
//     x30 in its own register slot (.cfi_offset 30, -216) lets Apple libunwind
//     and Linux libgcc_s restore SP, callee-saved registers, and the faulting
//     leaf's live LR (x30) natively when stepping into faultPC+4.
//   - runtime.rtArm64FaultTrampolineRetOff returns the exact assembler-computed
//     byte offset from rtArm64FaultTrampoline to the return site right after
//     `blr x2` via a 2-instruction pure-immediate leaf function (avoiding
//     Mach-O .subsections_via_symbols atom splitting, avoiding .bss collisions,
//     and avoiding any magic byte window in runtime PC filtering).
func (e *emitter) emitArm64FaultTrampoline() {
	pf := e.definedFuncs["runtime.rtPanicFault"]
	if pf == nil || pf.NumBlocks() == 0 {
		return
	}
	isArm64 := strings.HasPrefix(e.rt.triple, "arm64") || strings.HasPrefix(e.rt.triple, "aarch64")
	if !isArm64 {
		return
	}
	var lines []string
	var retLabel, startSym, offSym string
	switch {
	case e.rt.isMachO:
		startSym = "_runtime.rtArm64FaultTrampoline"
		retLabel = "LrtArm64FaultTrampRet"
		offSym = "_runtime.rtArm64FaultTrampolineRetOff"
		lines = []string{
			".section __TEXT,__text,regular,pure_instructions",
			".p2align 2",
			".globl " + startSym,
			startSym + ":",
		}
	case e.rt.isELF && strings.Contains(e.rt.triple, "linux"):
		startSym = "runtime.rtArm64FaultTrampoline"
		retLabel = ".LrtArm64FaultTrampRet"
		offSym = "runtime.rtArm64FaultTrampolineRetOff"
		lines = []string{
			`.section .text,"ax",@progbits`,
			".p2align 2",
			".globl " + startSym,
			".type " + startSym + ",@function",
			startSym + ":",
		}
	default:
		return
	}

	lines = append(lines,
		".cfi_startproc",
		".cfi_return_column 16",
		// Reserve 176B trampoline save area + 128B untouched red zone = 304B.
		"sub sp, sp, #304",
		".cfi_def_cfa_offset 304",
		"stp x19, x20, [sp, #0]",
		".cfi_offset 19, -304",
		".cfi_offset 20, -296",
		"stp x21, x22, [sp, #16]",
		".cfi_offset 21, -288",
		".cfi_offset 22, -280",
		"stp x23, x24, [sp, #32]",
		".cfi_offset 23, -272",
		".cfi_offset 24, -264",
		"stp x25, x26, [sp, #48]",
		".cfi_offset 25, -256",
		".cfi_offset 26, -248",
		"stp x27, x28, [sp, #64]",
		".cfi_offset 27, -240",
		".cfi_offset 28, -232",
		"stp x29, x30, [sp, #80]",
		".cfi_offset 29, -224",
		".cfi_offset 30, -216",
		"stp d8, d9, [sp, #96]",
		".cfi_offset 72, -208",
		".cfi_offset 73, -200",
		"stp d10, d11, [sp, #112]",
		".cfi_offset 74, -192",
		".cfi_offset 75, -184",
		"stp d12, d13, [sp, #128]",
		".cfi_offset 76, -176",
		".cfi_offset 77, -168",
		"stp d14, d15, [sp, #144]",
		".cfi_offset 78, -160",
		".cfi_offset 79, -152",
		// Guard nil/unaligned jump targets (e.g. calling a nil function pointer):
		// fall back to x30 (caller return address) instead of faultPC+4.
		"cmp x1, #4096",
		"b.lo 1f",
		"tst x1, #3",
		"b.ne 1f",
		"add x16, x1, #4",
		"b 2f",
		"1:",
		"mov x16, x30",
		"2:",
		"str x16, [sp, #160]",
		".cfi_offset 16, -144",
		"add x29, sp, #80",
		"blr x2",
		retLabel+":",
		"brk #1",
		".cfi_endproc",
	)
	if e.rt.isELF {
		lines = append(lines, ".size "+startSym+", . - "+startSym)
	}
	lines = append(lines,
		".p2align 2",
		".globl "+offSym,
	)
	if e.rt.isELF {
		lines = append(lines, ".type "+offSym+",@function")
	}
	lines = append(lines,
		offSym+":",
		".cfi_startproc",
		"mov x0, #("+retLabel+" - "+startSym+")",
		"ret",
		".cfi_endproc",
	)
	if e.rt.isELF {
		lines = append(lines, ".size "+offSym+", . - "+offSym)
	}

	e.out.WriteByte('\n')
	for _, line := range lines {
		e.out.WriteString(`module asm "`)
		e.out.WriteString(escapeLLVMString(line))
		e.out.WriteString("\"\n")
	}
}
