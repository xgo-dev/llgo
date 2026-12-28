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
// By using x16 as the DWARF return column (.cfi_return_column 16) while saving
// x30 in its own register slot (.cfi_offset 30, ...), Apple libunwind and Linux
// libgcc_s restore SP, callee-saved registers, and the faulting leaf's live LR
// (x30) natively when stepping out of this frame into faultPC+4. That handles
// genuinely frameless leaves, stack-allocating/callee-saving leaves without x30
// spills, framed leaves, shrink-wrapped leaves, and SP-relative native callers
// uniformly with zero runtime probing or heuristics.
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
	switch {
	case e.rt.isMachO:
		lines = []string{
			".section __TEXT,__text,regular,pure_instructions",
			".p2align 2",
			".globl _runtime.rtArm64FaultTrampoline",
			"_runtime.rtArm64FaultTrampoline:",
		}
	case e.rt.isELF && strings.Contains(e.rt.triple, "linux"):
		lines = []string{
			`.section .text,"ax",@progbits`,
			".p2align 2",
			".globl runtime.rtArm64FaultTrampoline",
			".type runtime.rtArm64FaultTrampoline,@function",
			"runtime.rtArm64FaultTrampoline:",
		}
	default:
		return
	}

	lines = append(lines,
		".cfi_startproc",
		".cfi_return_column 16",
		"sub sp, sp, #192",
		".cfi_def_cfa_offset 192",
		"stp x19, x20, [sp, #0]",
		".cfi_offset 19, -192",
		".cfi_offset 20, -184",
		"stp x21, x22, [sp, #16]",
		".cfi_offset 21, -176",
		".cfi_offset 22, -168",
		"stp x23, x24, [sp, #32]",
		".cfi_offset 23, -160",
		".cfi_offset 24, -152",
		"stp x25, x26, [sp, #48]",
		".cfi_offset 25, -144",
		".cfi_offset 26, -136",
		"stp x27, x28, [sp, #64]",
		".cfi_offset 27, -128",
		".cfi_offset 28, -120",
		"stp x29, x30, [sp, #80]",
		".cfi_offset 29, -112",
		".cfi_offset 30, -104",
		"stp d8, d9, [sp, #96]",
		".cfi_offset 72, -96",
		".cfi_offset 73, -88",
		"stp d10, d11, [sp, #112]",
		".cfi_offset 74, -80",
		".cfi_offset 75, -72",
		"stp d12, d13, [sp, #128]",
		".cfi_offset 76, -64",
		".cfi_offset 77, -56",
		"stp d14, d15, [sp, #144]",
		".cfi_offset 78, -48",
		".cfi_offset 79, -40",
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
		".cfi_offset 16, -32",
		"add x29, sp, #80",
		"blr x2",
		"brk #1",
		".cfi_endproc",
	)
	if e.rt.isELF {
		lines = append(lines, ".size runtime.rtArm64FaultTrampoline, . - runtime.rtArm64FaultTrampoline")
	}

	e.out.WriteByte('\n')
	for _, line := range lines {
		e.out.WriteString(`module asm "`)
		e.out.WriteString(escapeLLVMString(line))
		e.out.WriteString("\"\n")
	}
}
