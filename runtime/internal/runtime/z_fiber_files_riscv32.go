//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && tinygo.riscv32

package runtime

// Fiber helper C file for the RISC-V fiber targets.
const fiberLLGoFiles = "; _wrap/context_riscv32.c"
