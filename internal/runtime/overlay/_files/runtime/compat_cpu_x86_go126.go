//go:build llgo && (amd64 || 386) && !freestanding && go1.26

package runtime

import "internal/cpu"

func cpuInitDerivedX86() {
	cpu.X86.HasAVX512 = cpu.X86.HasAVX512F &&
		cpu.X86.HasAVX512CD &&
		cpu.X86.HasAVX512BW &&
		cpu.X86.HasAVX512DQ &&
		cpu.X86.HasAVX512VL
}
