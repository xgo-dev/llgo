//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && tinygo.riscv32

package runtime

// RV32 frame geometry pinned against _wrap/context_riscv32.c: 112-byte frame,
// ra at the base, the a0 argument slot at 52, twelve f-register slots plus
// one fcsr slot at the top.
var (
	_ [112 - fiberFrameSize]struct{}
	_ [fiberFrameSize - 112]struct{}
	_ [0 - fiberFrameRAOff]struct{}
	_ [52 - fiberFrameArgOff]struct{}
	_ [fiberFrameArgOff - 52]struct{}

	// Minimum stack size must cover the guard margin (116) plus the initial
	// swap frame (112) plus the worst-case 16-byte alignment round-down (15).
	_ [fiberMinStackSize - 243]struct{}

	// The Go-side make-slice guard mirrors llgoFiberGuardMargin (116) in
	// _wrap/context_riscv32.c.
	_ [116 - fiberStackGuardMargin]struct{}
	_ [fiberStackGuardMargin - 116]struct{}
)
