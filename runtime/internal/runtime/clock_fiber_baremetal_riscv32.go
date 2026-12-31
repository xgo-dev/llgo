//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && tinygo.riscv32

package runtime

import _ "unsafe" // for go:linkname

// RISC-V raw counter and calibrated tick rate (cycle CSR or SYSTIMER,
// depending on the target's clock C file).
//
//go:linkname baremetalRawCycle C.llgoRiscv32Cycle
func baremetalRawCycle() uint32

//go:linkname baremetalClockTicksPerUs C.llgoTimeTicksPerUs
func baremetalClockTicksPerUs() uint32
