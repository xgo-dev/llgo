//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && xtensa

package runtime

// Xtensa frame geometry pinned against _wrap/context_xtensa.c: 32-byte swap
// frame and a guard margin covering the frame, the 15-level call4 window
// spill, the 16-byte ABI spill area and the floor canary.
var (
	_ [32 - fiberFrameSize]struct{}
	_ [fiberFrameSize - 32]struct{}

	// Minimum stack size must cover the guard margin plus the initial frame
	// plus the worst-case 16-byte alignment round-down (15).
	_ [fiberMinStackSize - (fiberStackGuardMargin + fiberFrameSize + 15)]struct{}

	// The Go-side make-slice guard mirrors llgoFiberGuardMargin (304) in
	// _wrap/context_xtensa.c.
	_ [304 - fiberStackGuardMargin]struct{}
	_ [fiberStackGuardMargin - 304]struct{}
)
