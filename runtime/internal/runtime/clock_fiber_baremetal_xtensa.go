//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && xtensa

package runtime

import _ "unsafe" // for go:linkname

// Xtensa CCOUNT raw counter and tick rate (see _wrap/clock_xtensa_s3.c).
//
//go:linkname baremetalRawCycle C.llgoXtensaCycle
func baremetalRawCycle() uint32

//go:linkname baremetalClockTicksPerUs C.llgoTimeTicksPerUs
func baremetalClockTicksPerUs() uint32
